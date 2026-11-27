package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"syscall"
)

type Op struct {
	Kind  string
	Names []string
	Node  Node
	Key   string
	Value *string
}

func (o Op) MarshalJSON() ([]byte, error) {
	v := []any{o.Kind, o.Names}
	switch o.Kind {
	case "write":
		v = append(v, o.Node)
	case "prop":
		v = append(v, o.Key, o.Value)
	}
	return json.Marshal(v)
}
func (o *Op) UnmarshalJSON(raw []byte) error {
	var a []json.RawMessage
	if e := json.Unmarshal(raw, &a); e != nil {
		return e
	}
	if len(a) < 2 {
		return failure{Message: "操作日志损坏"}
	}
	o.Kind = decode[string](a[0])
	o.Names = decode[[]string](a[1])
	switch o.Kind {
	case "write":
		if len(a) != 3 {
			fail("无效写入日志")
		}
		o.Node = decode[Node](a[2])
	case "prop":
		if len(a) != 4 {
			fail("无效属性日志")
		}
		o.Key = decode[string](a[2])
		o.Value = decode[*string](a[3])
	}
	return nil
}

type Step struct {
	Op     Op     `json:"op"`
	Before States `json:"before"`
	After  States `json:"after"`
}
type Plan struct {
	Steps  []Step `json:"steps"`
	Before States `json:"before"`
	After  States `json:"after"`
}
type Resolution struct {
	State  State  `json:"state"`
	Tip    string `json:"tip"`
	Anchor string `json:"anchor"`
}

func (p *Project) execute(root string, o Op) {
	ns := o.Names
	paths := make([]string, len(ns))
	targets := []string{}
	for i, n := range ns {
		paths[i] = pathAt(root, n)
		targets = append(targets, target(n))
	}
	path := paths[0]
	switch o.Kind {
	case "write":
		p.put(path, o.Node)
	case "mkdir":
		check(os.Mkdir(path, 0755))
		syncDir(filepath.Dir(path))
	case "rmdir":
		if !must(os.Lstat(path)).IsDir() {
			fail("目录类型已变化", ns...)
		}
		check(syscall.Rmdir(path))
		syncDir(filepath.Dir(path))
	case "add":
		svn(root, args([]string{"add", "--no-ignore", "--no-auto-props", "--depth", "empty", "--"}, targets...)...)
	case "delete-dir", "delete":
		if o.Kind == "delete-dir" && len(must(os.ReadDir(path))) > 0 {
			fail("待删除的目录仍有内容", ns...)
		}
		svn(root, args([]string{"delete", "--force", "--"}, targets...)...)
	case "move":
		svn(root, "move", "--", targets[0], "./"+ns[1])
	case "revert":
		svn(root, args([]string{"revert", "--depth", "empty", "--"}, targets...)...)
	case "prop":
		if o.Value == nil {
			svn(root, "propdel", o.Key, "--", targets[0])
		} else {
			val := must(base64.StdEncoding.DecodeString(*o.Value))
			output(root, nil, bytes.NewReader(val), "svn", "--non-interactive", "propset", o.Key, "--file", "-", "--", targets[0])
		}
	default:
		fail("未知操作 " + o.Kind)
	}
}

type simulation struct {
	p       *Project
	tmp     string
	plan    Plan
	current States
	native  bool
}

func (p *Project) simulate(names []string) *simulation {
	states := p.inspect(p.root, names, true)
	return &simulation{p: p, plan: Plan{[]Step{}, states, nil}, current: maps.Clone(states)}
}
func (s *simulation) close() {
	if s.tmp != "" {
		os.RemoveAll(s.tmp)
	}
}
func (s *simulation) openNative() {
	s.tmp = tempDir(s.p.home)
	check(command("", nil, nil, io.Discard, "cp", "-a", "--reflink=auto", "--", filepath.Join(s.p.root, ".svn"), filepath.Join(s.tmp, ".svn")))
	for _, n := range dirOrder(keys(s.current), false) {
		node := s.plan.Before[n].Node
		path := pathAt(s.tmp, n)
		if node == directory {
			check(os.MkdirAll(path, 0755))
		} else if node != absent {
			check(os.MkdirAll(filepath.Dir(path), 0755))
			s.p.put(path, node)
		}
	}
	s.p.verifyStates(s.tmp, s.plan.Before)
	for _, step := range s.plan.Steps {
		s.p.execute(s.tmp, step.Op)
	}
	s.native = true
}
func subset(st States, ns []string) States {
	r := States{}
	for _, n := range ns {
		r[n] = st[n]
	}
	return r
}
func (s *simulation) step(o Op) {
	before := subset(s.current, o.Names)
	var after States
	n := o.Names[0]
	old := before[n]
	if !s.native && o.Kind == "write" && old.Node[0] == o.Node[0] && (o.Node[0] == "100644" || o.Node[0] == "100755") {
		old.Node = o.Node
		after = States{n: old}
	} else {
		if !s.native {
			s.openNative()
		}
		s.p.execute(s.tmp, o)
		after = s.p.inspect(s.tmp, o.Names, true)
	}
	maps.Copy(s.current, after)
	// Reverting one end of a move clears scheduling metadata at its peer.
	// Directory deletions can likewise change scheduling below the target.
	if s.native && (o.Kind == "revert" || o.Kind == "delete-dir") {
		s.current = s.p.inspect(s.tmp, keys(s.current), true)
	}
	s.plan.Steps = append(s.plan.Steps, Step{o, before, after})
}
func (s *simulation) act(kind string, names ...string) { s.step(Op{Kind: kind, Names: names}) }
func (s *simulation) write(n string, v Node)           { s.step(Op{Kind: "write", Names: []string{n}, Node: v}) }
func (s *simulation) parents(n string) {
	for _, d := range dirOrder(withParents([]string{n}), false) {
		if d == n {
			continue
		}
		v := s.current[d]
		if v.Node == absent {
			s.act("mkdir", d)
		} else if v.Node != directory {
			fail("目标父路径不是目录", d)
		}
		switch v.item() {
		case "unversioned":
			s.act("add", d)
		case "added", "normal":
		default:
			fail("目标父目录不可用", d)
		}
	}
}
func (s *simulation) finish() Plan {
	if s.native {
		s.plan.After = s.p.inspect(s.tmp, keys(s.current), true)
	} else {
		s.plan.After = s.current
	}
	return s.plan
}
func (s *simulation) setProps(n string, desired Props) {
	for _, k := range changed(s.current[n].Props, desired) {
		var val *string
		if v, ok := desired[k]; ok {
			val = &v
		}
		s.step(Op{Kind: "prop", Names: []string{n}, Key: k, Value: val})
	}
}
func blendProps(base, ours, theirs Props, n string) Props {
	result := maps.Clone(ours)
	if result == nil {
		result = Props{}
	}
	type value struct {
		val    string
		exists bool
	}
	get := func(m Props, k string) value { v, ok := m[k]; return value{v, ok} }
	for _, k := range changed(base, theirs) {
		v := mergeValue(get(base, k), get(ours, k), get(theirs, k), n)
		if v.exists {
			result[k] = v.val
		} else {
			delete(result, k)
		}
	}
	return result
}
func modeProps(pr Props, node Node) Props {
	out := maps.Clone(pr)
	if out == nil {
		out = Props{}
	}
	for k, yes := range map[string]bool{"svn:executable": node[0] == "100755", "svn:special": node[0] == "120000"} {
		if yes {
			out[k] = "Kg=="
		} else {
			delete(out, k)
		}
	}
	return out
}
func validResolution(t *Task, n string, s State) bool {
	r, ok := t.Resolutions[n]
	return ok && r.Tip == t.Tip && r.Anchor == t.Anchor && reflect.DeepEqual(r.State, s)
}
func (s *simulation) mergeFiles(t *Task, base, tip Tree, files []string, moves, source map[string]string) Tree {
	result := Tree{}
	conflicts := []string{}
	against := map[string]string{}
	for _, n := range files {
		current := s.current[n]
		problem := catch(func() {
			if old, ok := source[n]; ok {
				if current.Node != absent {
					fail("移动目标已存在", n)
				}
				result[n] = s.p.mergeNode(base[old], s.current[old].Node, tip[n], n)
				if result[n] == absent {
					fail("移动源已删除", old)
				}
			} else if _, ok := moves[n]; ok {
				result[n] = absent
			} else if validResolution(t, n, current) {
				result[n] = tip[n]
			} else {
				result[n] = s.p.mergeNode(base[n], current.Node, tip[n], n)
			}
		})
		if problem != nil {
			conflicts = append(conflicts, n)
			if source[n] == "" && isRegular(base[n]) && isRegular(current.Node) && isRegular(tip[n]) {
				against[n] = current.Node[1]
			}
		}
	}
	if len(conflicts) > 0 {
		panic(failure{"合并与主工程改动冲突", conflicts, against})
	}
	return result
}
func isRegular(n Node) bool { return n[0] == "100644" || n[0] == "100755" }
func (s *simulation) applyFile(n string, node Node, freshTask bool) {
	cur := s.current[n]
	item := cur.item()
	if cur.Node == node {
		if freshTask && node != absent && item == "unversioned" {
			s.parents(n)
			s.act("add", n)
		}
		return
	}
	if item == "deleted" || cur.Node == directory {
		fail("重叠的 SVN 删除或目录变更", n)
	}
	if node == absent {
		if item == "unversioned" {
			s.write(n, absent)
		} else if cur.related() {
			fail("路径已有移动或复制记录", n)
		} else {
			s.act("delete", n)
		}
		return
	}
	fresh := cur.Node == absent
	if fresh {
		s.parents(n)
	}
	s.write(n, node)
	if fresh {
		s.act("add", n)
	} else if (item == "normal" || item == "added") && cur.Node[0] != node[0] {
		s.setProps(n, modeProps(s.current[n].Props, node))
	}
}
func (p *Project) planMerge(t *Task) Plan {
	base := overlay(p.tree(t.Anchor), t.BaseOverlay)
	tip := overlay(p.tree(t.Tip), t.TipOverlay)
	files := changed(base, tip)
	props := changed(t.BaseProps, t.TipProps)
	adds := difference(t.TipDirs, t.BaseDirs)
	dels := difference(t.BaseDirs, t.TipDirs)
	names := union(files, props, adds, dels)
	es := entries(p.root, "--", ".")
	safeArea(p.root, names, es)
	removed := set(dels)
	for _, n := range files {
		if tip[n] == absent {
			removed[n] = true
		}
		if tip[n][0] == "120000" {
			linkSafe(p.root, n, p.linkText(tip[n]))
		}
	}
	for _, n := range dels {
		dir := pathAt(p.root, n)
		if fi, e := os.Lstat(dir); e == nil && fi.IsDir() {
			for _, d := range must(os.ReadDir(dir)) {
				child := filepath.Join(n, d.Name())
				if !removed[child] {
					fail("待删除目录含有其他改动", child)
				}
			}
		}
	}
	for n := range es {
		if !removed[n] && within(n, dels) {
			fail("待删除目录含有其他 SVN 路径", n)
		}
	}
	s := p.simulate(withParents(names))
	defer s.close()
	moves := p.renames(t.Anchor, t.Tip, base, tip)
	sources := map[string]string{}
	for a, b := range moves {
		sources[b] = a
	}
	result := s.mergeFiles(t, base, tip, files, moves, sources)
	for _, n := range files {
		if base[n] == absent || tip[n] != absent {
			continue
		}
		v := s.current[n]
		if v.Group != nil {
			fail("结构变更路径有 SVN changelist", n)
		}
		if moves[n] == "" && (v.item() == "normal" || v.item() == "added") && !maps.Equal(v.Props, t.BaseProps[n]) {
			fail("待删除路径的 SVN 属性已变化", n)
		}
	}
	for _, n := range dirOrder(adds, false) {
		v := s.current[n]
		if (v.Node != absent && v.Node != directory) || v.item() == "deleted" {
			fail("新增目录的路径已被占用", n)
		}
		s.parents(n)
		if v.Node == absent {
			s.act("mkdir", n)
		}
		if v.item() == "unversioned" {
			s.act("add", n)
		}
	}
	for _, old := range keys(moves) {
		n := moves[old]
		v := s.current[old]
		if v.item() == "normal" && !v.related() {
			s.parents(n)
			s.act("move", old, n)
		} else if v.item() != "unversioned" {
			fail("移动源已有 SVN 调度", old)
		}
	}
	for _, n := range files {
		s.applyFile(n, result[n], base[n] == absent)
	}
	for _, n := range dirOrder(dels, true) {
		v := s.current[n]
		if v.Node == absent {
			continue
		}
		if v.Node != directory || !maps.Equal(v.Props, t.BaseProps[n]) || v.related() || v.Group != nil {
			fail("目录状态发生变化", n)
		}
		if v.item() == "unversioned" {
			s.act("rmdir", n)
		} else {
			s.act("delete-dir", n)
		}
	}
	for _, n := range props {
		if removed[n] {
			continue
		}
		old := n
		if sources[n] != "" {
			old = sources[n]
		}
		v := s.current[n]
		if v.item() != "normal" && v.item() != "added" {
			fail("属性目标必须是 SVN 跟踪的路径", n)
		}
		s.setProps(n, blendProps(t.BaseProps[old], v.Props, t.TipProps[n], n))
	}
	return s.finish()
}
func (p *Project) planRollback(b *Batch) Plan {
	ns := keys(b.Before)
	safeArea(p.root, ns, entries(p.root, "--", "."))
	s := p.simulate(ns)
	defer s.close()
	desired := States{}
	conflicts := []string{}
	for _, n := range ns {
		old, end, now := b.Before[n], b.After[n], s.current[n]
		if reflect.DeepEqual(old, end) {
			continue
		}
		if e := catch(func() {
			if !reflect.DeepEqual(now.SVN, end.SVN) || !reflect.DeepEqual(now.Group, end.Group) {
				fail("SVN 状态已变化", n)
			}
			if !reflect.DeepEqual(old.SVN, end.SVN) && (now.Node != end.Node || !maps.Equal(now.Props, end.Props)) {
				fail("结构变更后路径又被修改", n)
			}
			v := old
			v.Node = p.mergeNode(end.Node, now.Node, old.Node, n)
			v.Props = blendProps(end.Props, now.Props, old.Props, n)
			desired[n] = v
			if end.Node == directory && old.Node == absent {
				for _, child := range must(os.ReadDir(pathAt(p.root, n))) {
					f := filepath.Join(n, child.Name())
					if _, ok := b.Before[f]; !ok {
						fail("新增目录有其他内容", f)
					}
				}
			}
		}); e != nil {
			if len(e.Paths) == 0 {
				panic(*e)
			}
			conflicts = append(conflicts, e.Paths...)
		}
	}
	if len(conflicts) > 0 {
		fail("撤回与当前主工程冲突", conflicts...)
	}
	var revertNew, revertDeleted, restore, removeDirs []string
	for n, v := range desired {
		if !reflect.DeepEqual(b.Before[n].SVN, b.After[n].SVN) {
			if b.After[n].item() == "deleted" {
				revertDeleted = append(revertDeleted, n)
			} else {
				revertNew = append(revertNew, n)
			}
		}
		if v.Node == absent && b.After[n].Node == directory {
			removeDirs = append(removeDirs, n)
		} else {
			restore = append(restore, n)
		}
	}
	for _, n := range append(dirOrder(revertNew, true), dirOrder(revertDeleted, false)...) {
		if s.current[n].item() != "unversioned" {
			s.act("revert", n)
		}
	}
	for _, n := range append(dirOrder(restore, false), dirOrder(removeDirs, true)...) {
		v := desired[n]
		cur := s.current[n]
		if cur.Node != v.Node {
			switch {
			case cur.Node == directory && v.Node == absent:
				s.act("rmdir", n)
			case v.Node == directory && cur.Node == absent:
				s.act("mkdir", n)
			default:
				s.write(n, v.Node)
			}
		}
		if v.item() == "added" && s.current[n].item() == "unversioned" {
			s.act("add", n)
		}
		if i := s.current[n].item(); i == "added" || i == "normal" {
			s.setProps(n, v.Props)
		}
	}
	plan := s.finish()
	for n, v := range desired {
		if !reflect.DeepEqual(plan.After[n], v) {
			fail("撤回预演未还原路径", n)
		}
	}
	return plan
}
func (p *Project) verifyStates(root string, want States) {
	got := p.inspect(root, keys(want), false)
	if ns := changed(want, got); len(ns) > 0 {
		fail("主工程状态与预演不一致", ns...)
	}
}
func (p *Project) report(plan Plan, dry bool) M {
	ns := changed(plan.Before, plan.After)
	ops := []M{}
	for _, s := range plan.Steps {
		ops = append(ops, M{"operation": s.Op.Kind, "paths": s.Op.Names})
	}
	r := M{"paths": ns, "operations": ops}
	if dry {
		a, b := Tree{}, Tree{}
		props := map[string]M{}
		for _, n := range ns {
			old, new := plan.Before[n], plan.After[n]
			if old.Node != absent && old.Node != directory {
				a[n] = old.Node
			}
			if new.Node != absent && new.Node != directory {
				b[n] = new.Node
			}
			d := M{}
			for _, k := range changed(old.Props, new.Props) {
				d[k] = M{"before_base64": opt(old.Props, k), "after_base64": opt(new.Props, k)}
			}
			if len(d) > 0 {
				props[n] = d
			}
		}
		r["dry_run"] = true
		r["diff"] = p.diff(a, b)
		r["property_changes"] = props
	}
	return r
}
func opt(m Props, k string) *string {
	if v, ok := m[k]; ok {
		return &v
	}
	return nil
}
func (p *Project) resolve(t *Task, n, against string) M {
	p.requirePoint(t)
	f := catch(func() { p.planMerge(t) })
	if against == "" || f == nil || f.Against[n] != against {
		fail("请重新核对当前主工程冲突文件", n)
	}
	st := p.inspect(p.root, []string{n}, false)[n]
	if st.Node[1] != against {
		fail("主工程文件已变化", n)
	}
	if t.Resolutions == nil {
		t.Resolutions = map[string]Resolution{}
	}
	t.Resolutions[n] = Resolution{st, t.Tip, t.Anchor}
	p.save(t)
	return M{"name": t.Name, "resolved": n, "checkpoint": t.Tip}
}
