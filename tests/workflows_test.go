package tests

import (
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

func TestThreeTasksAndRework(t *testing.T) {
	w := newWorkflow(t)
	w.change(w.wc, 0, "my original edit")
	w.write(w.wc, "untracked", "local")
	w.write(w.wc, "scheduled", "added by human")
	w.svn("add", "scheduled")
	// Return errors to the test goroutine after all three subprocesses finish.
	type creation struct {
		name, path string
		err        error
	}
	done := make(chan creation, 3)
	for _, name := range []string{"A", "B", "C"} {
		go func() {
			out, err := runCommand(w.wc, nil, w.binary, "--json", "add", name)
			var v result
			if err == nil {
				err = json.Unmarshal(out, &v)
			}
			done <- creation{name, v.Path, err}
		}()
	}
	dirs := map[string]string{}
	var failures []error
	for range 3 {
		r := <-done
		if r.err != nil {
			failures = append(failures, r.err)
		}
		dirs[r.name] = r.path
	}
	if len(failures) > 0 {
		t.Fatal(failures)
	}
	for _, wd := range dirs {
		w.eq(w.read(wd, "untracked"), "local")
		w.eq(w.read(wd, "scheduled"), "added by human")
		w.exists(wd, ".svn", false)
	}
	w.write(w.wc, "AGENTS.md", "rules v2\n")
	w.list("shared", "sync")
	for _, wd := range dirs {
		w.eq(w.read(wd, "AGENTS.md"), "rules v2\n")
	}
	a, b, c := dirs["A"], dirs["B"], dirs["C"]
	w.change(a, 5, "A v1")
	w.change(b, 15, "B v1")
	w.change(c, 5, "C v1")
	w.write(c, "c-only", "avoid partial writes")
	for _, n := range []string{"A", "B", "C"} {
		w.checkpoint(n)
	}
	preview := w.cli("merge", "A", "--dry-run")
	w.eq(preview.Paths, []string{"common"})
	w.contains(preview.Diff, "+A v1")
	w.eq(strings.Contains(w.read(w.wc, "common"), "A v1"), false)
	w.merge("A")
	w.merge("B")
	w.cli("resume", "A")
	w.change(w.wc, 25, "main work")
	w.replace(a, "common", "A v1", "A v2")
	w.cli("checkpoint", "A", "-m", "rework")
	w.merge("A")
	w.eq(w.reject("merge", "C").Paths, []string{"common"})
	w.exists(w.wc, "c-only", false)
	w.eq(w.cli("merge", "A").AlreadyMerged, true)
	s := w.read(w.wc, "common")
	for _, value := range []string{"my original edit", "A v2", "B v1", "main work"} {
		w.contains(s, value)
	}
	w.eq(strings.TrimSpace(w.run(w.root, "svnlook", "youngest", w.repo)), "1")
	conflict := w.reject("check", "C")
	resolved := strings.ReplaceAll(s, "A v2", "A v2 with C")
	w.write(c, "common", resolved)
	w.checkpoint("C")
	w.cli("resolve", "C", "common", "--against", conflict.Against["common"])
	w.merge("C")
	w.eq(w.read(w.wc, "common"), resolved)
	w.svn("commit", "-m", "accepted A, B and C")
	w.cli("archive", "A")
	w.cli("remove", "A")
	w.exists(a, ".", false)
	w.exists(b, ".", true)
}

func TestResolveContentConflict(t *testing.T) {
	w := newWorkflow(t)
	a := w.add("C")
	w.change(a, 5, "C feature")
	w.change(w.wc, 5, "main feature")
	w.checkpoint("C")
	oid := w.reject("check", "C").Against["common"]
	w.replace(a, "common", "C feature", "main feature plus C")
	w.checkpoint("C")
	w.cli("resolve", "C", "common", "--against", oid)
	w.contains(w.read(w.wc, "common"), "main feature\n")
	w.change(w.wc, 18, "post-review edit")
	refresh := w.reject("merge", "C").Against["common"]
	w.reject("resolve", "C", "common", "--against", oid)
	w.change(a, 18, "post-review edit")
	w.checkpoint("C")
	w.cli("resolve", "C", "common", "--against", refresh)
	w.merge("C")
	w.svn("commit", "-m", "accepted C")
	w.contains(w.read(w.wc, "common"), "main feature plus C")
	w.contains(w.read(w.wc, "common"), "post-review edit")
}

func TestSharedNotificationAndExplicitSync(t *testing.T) {
	w := newWorkflow(t)
	a, b := w.add("A"), w.add("B")
	w.write(a, "AGENTS.md", "proposed rules")
	w.eq(w.read(b, "AGENTS.md"), "rules v1\n")
	w.checkpoint("A")
	w.merge("A")
	end := time.Now().Add(10 * time.Second)
	for len(w.cli("status", "B").SharedPending) == 0 && time.Now().Before(end) {
		if w.read(b, "AGENTS.md") != "rules v1\n" {
			t.Fatal("watcher overwrote task B")
		}
		time.Sleep(100 * time.Millisecond)
	}
	w.eq(w.cli("status", "B").SharedPending, []string{"AGENTS.md"})
	w.cli("resume", "B")
	w.eq(w.read(b, "AGENTS.md"), "rules v1\n")
	w.list("shared", "sync", "B")
	w.eq(w.read(b, "AGENTS.md"), "proposed rules")
	w.eq(w.cli("status", "B").Uncheckpointed, []string{})
}

func TestStagedChangesAndCleanupGuards(t *testing.T) {
	w := newWorkflow(t)
	a := w.add("A")
	w.write(a, "plain", "staged only")
	w.run(a, "git", "add", "plain")
	w.write(a, "plain", "work file")
	w.eq(w.reject("checkpoint", "A", "-m", "review").Paths, []string{"plain"})
	w.eq(w.run(a, "git", "show", ":plain"), "staged only")
	w.run(a, "git", "add", "plain")
	w.checkpoint("A")
	w.reject("remove", "A")
	w.merge("A")
	w.svn("commit", "-m", "accepted")
	w.cli("archive", "A")
	w.write(a, "unrecorded", "keep")
	w.reject("remove", "A")
	w.eq(w.read(a, "unrecorded"), "keep")
}

func TestDirectoriesAndPropertyOnlyCheckpoints(t *testing.T) {
	w := newWorkflow(t)
	w.mkdir(w.wc, "old")
	w.write(w.wc, "old/child", "old child")
	w.svn("add", "old")
	w.svn("commit", "-m", "old tree")
	a := w.add("A")
	w.remove(a, "old/child")
	w.remove(a, "old")
	w.mkdir(a, "empty")
	w.cli("propset", "A", "empty", "custom:purpose", "runtime")
	w.checkpoint("A")
	w.write(w.wc, "old/human", "protect")
	w.contains(strings.Join(w.reject("check", "A").Paths, "\n"), "old/human")
	w.remove(w.wc, "old/human")
	id := w.merge("A")
	w.exists(w.wc, "old", false)
	w.eq(strings.TrimSpace(w.svn("propget", "custom:purpose", "empty")), "runtime")
	w.cli("rollback", id)
	w.eq(w.read(w.wc, "old/child"), "old child")
	w.exists(w.wc, "empty", false)
	w.eq(w.svn("status"), "")
}

func TestTaskOnlyEmptyDirectory(t *testing.T) {
	w := newWorkflow(t)
	a := w.add("A")
	w.mkdir(a, "empty")
	w.eq(w.cli("status", "A").Uncheckpointed, []string{"empty"})
	w.checkpoint("A")
	w.eq(w.cli("check", "A").Paths, []string{"empty"})
	w.merge("A")
	w.svn("commit", "-m", "empty directory")
	w.contains(w.run(w.root, "svnlook", "tree", w.repo), "empty/")
}

func TestBinaryConflictAndSymlinkBoundaries(t *testing.T) {
	w := newWorkflow(t)
	w.write(w.wc, "binary", "base\x00")
	w.svn("add", "binary")
	a := w.add("A")
	w.write(a, "binary", "task\x00")
	w.write(w.wc, "binary", "main\x00")
	w.checkpoint("A")
	w.eq(w.reject("merge", "A").Paths, []string{"binary"})
	w.eq(w.read(w.wc, "binary"), "main\x00")
	w.must(os.Symlink(filepath.Join(w.wc, "plain"), filepath.Join(a, "escape")))
	w.eq(w.reject("checkpoint", "A", "-m", "test").Paths, []string{"escape"})
}

func TestChangedPropertiesOnDeleteAndMove(t *testing.T) {
	w := newWorkflow(t)
	a := w.add("A")
	w.remove(a, "plain")
	w.checkpoint("A")
	w.svn("propset", "project:human", "keep", "plain")
	w.eq(w.reject("merge", "A").Paths, []string{"plain"})
	w.eq(w.svn("propget", "project:human", "plain"), "keep\n")
	b := w.add("B")
	const name = "renamed @ 文件"
	w.must(os.Rename(filepath.Join(b, "plain"), filepath.Join(b, name)))
	w.checkpoint("B")
	w.merge("B")
	w.exists(w.wc, name, true)
	w.eq(w.svn("propget", "project:human", name+"@"), "keep\n")
}

func TestScopeAndSharedEdits(t *testing.T) {
	w := newWorkflow(t)
	w.must(os.WriteFile(w.config, []byte("include = [\"src\", \"data\"]\nexclude = [\"src/cache\"]\nshared = [\"AGENTS.md\"]\n"), 0600))
	for _, n := range []string{"src", "src/cache", "data", "other"} {
		w.mkdir(w.wc, n)
		w.write(w.wc, filepath.Join(n, "file"), n)
	}
	a, b := w.add("A"), w.add("B")
	w.exists(a, "data/file", true)
	w.exists(a, "src/file", true)
	w.exists(a, "common", false)
	w.exists(a, "src/cache", false)
	w.write(a, "AGENTS.md", "new rules from task")
	w.eq(w.read(b, "AGENTS.md"), "rules v1\n")
	w.write(w.wc, "AGENTS.md", "independent manual update")
	w.eq(w.list("shared", "sync")[0].LocalEdits, []string{"AGENTS.md"})
	w.eq(w.read(a, "AGENTS.md"), "new rules from task")
	w.eq(w.read(b, "AGENTS.md"), "independent manual update")
	w.write(w.wc, "AGENTS.md", "rules v1\n")
	w.checkpoint("A")
	w.merge("A")
	w.list("shared", "sync", "B")
	w.eq(w.read(b, "AGENTS.md"), "new rules from task")
	var status result
	w.call(b, 0, &status, "status", "B")
	w.eq(status.Uncheckpointed, []string{})
	w.checkpoint("B")
	w.eq(w.cli("check", "B").Paths, []string{})
}

func TestStructuralMergeAndRollback(t *testing.T) {
	w := newWorkflow(t)
	w.svn("propset", "project:old", "retain me", "common")
	a := w.add("A")
	w.remove(a, "plain")
	w.must(os.Rename(filepath.Join(a, "common"), filepath.Join(a, "renamed")))
	w.mkdir(a, "newdir")
	data := make([]byte, 256)
	for i := range data {
		data[i] = byte(i)
	}
	w.write(a, "newdir/x", string(data))
	w.must(os.Symlink("x", filepath.Join(a, "newdir/link")))
	w.write(a, "newdir/script", "script\n")
	w.must(os.Chmod(filepath.Join(a, "newdir/script"), 0755))
	w.cli("propset", "A", "AGENTS.md", "project:key", "value")
	w.checkpoint("A")
	orig := w.svn("status")
	id := w.merge("A")
	w.eq(w.svn("propget", "project:old", "renamed"), "retain me\n")
	w.eq(w.svn("propget", "project:key", "AGENTS.md"), "value\n")
	w.contains(w.svn("status"), "moved from")
	link, err := os.Readlink(filepath.Join(w.wc, "newdir/link"))
	w.must(err)
	w.eq(link, "x")
	w.eq(w.svn("propget", "svn:executable", "newdir/script"), "*\n")
	w.cli("rollback", id, "--dry-run")
	w.cli("rollback", id)
	w.eq(w.svn("status"), orig)
	w.eq(w.read(w.wc, "common"), w.lines)
	w.exists(w.wc, "newdir", false)
	w.merge("A")
	w.svn("commit", "-m", "accepted")
	w.contains(w.run(w.root, "svnlook", "tree", w.repo), "newdir/")
}

func TestRecoverAfterNativeMove(t *testing.T) {
	w := newWorkflow(t)
	a := w.add("A")
	w.must(os.Rename(filepath.Join(a, "plain"), filepath.Join(a, "newname")))
	w.checkpoint("A")
	w.crash("A", "move")
	w.eq(string(w.reject("doctor").Interrupted[0].Next.Op[0]), `"move"`)
	w.cli("recover")
	w.eq(w.cli("doctor").Healthy, true)
	w.eq(w.read(w.wc, "newname"), "original\n")
	w.contains(w.svn("status"), "moved from")
}

func TestFileExternalBoundary(t *testing.T) {
	w := newWorkflow(t)
	w.svn("update")
	w.svn("propset", "svn:externals", "^/plain dependency", ".")
	w.svn("commit", "-m", "external file")
	w.svn("update")
	w.exists(w.wc, "dependency", true)
	a := w.add("A")
	w.exists(a, "dependency", false)
	w.eq(strings.TrimSpace(w.svn("propget", "svn:externals", ".")), "^/plain dependency")
}

func TestExecutableAndPropertyRework(t *testing.T) {
	w := newWorkflow(t)
	a := w.add("A")
	file := filepath.Join(a, "plain")
	w.must(os.Chmod(file, 0755))
	w.cli("propset", "A", "plain", "project:key", "first")
	w.checkpoint("A")
	w.merge("A")
	w.eq(w.svn("propget", "svn:executable", "plain"), "*\n")
	w.svn("propset", "project:human", "keep", "plain")
	w.must(os.Chmod(file, 0644))
	w.cli("propdel", "A", "plain", "project:key")
	w.checkpoint("A")
	id := w.merge("A")
	props := w.svn("proplist", "plain")
	w.eq(strings.Contains(props, "svn:executable"), false)
	w.eq(strings.Contains(props, "project:key"), false)
	w.contains(props, "project:human")
	w.cli("rollback", id)
	w.eq(w.svn("propget", "project:key", "plain"), "first\n")
	w.eq(w.svn("propget", "svn:executable", "plain"), "*\n")
	w.eq(w.svn("propget", "project:human", "plain"), "keep\n")
}

func TestStandaloneBinary(t *testing.T) {
	w := newWorkflow(t)
	dir := t.TempDir()
	w.binary = filepath.Join(dir, "svn-wt")
	data, err := os.ReadFile(cliPath)
	w.must(err)
	w.must(os.WriteFile(w.binary, data, 0755))
	for _, name := range []string{"git", "svn", "cp"} {
		path, err := exec.LookPath(name)
		w.must(err)
		w.must(os.Symlink(path, filepath.Join(dir, name)))
	}
	w.env = []string{"PATH=" + dir}
	a := w.add("isolated")
	w.write(a, "task-file", "built with Go")
	w.checkpoint("isolated")
	w.merge("isolated")
	w.eq(w.read(w.wc, "task-file"), "built with Go")
}

func TestCacheEqualSizeEditWithRestoredMtime(t *testing.T) {
	w := newWorkflow(t)
	a := w.add("fast-status")
	file := filepath.Join(a, "plain")
	before, err := os.Stat(file)
	w.must(err)
	w.eq(w.cli("status", "fast-status").Uncheckpointed, []string{})
	w.write(a, "plain", "modified\n")
	after, err := os.Stat(file)
	w.must(err)
	w.eq(after.Size(), before.Size())
	w.must(os.Chtimes(file, before.ModTime(), before.ModTime()))
	w.eq(w.cli("status", "fast-status").Uncheckpointed, []string{"plain"})
	w.checkpoint("fast-status")
	w.merge("fast-status")
	w.eq(w.read(w.wc, "plain"), "modified\n")
}

// Restore the previous release's actual SQL schema, rows and Git refs. Only
// checkout paths and SVN repository identity depend on the temporary directory.
func (w *workflow) restoreLegacy(scenario string) string {
	w.t.Helper()
	data, err := filepath.Abs(filepath.Join("testdata", scenario))
	w.must(err)
	home := filepath.Dir(w.config)
	store := filepath.Join(home, "repository.git")
	w.run(w.wc, "git", "--git-dir", store, "fetch", filepath.Join(data, "history.bundle"), "+refs/*:refs/*")
	wd := filepath.Join(home, "worktrees", "existing")
	w.run(w.wc, "git", "--git-dir", store, "worktree", "add", wd, "tasks/existing")
	dbfile := filepath.Join(home, "state.sqlite")
	w.must(os.Remove(dbfile))
	db, err := sql.Open("sqlite3", dbfile)
	w.must(err)
	defer db.Close()
	_, err = db.Exec(w.read(data, "state.sql"))
	w.must(err)
	uuid := strings.TrimSpace(w.svn("info", "--show-item", "repos-uuid"))
	_, err = db.Exec("INSERT INTO project(uuid,url) VALUES(?,?)", uuid, w.url)
	w.must(err)
	w.must(os.WriteFile(w.config, []byte("include = [\".\"]\nshared = []\n"), 0600))
	return wd
}

func TestUpgradeExistingWorkspaceAndMergeHistory(t *testing.T) {
	w := newWorkflow(t)
	wd := w.restoreLegacy("applied")
	w.write(w.wc, "plain", "old release change\n")
	state := w.cli("status", "existing")
	w.eq(state.LastMerge, 1)
	w.eq(state.Anchor, strings.TrimSpace(w.run(wd, "git", "rev-parse", "refs/svn-wt/checkpoints/existing/1")))
	w.cli("resume", "existing")
	w.write(wd, "plain", "reworked in Go\n")
	w.cli("checkpoint", "existing", "-m", "v2")
	second := w.merge("existing")
	w.eq(w.read(w.wc, "plain"), "reworked in Go\n")
	w.cli("rollback", second)
	w.eq(w.read(w.wc, "plain"), "old release change\n")
	w.cli("rollback", strconv.Itoa(state.LastMerge))
	w.eq(w.read(w.wc, "plain"), "original\n")
}

func TestRecoverInterruptedLegacyJournal(t *testing.T) {
	w := newWorkflow(t)
	w.restoreLegacy("interrupted")
	w.write(w.wc, "aaa", "manual edit during interruption")
	w.contains(w.reject("recover").Error, "路径已变化")
	w.eq(w.read(w.wc, "aaa"), "manual edit during interruption")
	w.write(w.wc, "aaa", "first")
	w.cli("recover")
	w.eq(w.list("history")[0].State, "applied")
	w.eq(w.read(w.wc, "common"), "second")
	w.eq(w.cli("doctor").Healthy, true)
}

func TestRecoverPartialGroup(t *testing.T) {
	w := newWorkflow(t)
	a := w.add("A")
	for _, n := range []string{"common", "plain"} {
		w.write(a, n, "new "+n+"\n")
	}
	w.checkpoint("A")
	w.crash("A", "writes")
	w.eq(w.reject("doctor").Interrupted[0].Completed, 0)
	w.write(w.wc, "plain", "original\n")
	w.cli("recover")
	w.eq(w.read(w.wc, "common"), "new common\n")
	w.eq(w.read(w.wc, "plain"), "new plain\n")
	w.eq(w.cli("doctor").Healthy, true)
}

func TestNativeUpdateConflictAndSafeInverse(t *testing.T) {
	w := newWorkflow(t)
	a := w.add("A")
	w.change(a, 5, "A")
	w.checkpoint("A")
	other := filepath.Join(w.root, "other")
	w.run(w.root, "svn", "checkout", w.url, other)
	w.change(other, 25, "from SVN")
	w.run(other, "svn", "commit", "-m", "upstream")
	w.svn("update")
	id := w.merge("A")
	w.change(w.wc, 15, "keep manual")
	w.cli("rollback", id)
	s := w.read(w.wc, "common")
	for _, v := range []string{"keep manual", "from SVN", "line 5\n"} {
		w.contains(s, v)
	}
	if len(w.cli("status", "A").Pending) == 0 {
		t.Fatal("expected pending changes")
	}
	id = w.merge("A")
	w.replace(w.wc, "common", "A\n", "manual conflict\n")
	w.eq(w.reject("rollback", id).Paths, []string{"common"})
	w.contains(w.read(w.wc, "common"), "manual conflict")
}
