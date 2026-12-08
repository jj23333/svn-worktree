package main

import (
	"bufio"
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

type signature struct {
	Device, Inode      uint64
	Size, Mtime, Ctime int64
	Mode               uint32
}

func signatureOf(info os.FileInfo) signature {
	s := info.Sys().(*syscall.Stat_t)
	return signature{uint64(s.Dev), s.Ino, s.Size, s.Mtim.Nano(), s.Ctim.Nano(), s.Mode}
}

type cachedFile struct {
	Stat   signature
	Node   Node
	Stored bool
}
type Snapshot struct {
	Files Tree
	Dirs  []string
}

func overlay(base, over Tree) Tree {
	v := maps.Clone(base)
	for n, node := range over {
		if node == absent {
			delete(v, n)
		} else {
			v[n] = node
		}
	}
	return v
}
func (p *Project) tree(commit string) Tree {
	if v, ok := p.trees[commit]; ok {
		return v
	}
	files := Tree{}
	raw := p.g("ls-tree", "-rz", commit)
	for _, v := range bytes.Split(raw, []byte{0}) {
		if len(v) == 0 {
			continue
		}
		info, n, _ := bytes.Cut(v, []byte{'\t'})
		f := strings.Fields(string(info))
		if len(f) != 3 || f[1] != "blob" {
			fail("工作区包含不支持的 Git 子模块")
		}
		files[rel(string(n), false)] = Node{f[0], f[2]}
	}
	p.trees[commit] = files
	return files
}
func (p *Project) makeTree(files Tree) string {
	tmp := tempDir(p.home)
	defer os.RemoveAll(tmp)
	env := args(gitEnv, "GIT_INDEX_FILE="+filepath.Join(tmp, "index"))
	var in bytes.Buffer
	for _, n := range keys(files) {
		v := files[n]
		fmt.Fprintf(&in, "%s %s\t%s%c", v[0], v[1], n, 0)
	}
	g := args(gitOptions, "--git-dir", p.repo)
	output("", env, &in, "git", args(g, "update-index", "-z", "--index-info")...)
	return trim(output("", env, nil, "git", args(g, "write-tree")...))
}
func (p *Project) commit(files Tree, msg, parent string) string {
	a := []string{"commit-tree", p.makeTree(files), "-m", msg}
	if parent != "" {
		a = append(a, "-p", parent)
	}
	return trim(p.g(a...))
}
func (p *Project) diff(a, b Tree) string {
	return string(p.g("diff", "--no-ext-diff", "--no-textconv", p.makeTree(a), p.makeTree(b), "--"))
}
func (p *Project) blob(s string) string {
	return trim(output("", gitEnv, strings.NewReader(s), "git", args(objectOptions, "--git-dir", p.repo, "hash-object", "-w", "--stdin")...))
}

// One process streams all requested objects for this locked CLI invocation.
type blobReader struct {
	cmd    *exec.Cmd
	in     io.WriteCloser
	out    io.ReadCloser
	reader *bufio.Reader
}

func (b *blobReader) close() { b.in.Close(); b.out.Close(); _ = b.cmd.Wait() }
func (p *Project) stream(oid string, w io.Writer) {
	if p.blobs == nil {
		cmd := exec.Command("git", args(objectOptions, "--git-dir", p.repo, "cat-file", "--batch")...)
		cmd.Env = gitEnv
		in := must(cmd.StdinPipe())
		out := must(cmd.StdoutPipe())
		check(cmd.Start())
		p.blobs = &blobReader{cmd, in, out, bufio.NewReader(out)}
	}
	b := p.blobs
	_, err := fmt.Fprintln(b.in, oid)
	check(err)
	line := must(b.reader.ReadString('\n'))
	fields := strings.Fields(line)
	if len(fields) != 3 || fields[0] != oid || fields[1] != "blob" {
		fail("无效的 Git 对象 " + oid)
	}
	size := must(strconv.ParseInt(fields[2], 10, 64))
	_, err = io.CopyN(w, b.reader, size)
	check(err)
	if must(b.reader.ReadByte()) != '\n' {
		fail("Git 对象读取失败")
	}
}
func (p *Project) linkText(n Node) string {
	var b strings.Builder
	p.stream(n[1], &b)
	return b.String()
}
func hashReader(size int64, r io.Reader) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d%c", size, 0)
	n := must(io.Copy(h, r))
	if n != size {
		fail("文件在读取期间发生变化")
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}
func hashFile(path string, size int64) string {
	f := must(os.Open(path))
	defer f.Close()
	return hashReader(size, f)
}
func modeOf(fi os.FileInfo) string {
	switch {
	case fi.IsDir():
		return "dir"
	case fi.Mode()&os.ModeSymlink != 0:
		return "120000"
	case fi.Mode().IsRegular():
		if fi.Mode()&0100 != 0 {
			return "100755"
		}
		return "100644"
	default:
		fail("不支持特殊文件", fi.Name())
	}
	return ""
}
func (p *Project) node(path string, store bool) Node {
	fi, e := os.Lstat(path)
	if errors.Is(e, os.ErrNotExist) {
		return absent
	}
	check(e)
	m := modeOf(fi)
	if m == "dir" {
		return directory
	}
	var id string
	if m == "120000" {
		s := must(os.Readlink(path))
		if store {
			id = p.blob(s)
		} else {
			id = hashReader(int64(len(s)), strings.NewReader(s))
		}
	} else if store {
		id = trim(p.g("-c", "core.bigFileThreshold=8m", "hash-object", "-w", "--no-filters", "--", path))
	} else {
		id = hashFile(path, fi.Size())
	}
	if signatureOf(must(os.Lstat(path))) != signatureOf(fi) {
		fail("文件在读取期间发生变化", path)
	}
	return Node{m, id}
}
func quotedPath(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 32 || c >= 127 {
			fmt.Fprintf(&b, "\\%03o", c)
		} else {
			if c == '"' || c == '\\' {
				b.WriteByte('\\')
			}
			b.WriteByte(c)
		}
	}
	b.WriteString("\"\n")
	return b.String()
}

// Git may have stored a blob loose or in a pack. Checking through Git avoids
// compressing an existing large blob again just to discover its object ID.
func (p *Project) storedBlobs(ids []string) map[string]bool {
	found := make(map[string]bool, len(ids))
	if len(ids) == 0 {
		return found
	}
	in := strings.NewReader(strings.Join(ids, "\n") + "\n")
	raw := output("", gitEnv, in, "git", args(gitOptions, "--git-dir", p.repo, "cat-file", "--batch-check=%(objectname) %(objecttype)")...)
	fields := strings.Fields(string(raw))
	if len(fields) != 2*len(ids) {
		fail("Git 对象查询结果不完整")
	}
	for i, id := range ids {
		if fields[2*i] != id {
			fail("Git 对象查询结果与输入不符")
		}
		switch fields[2*i+1] {
		case "blob":
			found[id] = true
		case "missing":
		default:
			fail("Git 对象类型与文件不符", id)
		}
	}
	return found
}
func atomicFile(path string, fn func(*os.File)) {
	f := must(os.CreateTemp(filepath.Dir(path), ".svn-wt-"))
	defer os.Remove(f.Name())
	defer f.Close()
	fn(f)
	check(f.Sync())
	check(f.Close())
	check(os.Rename(f.Name(), path))
	syncDir(filepath.Dir(path))
}
func syncDir(path string) { f := must(os.Open(path)); defer f.Close(); check(f.Sync()) }

// walkSnapshot applies the same boundaries to the preflight and object import.
// Directories are reported with nil info; file sizes come from lstat.
func (p *Project) walkSnapshot(root string, c Config, boundaries []string, visit func(string, os.FileInfo)) {
	excluded := set(boundaries)
	if len(c.ReadonlyExternals) > 0 && root != p.root {
		for _, n := range externalBoundaries(root) {
			excluded[n] = true
		}
	}
	check(filepath.WalkDir(root, func(path string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if path == root {
			return nil
		}
		n := must(filepath.Rel(root, path))
		skip := strings.EqualFold(d.Name(), ".git") || strings.EqualFold(d.Name(), ".svn") || excluded[n] || c.excluded(n) || !c.needed(n)
		if d.IsDir() {
			if skip || exists(filepath.Join(path, ".svn")) || exists(filepath.Join(path, ".git")) {
				return filepath.SkipDir
			}
			visit(n, nil)
			return nil
		}
		if skip || !c.selected(n) {
			return nil
		}
		fi := must(d.Info())

		mode := modeOf(fi)
		if mode == "120000" {
			linkSafe(root, n, must(os.Readlink(path)))
		}
		visit(n, fi)
		return nil
	}))
}

// Cache entries are hints for snapshots. Actual integration preimages are hashed
// independently. ctime also invalidates equal-size edits with restored mtimes.
func (p *Project) scan(root string, c Config, boundaries []string, store bool) Snapshot {
	out := Snapshot{Tree{}, []string{}}
	cachePath := filepath.Join(p.home, fmt.Sprintf("stat-%x.json", sha256.Sum256([]byte(root))))
	cache := map[string]cachedFile{}
	if b, e := os.ReadFile(cachePath); e == nil {
		cache = decode[map[string]cachedFile](b)
	} else if !errors.Is(e, os.ErrNotExist) {
		check(e)
	}
	pending := []string{}
	stats := map[string]signature{}
	var knownIDs []string
	dirty := false
	p.walkSnapshot(root, c, boundaries, func(n string, fi os.FileInfo) {
		if fi == nil {
			out.Dirs = append(out.Dirs, n)
			return
		}
		path := filepath.Join(root, n)
		sig := signatureOf(fi)
		v := cache[n]
		if v.Stat == sig && (!store || v.Stored) {
			out.Files[n] = v.Node
			return
		}
		if store && fi.Mode().IsRegular() {
			pending = append(pending, n)
			stats[n] = sig
			if v.Stat == sig {
				knownIDs = append(knownIDs, v.Node[1])
			}
			return
		}
		val := p.node(path, store)
		out.Files[n] = val
		cache[n] = cachedFile{sig, val, store}
		dirty = true
	})
	if len(pending) > 0 {
		var input strings.Builder
		found := p.storedBlobs(knownIDs)
		blobIDs := make(map[string]string, len(pending))
		imports := []string{}
		for _, n := range pending {
			v := cache[n]
			if v.Stat == stats[n] && found[v.Node[1]] {
				blobIDs[n] = v.Node[1]
				continue
			}
			imports = append(imports, n)
			input.WriteString(quotedPath(filepath.Join(root, n)))
		}
		if len(imports) > 0 {
			ids := strings.Fields(string(output("", gitEnv, strings.NewReader(input.String()), "git", args(objectOptions, "--git-dir", p.repo, "hash-object", "-w", "--no-filters", "--stdin-paths")...)))
			if len(ids) != len(imports) {
				fail("Git 对象数量与输入不符")
			}
			for i, n := range imports {
				blobIDs[n] = ids[i]
			}
		}
		for _, n := range pending {
			fi := must(os.Lstat(filepath.Join(root, n)))
			if signatureOf(fi) != stats[n] {
				fail("创建快照期间文件发生变化", n)
			}
			v := Node{modeOf(fi), blobIDs[n]}
			out.Files[n] = v
			cache[n] = cachedFile{stats[n], v, true}
		}
		dirty = true
	}
	for n := range cache {
		if c.selected(n) && out.Files[n] == absent {
			delete(cache, n)
			dirty = true
		}
	}
	if dirty {
		atomicFile(cachePath, func(f *os.File) { _, e := f.Write(jsonData(cache)); check(e) })
	}
	slices.Sort(out.Dirs)
	return out
}
func (p *Project) put(path string, node Node) {
	if node == absent {
		e := syscall.Unlink(path)
		if !errors.Is(e, os.ErrNotExist) {
			check(e)
		}
		syncDir(filepath.Dir(path))
		return
	}
	if node[0] == "120000" {
		tmp := tempDir(filepath.Dir(path))
		defer os.RemoveAll(tmp)
		src := filepath.Join(tmp, "link")
		check(os.Symlink(p.linkText(node), src))
		check(os.Rename(src, path))
		syncDir(filepath.Dir(path))
		return
	}
	mode := os.FileMode(0644)
	if fi, e := os.Lstat(path); e == nil && fi.Mode().IsRegular() {
		mode = fi.Mode().Perm()
	}
	if node[0] == "100755" && mode&0100 == 0 {
		mode |= (mode & 0444) >> 2
	} else if node[0] == "100644" && mode&0100 != 0 {
		mode &^= 0111
	}
	atomicFile(path, func(f *os.File) { p.stream(node[1], f); check(f.Chmod(mode)) })
}
func (p *Project) renames(old, new string, base, tip Tree) map[string]string {
	result := map[string]string{}
	// Avoid asking Git to detect renames when one side of a rename is absent.
	deleted, added := false, false
	for n := range base {
		if _, ok := tip[n]; !ok {
			deleted = true
			break
		}
	}
	for n := range tip {
		if _, ok := base[n]; !ok {
			added = true
			break
		}
	}
	if !deleted || !added {
		return result
	}
	r := bufio.NewScanner(bytes.NewReader(p.g("diff", "--name-status", "-z", "-M", old, new, "--")))
	r.Split(splitNUL)
	for r.Scan() {
		code := r.Text()
		if !r.Scan() {
			fail("Git diff 缺少路径")
		}
		a := r.Text()
		if strings.HasPrefix(code, "R") {
			if !r.Scan() {
				fail("Git diff 缺少移动目标")
			}
			b := r.Text()
			if base[a] != absent && tip[a] == absent && base[b] == absent && tip[b] != absent {
				result[a] = b
			}
		}
	}
	check(r.Err())
	return result
}
func splitNUL(data []byte, atEOF bool) (int, []byte, error) {
	if i := bytes.IndexByte(data, 0); i >= 0 {
		return i + 1, data[:i], nil
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}
