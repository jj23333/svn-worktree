package main

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

func copyProperties(pr Properties) Properties {
	v := Properties{}
	for n, x := range pr {
		v[n] = maps.Clone(x)
	}
	return v
}
func managed(dirs []string, c Config) []string {
	ds := []string{}
	protected := args(c.Shared, c.ReadonlyExternals...)
	for _, n := range dirs {
		if !c.selected(n) || within(n, c.Shared) {
			continue
		}
		ancestor := false
		for _, d := range protected {
			if under(d, n) {
				ancestor = true
				break
			}
		}
		if !ancestor {
			ds = append(ds, n)
		}
	}
	return ds
}
func (p *Project) add(name string, preview bool) M {
	wd := p.taskdir(name)
	for _, t := range p.tasks() {
		if t.Name == name {
			fail("任务已存在", name)
		}
	}
	if exists(wd) {
		fail("工作区目录已存在", wd)
	}
	c := p.config()
	es := entries(p.root, "--", ".")
	for _, n := range c.ReadonlyExternals {
		if es[n].Item != "external" {
			fail("配置路径不是 SVN 目录 external", n)
		}
		validateSource(p.root, n)
	}
	if len(c.ReadonlyExternals) > 0 {
		_, e := exec.LookPath("fusermount3")
		check(e)
		f := must(os.OpenFile("/dev/fuse", os.O_RDWR, 0))
		check(f.Close())
	}
	for n, s := range es {
		if c.selected(n) && (s.Conflict || s.Props == "conflicted" || s.Item == "conflicted" || s.Item == "obstructed" || s.Item == "incomplete") {
			fail("主工程有未解决的 SVN 状态", n)
		}
	}
	bounds := boundaries(es)
	report := p.importPreview(c, bounds, preview)
	if preview {
		return M{"dry_run": true, "files": keys(report.Sizes), "sizes": report.Sizes, "count": report.Count, "bytes": report.Bytes, "warnings": report.Warnings, "notice": importNotice}
	}
	fmt.Fprintf(os.Stderr, "预计导入 %d 个文件，共 %d 字节。%s\n", report.Count, report.Bytes, importNotice)
	for _, path := range keys(report.Warnings) {
		fmt.Fprintf(os.Stderr, "导入风险 %q (%s)\n", path, strings.Join(report.Warnings[path], ", "))
	}
	snap := p.scan(p.root, c, bounds, true)
	pr := readProperties(p.root, "-R", "--", ".")
	dirs := set(snap.Dirs)
	for n := range pr {
		if snap.Files[n] == absent && !dirs[n] {
			delete(pr, n)
		}
	}
	verify := p.scan(p.root, c, bounds, false)
	if !maps.Equal(snap.Files, verify.Files) || !slices.Equal(snap.Dirs, verify.Dirs) {
		fail("创建快照期间主工程发生变化")
	}
	base := p.commit(snap.Files, name+": SVN working copy baseline", "")
	p.g("update-ref", "refs/svn-wt/baselines/"+name, base)
	ds := managed(snap.Dirs, c)
	t := &Task{Name: name, Config: c, Boundaries: bounds, Baseline: base, Anchor: base, Tip: base, BaseOverlay: Tree{}, TipOverlay: Tree{}, BaseProps: pr, TipProps: pr, WorkProps: pr, BaseDirs: ds, TipDirs: ds, Dirs: snap.Dirs, State: "creating", Created: time.Now().Unix(), Checkpoints: []Checkpoint{}}
	p.snapshot(t, base, ds, pr)
	p.save(t)
	p.finishCreate(t)
	p.ensureViews(t)
	return p.statusWithViews(t)
}
func (p *Project) finishCreate(t *Task) {
	wd := p.taskdir(t.Name)
	ref := "tasks/" + t.Name
	if exists(wd) {
		var good bool
		catch(func() {
			p.worktree(t)
			good = trim(git(wd, "rev-parse", "HEAD")) == t.Baseline && maps.Equal(p.scan(wd, t.Config, t.Boundaries, false).Files, p.tree(t.Baseline))
		})
		if !good {
			backup := filepath.Join(tempDir(p.home), t.Name)
			check(os.Rename(wd, backup))
			t.Recovered = backup
			p.save(t)
		}
	}
	if !exists(wd) {
		p.g("worktree", "prune")
		old := strings.Repeat("0", 40)
		if len(p.g("branch", "--list", ref)) > 0 {
			old = t.Baseline
		}
		p.g("update-ref", "refs/heads/"+ref, t.Baseline, old)
		p.g("worktree", "add", "--", wd, ref)
	}
	p.worktree(t)
	for _, n := range t.Dirs {
		check(os.MkdirAll(pathAt(wd, n), 0755))
	}
	if len(t.Config.ReadonlyExternals) > 0 {
		prepareGitExcludes(p, wd, t.Config.ReadonlyExternals)
	}
	t.Dirs = nil
	t.State = "active"
	p.save(t)
}
func (p *Project) worktree(t *Task) string {
	wd := p.taskdir(t.Name)
	if !exists(wd) {
		fail("任务工作区目录丢失", wd)
	}
	if trim(git(wd, "rev-parse", "--path-format=absolute", "--git-common-dir")) != p.repo || trim(git(wd, "symbolic-ref", "--short", "HEAD")) != "tasks/"+t.Name {
		fail("工作区仓库或分支与登记不一致", wd)
	}
	return wd
}
func (p *Project) live(t *Task, store bool) Snapshot {
	s := p.scan(p.worktree(t), t.Config, t.Boundaries, store)
	s.Dirs = managed(s.Dirs, t.Config)
	return s
}
func (p *Project) tip(t *Task) Tree { return overlay(p.tree(t.Tip), t.TipOverlay) }
func active(t *Task) {
	switch t.State {
	case "active", "ready", "merged":
		return
	default:
		fail("任务处于 " + t.State + " 状态")
	}
}
func (p *Project) status(t *Task) M {
	out := M{"name": t.Name, "state": t.State, "path": p.taskdir(t.Name), "anchor": t.Anchor, "baseline": t.Baseline, "tip": t.Tip, "last_merge": t.LastMerge, "checkpoints": t.Checkpoints}
	if t.Retirement != nil {
		out["retirement"] = t.Retirement
	}
	if t.Recovered != "" {
		out["recovered_files"] = t.Recovered
	}
	switch t.State {
	case "removed", "creating", "removing":
		return out
	}
	out["shared_pending"] = append([]string{}, t.SharedPending...)
	snap := p.live(t, false)
	tip := p.tip(t)
	base := overlay(p.tree(t.Anchor), t.BaseOverlay)
	out["uncheckpointed"] = union(changed(snap.Files, tip), changed(t.WorkProps, t.TipProps), changed(set(snap.Dirs), set(t.TipDirs)))
	out["pending"] = union(changed(base, tip), changed(t.BaseProps, t.TipProps), changed(set(t.BaseDirs), set(t.TipDirs)))
	return out
}
func (p *Project) requirePoint(t *Task) {
	active(t)
	if len(t.Checkpoints) == 0 {
		fail("请先创建 checkpoint")
	}
	if ns := p.status(t)["uncheckpointed"].([]string); len(ns) > 0 {
		fail("工作区有尚未生成检查点的修改", ns...)
	}
}
func (p *Project) checkpoint(t *Task, msg string) M {
	active(t)
	wd := p.worktree(t)
	s := p.scan(wd, t.Config, t.Boundaries, true)
	dirs := managed(s.Dirs, t.Config)
	extraDirs := difference(s.Dirs, dirs)
	staged := git(wd, "diff", "--cached", "--name-only", "-z", "--")
	if len(staged) > 0 {
		idx := p.tree(trim(git(wd, "write-tree")))
		for _, n := range strings.Split(trimNUL(staged), "\x00") {
			if idx[n] != s.Files[n] {
				fail("暂存区含有工作目录未保留的改动", n)
			}
		}
	}
	parent := trim(git(wd, "rev-parse", "HEAD"))
	id := p.commit(s.Files, msg, parent)
	prev := p.tip(t)
	pr := copyProperties(t.WorkProps)
	for n := range pr {
		if !exists(pathAt(wd, n)) {
			delete(pr, n)
		}
	}
	for a, b := range p.renames(t.Tip, id, prev, s.Files) {
		if len(t.WorkProps[a]) > 0 {
			v := maps.Clone(t.WorkProps[a])
			maps.Copy(v, pr[b])
			pr[b] = v
		}
	}
	for _, n := range changed(prev, s.Files) {
		v := s.Files[n]
		if v == absent || v[0] == prev[n][0] {
			continue
		}
		m := modeProps(pr[n], v)
		if len(m) > 0 {
			pr[n] = m
		} else {
			delete(pr, n)
		}
	}
	t.Pending = &PendingPoint{Checkpoint: Checkpoint{id, msg}, Parent: parent, Props: pr, Dirs: dirs, ExtraDirs: &extraDirs}
	p.save(t)
	p.finishCheckpoint(t)
	return M{"name": t.Name, "checkpoint": id, "number": len(t.Checkpoints)}
}
func trimNUL(b []byte) string { return string(bytes.TrimSuffix(b, []byte{0})) }
func (p *Project) finishCheckpoint(t *Task) {
	v := t.Pending
	wd := p.worktree(t)
	head := trim(git(wd, "rev-parse", "HEAD"))
	if head != v.Parent && head != v.Commit {
		fail("记录检查点时任务分支发生变化")
	}
	git(wd, "reset", "--mixed", "--no-refresh", v.Commit)
	t.Checkpoints = append(t.Checkpoints, v.Checkpoint)
	p.g("update-ref", pointRef(t), v.Commit)
	p.snapshot(t, v.Commit, v.Dirs, v.Props)
	t.Tip = v.Commit
	t.TipDirs = v.Dirs
	t.TipExtraDirs = v.ExtraDirs
	t.TipOverlay = Tree{}
	t.TipProps = v.Props
	t.WorkProps = v.Props
	t.State = "ready"
	t.Pending = nil
	p.save(t)
}

// Compare only the source snapshot and the task baseline. Watchers must never
// open the live worktree for writing, even when its contents appear clean.
func (p *Project) sharedChanges(t *Task, store bool) (Tree, Tree, []string) {
	active(t)
	c := t.Config
	if len(c.Shared) == 0 {
		return nil, nil, []string{}
	}
	c.Include = c.Shared
	up := p.scan(p.root, c, boundaries(entries(p.root, "--", ".")), store).Files
	base := overlay(p.tree(t.Anchor), t.BaseOverlay)
	for n := range base {
		if !within(n, c.Shared) {
			delete(base, n)
		}
	}
	return base, up, changed(base, up)
}
func (p *Project) recordSharedPending(t *Task, paths []string) {
	if !slices.Equal(t.SharedPending, paths) {
		t.SharedPending = paths
		p.save(t)
	}
}
func (p *Project) detectShared(t *Task) M {
	_, _, paths := p.sharedChanges(t, false)
	p.recordSharedPending(t, paths)
	return M{"name": t.Name, "shared_pending": paths}
}
func (p *Project) syncShared(t *Task) M {
	base, up, paths := p.sharedChanges(t, true)
	updated, skipped := []string{}, []string{}
	if len(paths) > 0 {
		wd := p.worktree(t)
		tip := p.tip(t)
		staged := set(strings.Split(trimNUL(git(wd, "diff", "--cached", "--no-renames", "--ita-visible-in-index", "--name-only", "-z", "--")), "\x00"))
		pending := map[string][2]Node{}
		for _, n := range paths {
			var local Node
			if staged[n] || tip[n] != base[n] || catch(func() { local = p.node(pathAt(wd, n), false) }) != nil || local != base[n] {
				skipped = append(skipped, n)
				continue
			}
			pending[n] = [2]Node{base[n], up[n]}
		}
		if len(pending) > 0 {
			t.SharedPending = paths
			t.Syncing = pending
			p.save(t)
			skip := p.finishSync(t, true)
			skipped = union(skipped, skip)
			updated = difference(keys(pending), skip)
		}
	}
	p.recordSharedPending(t, skipped)
	return M{"name": t.Name, "updated": updated, "local_edits": skipped, "shared_pending": skipped}
}
func (p *Project) finishSync(t *Task, apply bool) []string {
	wd := p.worktree(t)
	skipped := []string{}
	for _, n := range keys(t.Syncing) {
		pair := t.Syncing[n]
		var path string
		var now Node
		if catch(func() { path = pathAt(wd, n); now = p.node(path, false) }) != nil {
			skipped = append(skipped, n)
			continue
		}
		if now != pair[1] {
			if !apply || now != pair[0] {
				skipped = append(skipped, n)
				continue
			}
			check(os.MkdirAll(filepath.Dir(path), 0755))
			p.put(path, pair[1])
		}
		t.BaseOverlay[n] = pair[1]
		t.TipOverlay[n] = pair[1]
	}
	// Recovery accounts for already-installed files. The rest await an
	// explicit sync, including when reading a journal from an older binary.
	t.SharedPending = union(difference(t.SharedPending, keys(t.Syncing)), skipped)
	t.Syncing = nil
	p.save(t)
	return skipped
}
func (p *Project) prop(t *Task, n, k string, v *string) M {
	active(t)
	if !t.Config.selected(n) || !exists(pathAt(p.worktree(t), n)) {
		fail("属性路径不在工作区", n)
	}
	if strings.HasPrefix(k, "-") || slices.Contains([]string{"svn:special", "svn:executable", "svn:externals"}, k) {
		fail("此属性由工作副本管理", n)
	}
	if v == nil {
		delete(t.WorkProps[n], k)
	} else {
		if t.WorkProps[n] == nil {
			t.WorkProps[n] = Props{}
		}
		t.WorkProps[n][k] = base64.StdEncoding.EncodeToString([]byte(*v))
	}
	if len(t.WorkProps[n]) == 0 {
		delete(t.WorkProps, n)
	}
	p.save(t)
	return M{"name": t.Name, "path": n, "property": k}
}
func (p *Project) remove(t *Task) M {
	if t.State == "removed" {
		return M{"name": t.Name, "state": t.State}
	}
	if t.State != "archived" {
		fail("请先归档任务")
	}
	if len(p.status(t)["uncheckpointed"].([]string)) > 0 {
		fail("工作区还有未记录的修改")
	}
	wd := p.worktree(t)
	tip := p.tip(t)
	untracked := []string{"ls-files", "--others", "-z", "--"}
	for _, n := range t.Config.ReadonlyExternals {
		untracked = append(untracked, ":(top,exclude,literal)"+n)
	}
	for _, n := range strings.Split(trimNUL(git(wd, untracked...)), "\x00") {
		if n != "" && tip[n] == absent {
			fail("工作区中有未跟踪文件", n)
		}
	}
	if len(git(wd, "diff", "--cached", "--name-only", "-z", "--")) > 0 {
		fail("工作区有未处理的暂存内容")
	}
	if len(t.TipOverlay) > 0 {
		git(wd, "reset", "--mixed", "--no-refresh", p.commit(tip, "Archive synchronized project guidance", t.Tip))
	}
	if len(git(wd, "status", "--porcelain", "-z", "--untracked-files=all")) > 0 {
		fail("Git 工作区有待处理改动")
	}
	p.checkViewRemoval(t)
	t.State = "removing"
	p.save(t)
	return p.finishRemove(t)
}
func (p *Project) finishRemove(t *Task) M {
	if wd := p.taskdir(t.Name); exists(wd) {
		p.worktree(t)
		p.detachViews(t)
		p.g("worktree", "remove", "--", wd)
	}
	p.g("worktree", "prune")
	t.State = "removed"
	p.save(t)
	return M{"name": t.Name, "state": t.State}
}
