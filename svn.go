package main

import (
	"bytes"
	"encoding/base64"
	"encoding/xml"
	"os"
	"path/filepath"
	"strings"
)

type wcStatus struct {
	Item     string  `xml:"item,attr"`
	Rev      *string `xml:"revision,attr"`
	Props    string  `xml:"props,attr"`
	Copied   *string `xml:"copied,attr"`
	From     *string `xml:"moved-from,attr"`
	To       *string `xml:"moved-to,attr"`
	External bool    `xml:"file-external,attr"`
	Conflict bool    `xml:"tree-conflicted,attr"`
	Switched bool    `xml:"switched,attr"`
	Locked   bool    `xml:"wc-locked,attr"`
	Group    *string `xml:"-"`
}
type wcEntry struct {
	Path   string   `xml:"path,attr"`
	Status wcStatus `xml:"wc-status"`
}
type entryGroup struct {
	Name    *string   `xml:"name,attr"`
	Entries []wcEntry `xml:"entry"`
}

func entries(root string, opts ...string) map[string]wcStatus {
	var x struct {
		Targets []entryGroup `xml:"target"`
		Groups  []entryGroup `xml:"changelist"`
	}
	check(xml.Unmarshal(svn(root, args([]string{"status", "--xml", "--verbose", "--ignore-externals"}, opts...)...), &x))
	result := map[string]wcStatus{}
	for _, g := range append(x.Targets, x.Groups...) {
		for _, e := range g.Entries {
			s := e.Status
			s.Group = g.Name
			result[cleanSVN(root, e.Path)] = s
		}
	}
	return result
}
func cleanSVN(root, n string) string {
	if filepath.IsAbs(n) {
		n = must(filepath.Rel(root, n))
	}
	return filepath.Clean(n)
}
func target(n string) string { return "./" + n + "@" }
func readProperties(root string, opts ...string) Properties {
	var x struct {
		Targets []struct {
			Path   string `xml:"path,attr"`
			Values []struct {
				Name     string `xml:"name,attr"`
				Encoding string `xml:"encoding,attr"`
				Value    string `xml:",chardata"`
			} `xml:"property"`
		} `xml:"target"`
	}
	check(xml.Unmarshal(svn(root, args([]string{"proplist", "--xml", "--verbose"}, opts...)...), &x))
	out := Properties{}
	for _, t := range x.Targets {
		pr := Props{}
		for _, v := range t.Values {
			value := v.Value
			if v.Encoding != "base64" {
				value = base64.StdEncoding.EncodeToString([]byte(value))
			} else {
				value = strings.Join(strings.Fields(value), "")
			}
			pr[v.Name] = value
		}
		out[cleanSVN(root, t.Path)] = pr
	}
	return out
}
func boundaries(es map[string]wcStatus) []string {
	ns := []string{}
	for n, s := range es {
		if s.External || s.Item == "external" {
			ns = append(ns, n)
		}
	}
	return unique(ns)
}

type State struct {
	Node  Node       `json:"node"`
	SVN   [5]*string `json:"svn"`
	Props Props      `json:"props"`
	Group *string    `json:"changelist"`
}
type States = map[string]State

func (s State) item() string  { return *s.SVN[0] }
func (s State) related() bool { return s.SVN[2] != nil || s.SVN[3] != nil || s.SVN[4] != nil }
func (p *Project) inspect(root string, ns []string, store bool) States {
	out := States{}
	missing := Tree{}
	for len(ns) > 0 {
		chunk := ns[:min(100, len(ns))]
		ns = ns[len(chunk):]
		targets := []string{}
		for _, n := range chunk {
			targets = append(targets, target(n))
		}
		es := entries(root, args([]string{"--no-ignore", "--depth", "empty", "--"}, targets...)...)
		tracked := []string{}
		for _, n := range chunk {
			s := es[n]
			switch s.Item {
			case "", "none", "ignored":
				s.Item = "unversioned"
			case "modified":
				s.Item = "normal"
			}
			if (s.Item != "normal" && s.Item != "added" && s.Item != "deleted" && s.Item != "unversioned") || s.Conflict || s.Switched || s.External || s.Locked || s.Props == "conflicted" {
				fail("SVN 状态需要先处理 ("+s.Item+")", n)
			}
			for _, ptr := range []*string{s.From, s.To} {
				if ptr != nil {
					*ptr = cleanSVN(root, *ptr)
				}
			}
			st := State{p.node(pathAt(root, n), false), [5]*string{&s.Item, s.Rev, s.Copied, s.From, s.To}, Props{}, s.Group}
			out[n] = st
			if store && st.Node != absent && st.Node != directory && !exists(filepath.Join(p.repo, "objects", st.Node[1][:2], st.Node[1][2:])) {
				missing[n] = st.Node
			}
			if s.Item == "added" || s.Item == "normal" {
				tracked = append(tracked, target(n))
			}
		}
		if len(tracked) > 0 {
			for n, pr := range readProperties(root, args([]string{"--depth", "empty", "--"}, tracked...)...) {
				if s, ok := out[n]; ok {
					s.Props = pr
					out[n] = s
				}
			}
		}
	}
	// Most preimages are already in the private object store. Batch the others,
	// and verify the imported content matches the exact state we inspected.
	var candidates []string
	for _, node := range missing {
		candidates = append(candidates, node[1])
	}
	packed := p.storedBlobs(candidates)
	var paths, ids []string
	for _, n := range keys(missing) {
		v := missing[n]
		if packed[v[1]] {
			continue
		}
		path := pathAt(root, n)
		if v[0] == "120000" {
			if p.blob(must(os.Readlink(path))) != v[1] {
				fail("预演期间文件变化", n)
			}
		} else {
			paths = append(paths, quotedPath(path))
			ids = append(ids, v[1])
		}
	}
	if len(paths) > 0 {
		raw := output("", gitEnv, strings.NewReader(strings.Join(paths, "")), "git", args(objectOptions, "--git-dir", p.repo, "hash-object", "-w", "--no-filters", "--stdin-paths")...)
		if strings.Join(strings.Fields(string(raw)), " ") != strings.Join(ids, " ") {
			fail("预演期间文件变化")
		}
	}
	return out
}
func safeArea(root string, names []string, es map[string]wcStatus) {
	blocked := boundaries(es)
	for n, s := range es {
		if s.Switched || s.Conflict || s.Props == "conflicted" || s.Item == "conflicted" || s.Item == "obstructed" || s.Item == "incomplete" {
			blocked = append(blocked, n)
		}
	}
	for _, n := range names {
		pathAt(root, n)
		if within(n, blocked) {
			fail("目标位于外部工作副本、切换目录或 SVN 冲突范围内", n)
		}
		for d := n; d != "."; d = filepath.Dir(d) {
			for _, admin := range []string{".git", ".svn"} {
				if exists(filepath.Join(root, d, admin)) {
					fail("目标位于嵌套工作副本中", n)
				}
			}
		}
	}
}
func withParents(names []string) []string {
	a := set(names)
	for _, n := range names {
		for d := filepath.Dir(n); d != "."; d = filepath.Dir(d) {
			a[d] = true
		}
	}
	return keys(a)
}
func (p *Project) mergeNode(base, ours, theirs Node, n string) Node {
	if ours == base || ours == theirs {
		return theirs
	}
	if theirs == base {
		return ours
	}
	for _, v := range []Node{base, ours, theirs} {
		if v[0] != "100644" && v[0] != "100755" {
			fail("新增、删除或类型变更发生冲突", n)
		}
	}
	m := mergeValue(base[0], ours[0], theirs[0], n)
	if ours[1] == base[1] || ours[1] == theirs[1] {
		return Node{m, theirs[1]}
	}
	if theirs[1] == base[1] {
		return Node{m, ours[1]}
	}
	tmp := tempDir(p.home)
	defer os.RemoveAll(tmp)
	paths := []string{filepath.Join(tmp, "ours"), filepath.Join(tmp, "base"), filepath.Join(tmp, "theirs")}
	for i, v := range []Node{ours, base, theirs} {
		p.put(paths[i], v)
	}
	if e := command("", gitEnv, nil, &bytes.Buffer{}, "git", args(gitOptions, "merge-file", "--", paths[0], paths[1], paths[2])...); e != nil {
		fail("文件内容无法自动合并", n)
	}
	return Node{m, p.node(paths[0], true)[1]}
}
func mergeValue[T comparable](base, ours, theirs T, n string) T {
	if ours == base || ours == theirs {
		return theirs
	}
	if theirs == base {
		return ours
	}
	fail("双方修改重叠", n)
	return ours
}
