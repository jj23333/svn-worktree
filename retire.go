package main

import (
	"crypto/sha256"
	"fmt"
	"reflect"
	"strconv"
)

// Retirement is stored with the source task, independently of its merge journal.
type Retirement struct {
	Source              string         `json:"source"`
	Checkpoint          string         `json:"checkpoint"`
	Anchor              string         `json:"source_anchor"`
	LastMerge           *int64         `json:"source_last_merge"`
	Successor           string         `json:"successor"`
	SuccessorCheckpoint string         `json:"successor_checkpoint"`
	MergeID             int64          `json:"merge_id"`
	Covered             []RetireChange `json:"covered"`
	NeedsReview         []RetireChange `json:"needs_review"`
	PreviewID           string         `json:"preview_id,omitempty"`
	ReviewAccepted      bool           `json:"review_accepted"`
	CleanupHead         string         `json:"cleanup_head,omitempty"`
}

type RetireChange struct {
	Path     string       `json:"path"`
	Kind     string       `json:"kind"`
	Property string       `json:"property,omitempty"`
	Before   any          `json:"before"`
	After    any          `json:"after"`
	Batch    *retireDelta `json:"batch,omitempty"`
	Reason   string       `json:"reason"`
}

type retireDelta struct {
	Before any `json:"before"`
	After  any `json:"after"`
}

func (r *Retirement) classify(c RetireChange, recorded bool, batch retireDelta) {
	if recorded {
		c.Batch = &batch
	}
	if c.Reason == "batch_matches" {
		r.Covered = append(r.Covered, c)
	} else {
		r.NeedsReview = append(r.NeedsReview, c)
	}
}

// A journal includes unchanged parent directories and paths already matching the
// desired result. Only changes to the relevant values are direct evidence.
func nodeEvidence(old, want, before, after Node, recorded bool) string {
	switch {
	case !recorded:
		return "not_in_batch"
	case before == after:
		return "not_changed_in_batch"
	case after == absent && want != absent:
		return "deleted_in_batch"
	case after != want:
		return "different_result"
	case before != old:
		return "different_change"
	default:
		return "batch_matches"
	}
}

func propertyEvidence(key string, old, want *string, target Node, before, after State, recorded bool) string {
	switch {
	case !recorded:
		return "not_in_batch"
	case before.Node != absent && after.Node == absent && target != absent:
		return "deleted_in_batch"
	case reflect.DeepEqual(opt(before.Props, key), opt(after.Props, key)):
		return "not_changed_in_batch"
	case !reflect.DeepEqual(want, opt(after.Props, key)) || target[0] != after.Node[0]:
		return "different_result"
	case !reflect.DeepEqual(old, opt(before.Props, key)):
		return "different_change"
	default:
		return "batch_matches"
	}
}

func (p *Project) verifyCheckpoint(t *Task, expected string) {
	if len(t.Checkpoints) == 0 || t.Tip != expected || t.Checkpoints[len(t.Checkpoints)-1].Commit != expected ||
		trim(p.g("rev-parse", "--verify", pointRef(t)+"^{commit}")) != expected {
		fail(t.Name + " 当前登记的检查点与预期不符，请重新预览")
	}
}

func (p *Project) retirePlan(t *Task, by, checkpoint string, id int64) *Retirement {
	if t.Name == by {
		fail("接替任务不能与退役任务相同")
	}
	p.verifyCheckpoint(t, checkpoint)
	b := p.batch(id)
	if b.Task != by || b.Kind != "merge" || b.State != "applied" || b.Cursor != len(b.Steps) {
		fail("指定批次必须是接替任务已生效且未撤回的合并")
	}
	successor := p.task(by)
	if successor.LastMerge == nil || *successor.LastMerge != id || b.Next["anchor"] != successor.Anchor || successor.Anchor != successor.Tip {
		fail("指定批次不对应接替任务当前检查点及最近一次有效合并，请重新预览")
	}
	p.verifyCheckpoint(successor, successor.Tip)
	r := &Retirement{Source: t.Name, Checkpoint: t.Tip, Anchor: t.Anchor, LastMerge: t.LastMerge,
		Successor: by, SuccessorCheckpoint: successor.Tip, MergeID: id, Covered: []RetireChange{}, NeedsReview: []RetireChange{}}
	base, tip := overlay(p.tree(t.Anchor), t.BaseOverlay), p.tip(t)
	for _, path := range t.BaseDirs {
		base[path] = directory
	}
	for _, path := range t.TipDirs {
		tip[path] = directory
	}
	// Directory management excludes shared paths and external ancestors. Their
	// SVN properties still belong to a real node in the checkpoint.
	propertyDirs := map[string]bool{}
	if t.TipExtraDirs != nil {
		propertyDirs = set(*t.TipExtraDirs)
	} else {
		// Older checkpoints retain file ancestors and nonempty property sets.
		propertyDirs = set(withParents(keys(tip)))
	}
	for _, path := range union(changed(base, tip), changed(t.BaseProps, t.TipProps)) {
		before, hasBefore := b.Before[path]
		after, hasAfter := b.After[path]
		recorded := hasBefore && hasAfter
		old, want := base[path], tip[path]
		if old != want {
			kind := "modify"
			switch {
			case old == absent:
				kind = "add"
			case want == absent:
				kind = "delete"
			case old[0] != want[0]:
				kind = "mode_or_type_change"
			}
			c := RetireChange{Path: path, Kind: kind, Before: old, After: want,
				Reason: nodeEvidence(old, want, before.Node, after.Node, recorded)}
			r.classify(c, recorded, retireDelta{before.Node, after.Node})
		}
		target := want
		if target == absent {
			switch {
			case propertyDirs[path] || len(t.TipProps[path]) > 0:
				target = directory
			case t.TipExtraDirs == nil && len(managed([]string{path}, t.Config)) == 0:
				// An empty protected directory is indistinguishable from absence
				// in legacy snapshots. Never infer its deletion.
				target = Node{"unknown", ""}
			}
		}
		for _, key := range changed(t.BaseProps[path], t.TipProps[path]) {
			v := opt(t.TipProps[path], key)
			c := RetireChange{Path: path, Kind: "property", Property: key, Before: opt(t.BaseProps[path], key), After: v,
				Reason: propertyEvidence(key, opt(t.BaseProps[path], key), v, target, before, after, recorded)}
			r.classify(c, recorded, retireDelta{opt(before.Props, key), opt(after.Props, key)})
		}
	}
	r.PreviewID = fmt.Sprintf("%x", sha256.Sum256(jsonData([]any{"retire-v1", p.root, r, t.BaseOverlay, t.TipOverlay})))
	return r
}

func (p *Project) retire(t *Task, o options) M {
	id := must(strconv.ParseInt(o.mergeID, 10, 64))
	if t.State == "removed" {
		r := t.Retirement
		if r == nil || r.Successor != o.by || r.Checkpoint != o.checkpoint || r.MergeID != id ||
			(!o.dry && r.PreviewID != o.preview) {
			fail("任务已回收，未找到与请求匹配的退役凭据")
		}
		return M{"state": t.State, "retirement": r, "already_retired": true, "dry_run": o.dry}
	}
	legacy := t.State == "removing" && t.Retirement != nil && t.RetireCleanup == nil
	if legacy && (t.Retirement.Successor != o.by || t.Retirement.Checkpoint != o.checkpoint || t.Retirement.MergeID != id) {
		fail("请使用中断退役原来登记的任务、检查点和批次")
	}
	if t.State != "archived" && !legacy {
		active(t)
	}
	r := p.retirePlan(t, o.by, o.checkpoint, id)
	out := M{"dry_run": o.dry, "state": t.State, "retirement": r}
	var cleanup *retireCleanup
	if problem := catch(func() {
		if legacy {
			cleanup = p.legacyRetireCleanup(t)
			r.CleanupHead = t.Retirement.CleanupHead
		} else {
			cleanup = p.prepareRetire(t)
		}
	}); problem != nil {
		out["error"], out["paths"] = problem.Message, problem.Paths
		return out
	}
	if o.dry {
		return out
	}
	if r.PreviewID != o.preview {
		fail("退役预览已失效或不匹配，请重新预览")
	}
	if len(r.NeedsReview) > 0 && !o.acceptReview {
		out["error"] = "请核对 needs_review 中的每一项，再用相同预览凭据和 --accept-review 执行"
		return out
	}
	r.ReviewAccepted = len(r.NeedsReview) > 0
	t.RetireCleanup = cleanup
	t.State, t.Retirement = "removing", r
	p.save(t)
	p.finishRetire(t, true)
	out["state"] = t.State
	return out
}

func (p *Project) recoverRetire(t *Task) {
	r := t.Retirement
	plan := p.retirePlan(t, r.Successor, r.Checkpoint, r.MergeID)
	if plan.PreviewID != r.PreviewID || (len(plan.NeedsReview) > 0 && !r.ReviewAccepted) {
		fail("接替退役的凭据已变化，请用原任务、检查点和批次重新运行 retire --dry-run 并核对")
	}
	p.finishRetire(t, false)
}

// Discard uses the same inventory, isolated Git index and resumable file
// cleanup as retirement. Baseline and checkpoint refs survive both operations.
func (p *Project) discard(t *Task, o options) M {
	if t.State == "removed" && t.DiscardPreview != "" && t.DiscardPreview == o.preview {
		return M{"state": t.State, "preview_id": t.DiscardPreview}
	}
	active(t)
	var merged bool
	check(p.db.QueryRow("SELECT EXISTS(SELECT 1 FROM merges WHERE task=? AND kind='merge')", t.Name).Scan(&merged))
	if merged || t.LastMerge != nil {
		fail("任务已有合并记录，不能取消；已合入的任务请使用 archive/remove")
	}
	c := p.prepareRetire(t)
	id := fmt.Sprintf("%x", sha256.Sum256(jsonData([]any{"discard-v1", p.root, t.Name, t.Baseline, t.Tip, t.Checkpoints, t.TipOverlay, c})))
	out := M{"dry_run": o.dry, "name": t.Name, "path": p.taskdir(t.Name), "checkpoint_count": len(t.Checkpoints), "retained_tip": t.Tip, "pending": p.status(t)["pending"], "preview_id": id, "state": t.State}
	if o.dry {
		return out
	}
	if o.preview != id {
		fail("取消预览已过期，请重新运行 discard --dry-run")
	}
	t.State, t.DiscardPreview, t.RetireCleanup = "removing", id, c
	p.save(t)
	p.finishRetire(t, true)
	out["state"] = t.State
	return out
}
