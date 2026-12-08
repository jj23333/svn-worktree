package tests

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"svn-worktree/internal/testutil"
)

var cliPath string

func TestMain(m *testing.M) {
	testutil.DispatchSVN()
	if path := os.Getenv("SVN_WT_TEST_BINARY"); path != "" {
		cliPath = path
		os.Exit(m.Run())
	}
	// Standalone go test builds its own CLI. make test supplies the release build.
	dir, err := os.MkdirTemp("", "svn-wt-test-bin-")
	if err != nil {
		panic(err)
	}
	cliPath = filepath.Join(dir, "svn-wt")
	cmd := exec.Command("go", "build", "-p", "1", "-trimpath", "-tags", "sqlite_omit_load_extension", "-o", cliPath, ".")
	cmd.Dir = ".."
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		os.RemoveAll(dir)
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

type result struct {
	Path                           string
	ConfigFile                     string `json:"config_file"`
	MergeID                        int    `json:"merge_id"`
	LastMerge                      int    `json:"last_merge"`
	Anchor                         string
	Checkpoint                     string
	Paths, Uncheckpointed, Pending []string
	AlreadyMerged                  bool `json:"already_merged"`
	Against                        map[string]string
	Diff, Error, State             string
	Healthy                        bool
	SharedPending                  []string `json:"shared_pending"`
	LocalEdits                     []string `json:"local_edits"`
	Interrupted                    []struct {
		Completed int `json:"completed_steps"`
		Next      struct{ Op []json.RawMessage }
	}
}

type workflow struct {
	t                                          *testing.T
	root, wc, repo, config, lines, url, binary string
	env                                        []string
}

func newWorkflow(t *testing.T) *workflow {
	t.Helper()
	root := t.TempDir()
	w := &workflow{t: t, root: root, wc: filepath.Join(root, "main"), repo: filepath.Join(root, "svn"), binary: cliPath}
	w.url = (&url.URL{Scheme: "file", Path: w.repo}).String()
	w.run(root, "svnadmin", "create", w.repo)
	w.run(root, "svn", "checkout", w.url, w.wc)
	var lines strings.Builder
	for i := 0; i < 30; i++ {
		fmt.Fprintf(&lines, "line %d\n", i)
	}
	w.lines = lines.String()
	w.write(w.wc, "common", w.lines)
	w.write(w.wc, "plain", "original\n")
	w.write(w.wc, "AGENTS.md", "rules v1\n")
	w.svn("add", "common", "plain", "AGENTS.md")
	w.svn("commit", "-m", "initial")
	w.config = w.cli("init").ConfigFile
	t.Cleanup(func() {
		// Retire the fixture's management path under its lock before TempDir
		// walks it. A last watcher tick can otherwise create watch-error
		// between ReadDir and rmdir on teardown.
		admin := filepath.Dir(w.config)
		lock, err := os.Open(filepath.Join(admin, "lock"))
		w.must(err)
		defer lock.Close()
		w.must(syscall.Flock(int(lock.Fd()), syscall.LOCK_EX))
		w.must(os.Rename(admin, filepath.Join(root, "finished-management")))
	})
	return w
}

func runCommand(dir string, env []string, name string, args ...string) ([]byte, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("%s %q: %w (%s; stdout %s)", name, args, err, stderr.Bytes(), out)
	}
	return out, nil
}

func (w *workflow) run(dir, name string, args ...string) string {
	w.t.Helper()
	out, err := runCommand(dir, nil, name, args...)
	w.must(err)
	return string(out)
}
func (w *workflow) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}
func (w *workflow) svn(args ...string) string {
	w.t.Helper()
	return w.run(w.wc, "svn", args...)
}
func (w *workflow) call(dir string, code int, dst any, args ...string) {
	w.t.Helper()
	out, err := runCommand(dir, w.env, w.binary, append([]string{"--json"}, args...)...)
	var exit *exec.ExitError
	if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != code) {
		w.t.Fatal(err)
	}
	if err == nil && code != 0 {
		w.t.Fatalf("%v unexpectedly succeeded: %s", args, out)
	}
	if dst != nil {
		w.must(json.Unmarshal(out, dst))
	}
}
func (w *workflow) cli(args ...string) result {
	w.t.Helper()
	var v result
	w.call(w.wc, 0, &v, args...)
	return v
}
func (w *workflow) reject(args ...string) result {
	w.t.Helper()
	var v result
	w.call(w.wc, 1, &v, args...)
	return v
}
func (w *workflow) list(args ...string) []result {
	w.t.Helper()
	var v []result
	w.call(w.wc, 0, &v, args...)
	return v
}
func (w *workflow) add(n string) string {
	w.t.Helper()
	return w.cli("add", n).Path
}
func (w *workflow) checkpoint(n string) {
	w.t.Helper()
	w.cli("checkpoint", n, "-m", "tested")
}
func (w *workflow) merge(n string) string {
	w.t.Helper()
	return strconv.Itoa(w.cli("merge", n).MergeID)
}
func (w *workflow) write(dir, n, s string) {
	w.t.Helper()
	w.must(os.WriteFile(filepath.Join(dir, n), []byte(s), 0644))
}
func (w *workflow) read(dir, n string) string {
	w.t.Helper()
	b, e := os.ReadFile(filepath.Join(dir, n))
	w.must(e)
	return string(b)
}
func (w *workflow) replace(dir, n, old, new string) {
	w.t.Helper()
	s := w.read(dir, n)
	if !strings.Contains(s, old) {
		w.t.Fatalf("missing %q in %s", old, n)
	}
	w.write(dir, n, strings.ReplaceAll(s, old, new))
}
func (w *workflow) change(dir string, line int, text string) {
	w.t.Helper()
	w.replace(dir, "common", fmt.Sprintf("line %d\n", line), text+"\n")
}
func (w *workflow) mkdir(dir, n string) {
	w.t.Helper()
	w.must(os.MkdirAll(filepath.Join(dir, n), 0755))
}
func (w *workflow) remove(dir, n string) {
	w.t.Helper()
	w.must(os.Remove(filepath.Join(dir, n)))
}
func (w *workflow) exists(dir, n string, expected bool) {
	w.t.Helper()
	_, err := os.Lstat(filepath.Join(dir, n))
	if err != nil && !os.IsNotExist(err) {
		w.t.Fatal(err)
	}
	w.eq(err == nil, expected)
}
func (w *workflow) eq(got, want any) {
	w.t.Helper()
	if !reflect.DeepEqual(got, want) {
		w.t.Fatalf("got %#v, want %#v", got, want)
	}
}
func (w *workflow) contains(s, sub string) {
	w.t.Helper()
	if !strings.Contains(s, sub) {
		w.t.Fatalf("missing %q in %q", sub, s)
	}
}
func (w *workflow) crash(task, fault string) {
	w.t.Helper()
	env, err := testutil.CrashSVN(w.t.TempDir(), w.wc, fault)
	w.must(err)
	_, err = runCommand(w.wc, env, w.binary, "merge", task)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		w.t.Fatalf("expected killed merge: %v", err)
	}
}
