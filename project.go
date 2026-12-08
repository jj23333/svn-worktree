package main

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"

	"github.com/BurntSushi/toml"
	_ "github.com/mattn/go-sqlite3"
)

type M = map[string]any
type failure struct {
	Message string            `json:"error"`
	Paths   []string          `json:"paths"`
	Against map[string]string `json:"against,omitempty"`
}

func (f failure) Error() string            { return f.Message }
func fail(message string, paths ...string) { panic(failure{message, unique(paths), nil}) }
func check(e error) {
	if e != nil {
		fail(e.Error())
	}
}
func must[T any](v T, e error) T { check(e); return v }

// catch confines recoverable CLI failures to the operation that can handle them.
func catch(fn func()) (problem *failure) {
	defer func() {
		if v := recover(); v != nil {
			if f, ok := v.(failure); ok {
				problem = &f
			} else {
				panic(v)
			}
		}
	}()
	fn()
	return
}
func jsonData(v any) []byte               { return must(json.Marshal(v)) }
func decode[T any](b []byte) T            { var v T; check(json.Unmarshal(b, &v)); return v }
func keys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }
func unique(ns []string) []string {
	a := append([]string{}, ns...)
	sort.Strings(a)
	return slices.Compact(a)
}
func union(groups ...[]string) []string {
	var a []string
	for _, g := range groups {
		a = append(a, g...)
	}
	return unique(a)
}
func changed[V any](a, b map[string]V) []string {
	ns := []string{}
	for _, n := range union(keys(a), keys(b)) {
		x, k := a[n]
		y, j := b[n]
		if k != j || !reflect.DeepEqual(x, y) {
			ns = append(ns, n)
		}
	}
	return ns
}
func set(ss []string) map[string]bool {
	m := map[string]bool{}
	for _, s := range ss {
		m[s] = true
	}
	return m
}
func difference(a, b []string) []string {
	var r = []string{}
	exclude := set(b)
	for _, n := range a {
		if !exclude[n] {
			r = append(r, n)
		}
	}
	return r
}
func dirOrder(ns []string, deep bool) []string {
	a := slices.Clone(ns)
	slices.SortFunc(a, func(x, y string) int {
		d := strings.Count(x, "/") - strings.Count(y, "/")
		if d == 0 {
			return strings.Compare(x, y)
		}
		if deep {
			return -d
		}
		return d
	})
	return a
}
func args(head []string, tail ...string) []string { return append(slices.Clone(head), tail...) }
func command(dir string, env []string, input io.Reader, out io.Writer, name string, argv ...string) error {
	cmd := exec.Command(name, argv...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin = input
	cmd.Stdout = out
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s: %w %s", name, argv[0], err, strings.TrimSpace(stderr.String()))
	}
	return nil
}
func output(dir string, env []string, input io.Reader, name string, argv ...string) []byte {
	var out bytes.Buffer
	check(command(dir, env, input, &out, name, argv...))
	return out.Bytes()
}

var gitEnv = func() []string {
	var env []string
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "GIT_") {
			env = append(env, v)
		}
	}
	return append(env, "GIT_AUTHOR_NAME=svn-wt", "GIT_AUTHOR_EMAIL=local@svn-wt", "GIT_COMMITTER_NAME=svn-wt", "GIT_COMMITTER_EMAIL=local@svn-wt", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
}()
var gitOptions = []string{"-c", "core.hooksPath=/dev/null", "-c", "pack.threads=1"}

// Limit buffering in native object I/O without overriding Git's text-diff policy.
var objectOptions = args(gitOptions, "-c", "core.bigFileThreshold=8m")

func git(dir string, argv ...string) []byte {
	return output(dir, gitEnv, nil, "git", args(gitOptions, argv...)...)
}
func svn(dir string, argv ...string) []byte {
	return output(dir, nil, nil, "svn", args([]string{"--non-interactive"}, argv...)...)
}
func trim(b []byte) string { return strings.TrimSuffix(string(b), "\n") }
func exists(p string) bool {
	_, e := os.Lstat(p)
	if errors.Is(e, os.ErrNotExist) || errors.Is(e, syscall.ENOTDIR) {
		return false
	}
	check(e)
	return true
}
func tempDir(parent string) string { return must(os.MkdirTemp(parent, ".svn-wt-")) }
func rel(n string, root bool) string {
	if n == "" || filepath.IsAbs(n) || strings.ContainsRune(n, 0) {
		fail("无效相对路径", n)
	}
	for _, v := range strings.Split(n, "/") {
		if v == ".." || strings.EqualFold(v, ".git") || strings.EqualFold(v, ".svn") {
			fail("路径越界或包含版本管理目录", n)
		}
	}
	n = filepath.Clean(n)
	if !root && n == "." {
		fail("需要项目内的相对路径")
	}
	return n
}
func pathAt(root, n string) string {
	n = rel(n, false)
	for parent := filepath.Dir(n); parent != "."; parent = filepath.Dir(parent) {
		fi, e := os.Lstat(filepath.Join(root, parent))
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		check(e)
		if !fi.IsDir() {
			fail("父路径不是独立目录", parent)
		}
	}
	return filepath.Join(root, n)
}
func under(n, d string) bool { return d == "." || n == d || strings.HasPrefix(n, d+"/") }
func within(n string, ds []string) bool {
	for _, d := range ds {
		if under(n, d) {
			return true
		}
	}
	return false
}
func linkSafe(root, n, dst string) {
	if filepath.IsAbs(dst) {
		fail("绝对符号链接无法隔离", n)
	}
	// Resolve existing symlinks one component at a time, including before '..'.
	parts := strings.Split(filepath.Join(filepath.Dir(n), "."), "/")
	parts = append(parts, strings.Split(dst, "/")...)
	var stack []string
	links := 0
	for len(parts) > 0 {
		s := parts[0]
		parts = parts[1:]
		switch s {
		case "", ".":
			continue
		case "..":
			if len(stack) == 0 {
				fail("符号链接越界", n)
			}
			stack = stack[:len(stack)-1]
			continue
		}
		if strings.EqualFold(s, ".git") || strings.EqualFold(s, ".svn") {
			fail("符号链接指向版本管理目录", n)
		}
		p := filepath.Join(root, filepath.Join(stack...), s)
		st, e := os.Lstat(p)
		if e != nil && !errors.Is(e, os.ErrNotExist) && !errors.Is(e, syscall.ENOTDIR) {
			check(e)
		}
		if e == nil && st.Mode()&os.ModeSymlink != 0 {
			links++
			if links > 40 {
				fail("符号链接循环", n)
			}
			to := must(os.Readlink(p))
			if filepath.IsAbs(to) {
				fail("符号链接越界", n)
			}
			parts = append(strings.Split(to, "/"), parts...)
			continue
		}
		stack = append(stack, s)
	}
}

type Config struct {
	SensitivePatterns []string `json:"sensitive_patterns,omitempty" toml:"sensitive_patterns"`
	Include           []string `json:"include" toml:"include"`
	Exclude           []string `json:"exclude" toml:"exclude"`
	Shared            []string `json:"shared" toml:"shared"`
	ReadonlyExternals []string `json:"readonly_externals,omitempty" toml:"readonly_externals"`
}

const defaultConfig = "include = [\".\"]\nexclude = []\nshared = [\"AGENTS.md\", \"CLAUDE.md\", \".agents/skills\", \".claude/skills\", \".codex/skills\"]\nreadonly_externals = []\n"

func (c Config) excluded(n string) bool {
	if within(n, c.ReadonlyExternals) {
		return true
	}
	for _, d := range c.Exclude {
		if under(n, d) {
			return true
		} // Python fnmatch permits '*' to span '/'.
		ok, _ := filepath.Match(strings.ReplaceAll(d, "/", "\x01"), strings.ReplaceAll(n, "/", "\x01"))
		if ok {
			return true
		}
	}
	return false
}
func (c Config) selected(n string) bool {
	return (within(n, c.Include) || within(n, c.Shared)) && !c.excluded(n)
}
func (c Config) needed(n string) bool {
	if c.selected(n) {
		return true
	}
	for _, d := range args(c.Include, c.Shared...) {
		if under(d, n) {
			return true
		}
	}
	return false
}

type Node [2]string

var absent Node
var directory = Node{"dir", ""}

func (n Node) MarshalJSON() ([]byte, error) {
	if n == absent {
		return []byte("null"), nil
	}
	return json.Marshal([2]string(n))
}

type Tree = map[string]Node
type Props = map[string]string
type Properties = map[string]Props
type Checkpoint struct {
	Commit  string `json:"commit"`
	Message string `json:"message"`
}
type PendingPoint struct {
	Checkpoint
	Parent    string     `json:"parent"`
	Props     Properties `json:"props"`
	Dirs      []string   `json:"dirs"`
	ExtraDirs *[]string  `json:"extra_dirs,omitempty"`
}
type Task struct {
	Name           string                `json:"name"`
	Config         Config                `json:"config"`
	Boundaries     []string              `json:"boundaries"`
	Baseline       string                `json:"baseline"`
	Anchor         string                `json:"anchor"`
	Tip            string                `json:"tip"`
	BaseOverlay    Tree                  `json:"base_overlay"`
	TipOverlay     Tree                  `json:"tip_overlay"`
	BaseProps      Properties            `json:"base_props"`
	TipProps       Properties            `json:"tip_props"`
	WorkProps      Properties            `json:"work_props"`
	BaseDirs       []string              `json:"base_dirs"`
	TipDirs        []string              `json:"tip_dirs"`
	TipExtraDirs   *[]string             `json:"tip_extra_dirs,omitempty"`
	Dirs           []string              `json:"dirs,omitempty"`
	State          string                `json:"state"`
	Created        int64                 `json:"created"`
	LastMerge      *int64                `json:"last_merge"`
	Checkpoints    []Checkpoint          `json:"checkpoints"`
	Pending        *PendingPoint         `json:"pending_checkpoint,omitempty"`
	SharedPending  []string              `json:"shared_pending,omitempty"`
	Syncing        map[string][2]Node    `json:"syncing,omitempty"`
	Resolutions    map[string]Resolution `json:"resolutions,omitempty"`
	Recovered      string                `json:"recovered_files,omitempty"`
	Retirement     *Retirement           `json:"retirement,omitempty"`
	DiscardPreview string                `json:"discard_preview,omitempty"`
	RetireCleanup  *retireCleanup        `json:"retire_cleanup,omitempty"`
}
type Project struct {
	root, home, repo string
	db               *sql.DB
	trees            map[string]Tree
	blobs            *blobReader
}

func discover(start string) string {
	p := must(filepath.Abs(start))
	var val string
	if catch(func() { val = trim(svn(p, "info", "--show-item", "wc-root", "--", ".")) }) != nil {
		val = trim(git(p, "config", "--local", "--get", "svnwt.project"))
	}
	return must(filepath.EvalSymlinks(val))
}
func project(root string) *Project {
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(root)))
	home := filepath.Join(filepath.Dir(root), ".svn-worktrees", filepath.Base(root)+"-"+key[:16])
	return &Project{root: root, home: home, repo: filepath.Join(home, "repository.git"), trees: map[string]Tree{}}
}
func (p *Project) open(init bool) func() {
	if init {
		check(os.MkdirAll(p.home, 0700))
	}
	lock := must(os.OpenFile(filepath.Join(p.home, "lock"), os.O_CREATE|os.O_RDWR, 0600))
	good := false
	defer func() {
		if !good {
			lock.Close()
		}
	}()
	check(syscall.Flock(int(lock.Fd()), syscall.LOCK_EX))
	uri := url.URL{Scheme: "file", Path: filepath.Join(p.home, "state.sqlite")}
	p.db = must(sql.Open("sqlite3", uri.String()+"?_busy_timeout=5000"))
	p.db.SetMaxOpenConns(1)
	p.trees = map[string]Tree{}
	good = true
	return func() {
		if p.blobs != nil {
			p.blobs.close()
			p.blobs = nil
		}
		p.db.Close()
		lock.Close()
	}
}
func (p *Project) g(argv ...string) []byte {
	return git("", args([]string{"--git-dir", p.repo}, argv...)...)
}
func (p *Project) sql(q string, params ...any) sql.Result { return must(p.db.Exec(q, params...)) }
func (p *Project) identity(init bool) {
	var x struct {
		Entry struct {
			URL  string `xml:"url"`
			UUID string `xml:"repository>uuid"`
		} `xml:"entry"`
	}
	check(xml.Unmarshal(svn(p.root, "info", "--xml"), &x))
	if init {
		p.sql(`CREATE TABLE IF NOT EXISTS project(uuid TEXT,url TEXT); CREATE TABLE IF NOT EXISTS tasks(name TEXT PRIMARY KEY,data TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS snapshots(task TEXT,commit_id TEXT,data TEXT,PRIMARY KEY(task,commit_id));
 CREATE TABLE IF NOT EXISTS merges(id INTEGER PRIMARY KEY,data TEXT NOT NULL,state TEXT NOT NULL,cursor INTEGER NOT NULL,task TEXT NOT NULL,kind TEXT NOT NULL);
 CREATE INDEX IF NOT EXISTS merge_state ON merges(state);`)
	}
	var uuid, u string
	e := p.db.QueryRow("SELECT uuid,url FROM project").Scan(&uuid, &u)
	if init && errors.Is(e, sql.ErrNoRows) {
		p.sql("INSERT INTO project VALUES(?,?)", x.Entry.UUID, x.Entry.URL)
	} else {
		check(e)
		if uuid != x.Entry.UUID || u != x.Entry.URL {
			fail("主工作副本的仓库或 URL 已变化")
		}
	}
	if init {
		conf := filepath.Join(p.home, "config.toml")
		if !exists(conf) {
			check(os.WriteFile(conf, []byte(defaultConfig), 0600))
		}
		if !exists(p.repo) {
			git("", "init", "--bare", "--object-format=sha1", "--template=", p.repo)
		}
		for _, v := range [][2]string{{"svnwt.project", p.root}, {"gc.auto", "0"}, {"gc.pruneExpire", "never"}, {"core.fsync", "all"}, {"core.autocrlf", "false"}} {
			p.g("config", v[0], v[1])
		}
		check(os.MkdirAll(filepath.Join(p.repo, "info"), 0700))
		check(os.WriteFile(filepath.Join(p.repo, "info", "attributes"), []byte("* -text -ident -filter -working-tree-encoding\n"), 0600))
		check(os.MkdirAll(filepath.Join(p.home, "worktrees"), 0700))
	}
}
func (p *Project) config() Config {
	c := Config{Include: []string{"."}, Exclude: []string{}, Shared: []string{}, SensitivePatterns: []string{".env", ".env.*", ".ssh", ".aws", ".npmrc", "*.pem", "*.key", "*.p12", "id_rsa", "id_ed25519"}}
	meta := must(toml.DecodeFile(filepath.Join(p.home, "config.toml"), &c))
	if len(meta.Undecoded()) > 0 || len(c.Include) == 0 {
		fail("配置支持 include、exclude、shared、readonly_externals、sensitive_patterns，include 至少包含一个目录")
	}
	for _, pattern := range c.SensitivePatterns {
		if _, err := filepath.Match(pattern, ""); err != nil {
			fail("无效的 sensitive_patterns 匹配规则", pattern)
		}
	}
	for _, ss := range [][]string{c.Include, c.Exclude, c.Shared} {
		for i, n := range ss {
			ss[i] = rel(n, true)
		}
	}
	for i, n := range c.ReadonlyExternals {
		n = rel(n, false)
		if strings.ContainsAny(n, "\r\n") {
			fail("external 路径不能包含换行符", n)
		}
		for _, other := range c.ReadonlyExternals[:i] {
			if under(n, other) || under(other, n) {
				fail("只读 external 配置路径重复或嵌套", n, other)
			}
		}
		c.ReadonlyExternals[i] = n
	}
	return c
}

var taskName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

func (p *Project) taskdir(n string) string {
	if !taskName.MatchString(n) || strings.Contains(n, "..") || strings.HasSuffix(n, ".") || strings.HasSuffix(n, ".lock") {
		fail("无效任务名", n)
	}
	return filepath.Join(p.home, "worktrees", n)
}
func (p *Project) tasks() []*Task {
	rr := must(p.db.Query("SELECT data FROM tasks ORDER BY name"))
	defer rr.Close()
	out := []*Task{}
	for rr.Next() {
		var s []byte
		check(rr.Scan(&s))
		out = append(out, decode[*Task](s))
	}
	check(rr.Err())
	return out
}
func (p *Project) task(name string) *Task {
	p.taskdir(name)
	var s []byte
	if e := p.db.QueryRow("SELECT data FROM tasks WHERE name=?", name).Scan(&s); errors.Is(e, sql.ErrNoRows) {
		fail("找不到任务", name)
	} else {
		check(e)
	}
	return decode[*Task](s)
}
func (p *Project) save(t *Task) {
	p.sql("INSERT OR REPLACE INTO tasks VALUES(?,?)", t.Name, string(jsonData(t)))
}
func (p *Project) snapshot(t *Task, id string, dirs []string, props Properties) {
	p.sql("INSERT OR REPLACE INTO snapshots VALUES(?,?,?)", t.Name, id, string(jsonData(M{"dirs": dirs, "props": props})))
}
