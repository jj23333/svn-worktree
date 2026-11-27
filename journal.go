package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
)

type Batch struct {
	Plan
	Task     string `json:"task"`
	Kind     string `json:"kind"`
	State    string `json:"state"`
	Cursor   int    `json:"cursor"`
	Previous M      `json:"previous"`
	Next     M      `json:"next_anchor"`
	Undo     int64  `json:"undo,omitempty"`
}
type Journal struct {
	ID    int64
	Batch *Batch
}

func (p *Project) batches(state string) []Journal {
	q := "SELECT id,data,cursor,state FROM merges"
	var a []any
	if state != "" {
		q += " WHERE state=?"
		a = append(a, state)
	}
	r := must(p.db.Query(q+" ORDER BY id", a...))
	defer r.Close()
	out := []Journal{}
	for r.Next() {
		var id int64
		var b []byte
		var i int
		var status string
		check(r.Scan(&id, &b, &i, &status))
		v := decode[*Batch](b)
		v.Cursor = i
		v.State = status
		out = append(out, Journal{id, v})
	}
	check(r.Err())
	return out
}
func (p *Project) batch(id int64) *Batch {
	var b []byte
	var st string
	var i int
	e := p.db.QueryRow("SELECT data,state,cursor FROM merges WHERE id=?", id).Scan(&b, &st, &i)
	if errors.Is(e, sql.ErrNoRows) {
		fail("无效的合并批次")
	}
	check(e)
	v := decode[*Batch](b)
	v.Cursor = i
	v.State = st
	return v
}
func (p *Project) history() []M {
	r := must(p.db.Query("SELECT id,task,state,kind FROM merges ORDER BY id"))
	defer r.Close()
	v := []M{}
	for r.Next() {
		var id int64
		var name, st, k string
		check(r.Scan(&id, &name, &st, &k))
		v = append(v, M{"id": id, "task": name, "state": st, "kind": k})
	}
	check(r.Err())
	return v
}
func anchor(t *Task) M {
	return M{"anchor": t.Anchor, "base_overlay": t.BaseOverlay, "base_dirs": t.BaseDirs, "base_props": t.BaseProps, "last_merge": t.LastMerge, "state": t.State}
}
func (p *Project) start(t *Task, plan Plan, k string, next M, undo int64) int64 {
	p.verifyStates(p.root, plan.Before)
	b := &Batch{plan, t.Name, k, "pending", 0, anchor(t), next, undo}
	id := must(p.sql("INSERT INTO merges(data,state,cursor,task,kind) VALUES(?,?,?,?,?)", string(jsonData(b)), "pending", 0, t.Name, k).LastInsertId())
	p.replay(id, b)
	return id
}
func plainStep(s Step) bool {
	return s.Op.Kind == "write" && len(s.Op.Names) == 1 && isRegular(s.Op.Node) && s.Before[s.Op.Names[0]].Node[0] == s.Op.Node[0]
}

// A run of independent text writes leaves SVN scheduling unchanged. Verify its
// metadata in batches, and recheck each content preimage immediately before writing.
// A crash before the cursor advances is replayable from a mix of pre/postimages.
func (p *Project) writeGroup(steps []Step) {
	ns := []string{}
	want := States{}
	for _, s := range steps {
		n := s.Op.Names[0]
		ns = append(ns, n)
		want[n] = s.After[n]
	}
	current := p.inspect(p.root, ns, false)
	for _, s := range steps {
		n := s.Op.Names[0]
		if !reflect.DeepEqual(current[n], s.Before[n]) && !reflect.DeepEqual(current[n], s.After[n]) {
			fail("路径已变化，保留现场", n)
		}
	}
	for _, s := range steps {
		n := s.Op.Names[0]
		v := p.node(pathAt(p.root, n), false)
		if v == s.After[n].Node {
			continue
		}
		if v != s.Before[n].Node {
			fail("路径已变化，保留现场", n)
		}
		p.execute(p.root, s.Op)
	}
	p.verifyStates(p.root, want)
}
func (p *Project) replay(id int64, b *Batch) {
	for i := b.Cursor; i < len(b.Steps); {
		s := b.Steps[i]
		if plainStep(s) {
			j := i
			seen := map[string]bool{}
			for j < len(b.Steps) && plainStep(b.Steps[j]) {
				n := b.Steps[j].Op.Names[0]
				if seen[n] {
					break
				}
				seen[n] = true
				j++
			}
			p.writeGroup(b.Steps[i:j])
			i = j
		} else {
			got := p.inspect(p.root, s.Op.Names, false)
			if reflect.DeepEqual(got, s.Before) {
				p.execute(p.root, s.Op)
			} else if !reflect.DeepEqual(got, s.After) {
				fail("路径已变化，保留现场", s.Op.Names...)
			}
			p.verifyStates(p.root, s.After)
			i++
		}
		p.sql("UPDATE merges SET cursor=? WHERE id=?", i, id)
	}
	p.verifyStates(p.root, b.After)
	t := p.task(b.Task)
	// Replacing JSON fields at the top level preserves the legacy journal semantics
	// (unmarshalling an empty object into an existing map would keep stale keys).
	fields := decode[map[string]json.RawMessage](jsonData(t))
	for k, v := range b.Next {
		fields[k] = jsonData(v)
	}
	t = decode[*Task](jsonData(fields))
	if b.Kind == "merge" {
		t.LastMerge = &id
	}
	tx := must(p.db.Begin())
	defer tx.Rollback()
	_, e := tx.Exec("UPDATE tasks SET data=? WHERE name=?", string(jsonData(t)), t.Name)
	check(e)
	if b.Kind == "rollback" {
		_, e = tx.Exec("UPDATE merges SET state='rolled-back' WHERE id=?", b.Undo)
		check(e)
	}
	_, e = tx.Exec("UPDATE merges SET state='applied' WHERE id=?", id)
	check(e)
	check(tx.Commit())
}
func (p *Project) merge(t *Task, dry bool) M {
	p.requirePoint(t)
	plan := p.planMerge(t)
	out := p.report(plan, dry)
	if dry {
		return out
	}
	if t.Anchor == t.Tip && reflect.DeepEqual(t.BaseOverlay, t.TipOverlay) && reflect.DeepEqual(t.BaseProps, t.TipProps) && slices.Equal(t.BaseDirs, t.TipDirs) {
		out["already_merged"] = true
		out["merge_id"] = t.LastMerge
		return out
	}
	props := copyProperties(t.TipProps)
	for n, v := range plan.Before {
		if v.Node == absent && len(plan.After[n].Props) > 0 {
			props[n] = plan.After[n].Props
		}
	}
	next := M{"anchor": t.Tip, "base_overlay": t.TipOverlay, "base_props": props, "base_dirs": t.TipDirs, "tip_props": props, "work_props": props, "state": "merged"}
	out["merge_id"] = p.start(t, plan, "merge", next, 0)
	return out
}
func (p *Project) rollback(id int64, dry bool) M {
	b := p.batch(id)
	t := p.task(b.Task)
	active(t)
	if b.Kind != "merge" || b.State != "applied" || t.LastMerge == nil || *t.LastMerge != id {
		fail("请选择此任务最近一次尚未撤回的合并")
	}
	plan := p.planRollback(b)
	out := p.report(plan, dry)
	if !dry {
		b.Previous["state"] = "ready"
		out["rollback_id"] = p.start(t, plan, "rollback", b.Previous, id)
	}
	return out
}
