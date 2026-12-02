package tests

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

type retireChange struct {
	Path, Kind, Property, Reason string
}

type retirement struct {
	Source, Checkpoint, Successor string
	SuccessorCheckpoint           string `json:"successor_checkpoint"`
	MergeID                       int    `json:"merge_id"`
	Covered                       []retireChange
	NeedsReview                   []retireChange `json:"needs_review"`
	PreviewID                     string         `json:"preview_id"`
	ReviewAccepted                bool           `json:"review_accepted"`
}

type retireResult struct {
	State, Error   string
	Retirement     retirement
	AlreadyRetired bool `json:"already_retired"`
	LastMerge      *int `json:"last_merge"`
	Paths          []string
}

func retireArgs(checkpoint, id string) []string {
	return []string{"retire", "A", "--by", "B", "--checkpoint", checkpoint, "--merge-id", id}
}

func (w *workflow) retirement(code int, args []string, opts ...string) retireResult {
	w.t.Helper()
	var out retireResult
	w.call(w.wc, code, &out, append(args, opts...)...)
	return out
}

func TestRetireCoverageAndGuards(t *testing.T) {
	w := newWorkflow(t)
	w.must(os.WriteFile(w.config, []byte("include=['.']\nexclude=['local']\nshared=[]\n"), 0600))
	for _, n := range []string{"rewrite", "gone", "omitted", "no-op", "mode", "partial", "props", "removed"} {
		w.write(w.wc, n, "original")
		w.svn("add", n)
	}
	w.svn("commit", "-m", "fixtures")
	a := w.add("A")
	// A's own previous merge remains authoritative and outside the pending delta.
	w.change(a, 1, "already integrated by A")
	w.checkpoint("A")
	aID, err := strconv.Atoi(w.merge("A"))
	w.must(err)
	b := w.add("B")
	for _, dir := range []string{a, b} {
		w.write(dir, "plain", "same")
		w.mkdir(dir, "empty")
		w.write(dir, "no-op", "already on main")
		w.write(dir, "partial", "already on main")
		w.must(os.Chmod(filepath.Join(dir, "partial"), 0755))
		w.remove(dir, "removed")
		w.must(os.Chmod(filepath.Join(dir, "mode"), 0755))
		w.must(os.Symlink("plain", filepath.Join(dir, "link")))
	}
	for _, n := range []string{"rewrite", "gone", "omitted"} {
		w.write(a, n, "from A")
	}
	w.write(b, "rewrite", "rewritten by B")
	w.remove(b, "gone")
	w.cli("propset", "A", "props", "test:same", "copied")
	w.cli("propset", "B", "props", "test:same", "copied")
	w.cli("propset", "A", "props", "test:other", "old idea")
	w.cli("propset", "B", "props", "test:other", "new idea")
	w.write(w.wc, "no-op", "already on main")
	w.write(w.wc, "partial", "already on main")
	checkpoint := w.cli("checkpoint", "A", "-m", "hand off").Checkpoint
	bPoint := w.cli("checkpoint", "B", "-m", "integrated").Checkpoint
	id := w.merge("B")
	w.cli("archive", "B")
	w.cli("remove", "B")
	w.exists(b, ".", false)
	args := retireArgs(checkpoint, id)
	beforeStatus, beforeDiff := w.svn("status"), w.svn("diff")
	history := w.run(w.wc, w.binary, "--json", "history")
	preview := w.retirement(0, args, "--dry-run").Retirement
	w.eq(preview.SuccessorCheckpoint, bPoint)
	w.eq(preview.Source, "A")
	w.eq(preview.Successor, "B")
	var covered, review []string
	for _, c := range preview.Covered {
		covered = append(covered, strings.TrimSuffix(c.Path+"/"+c.Property, "/"))
		w.eq(c.Reason, "batch_matches")
	}
	for _, c := range preview.NeedsReview {
		review = append(review, strings.TrimSuffix(c.Path+"/"+c.Property, "/")+" "+c.Reason)
	}
	w.eq(covered, []string{"empty", "link", "link/svn:special", "mode", "mode/svn:executable", "partial/svn:executable", "plain", "props/test:same", "removed"})
	w.eq(review, []string{"gone deleted_in_batch", "no-op not_changed_in_batch", "omitted not_in_batch", "partial different_change", "props/test:other different_result", "rewrite different_result"})
	w.run(w.wc, w.binary, append(args, "--dry-run")...)
	w.eq(w.cli("status", "A").State, "ready")
	w.reject("archive", "A")
	w.reject("remove", "A")
	w.retirement(1, args)
	w.retirement(1, args, "--preview", preview.PreviewID)
	w.retirement(1, args, "--preview", "wrong", "--accept-review")
	apply := []string{"--preview", preview.PreviewID, "--accept-review"}
	w.write(a, "plain", "later local change")
	w.eq(w.retirement(1, args, apply...).Paths, []string{"plain"})
	w.write(a, "plain", "index-only")
	w.run(a, "git", "add", "plain")
	w.write(a, "plain", "same")
	w.eq(w.retirement(1, args, apply...).Paths, []string{"plain"})
	w.eq(w.run(a, "git", "show", ":plain"), "index-only")
	w.run(a, "git", "reset", "-q", "--", "plain")
	w.mkdir(a, "local")
	w.write(a, "local/test.log", "ignored backup")
	w.write(a, "scratch", "my local test")
	w.run(a, "git", "config", "core.excludesFile", filepath.Join(w.root, "ignore"))
	w.write(w.root, "ignore", "*.log\n")
	for _, options := range [][]string{{"--dry-run"}, apply} {
		blocked := w.retirement(1, args, options...)
		w.eq(blocked.Paths, []string{"local/test.log", "scratch"})
		w.eq(blocked.Retirement.NeedsReview, preview.NeedsReview)
	}
	for _, n := range []string{"local/test.log", "scratch"} {
		w.must(os.Rename(filepath.Join(a, n), filepath.Join(w.root, filepath.Base(n))))
	}
	out := w.retirement(0, args, apply...)
	w.eq(out.State, "removed")
	w.eq(out.Retirement.ReviewAccepted, true)
	w.exists(a, ".", false)
	w.eq(w.read(w.root, "test.log"), "ignored backup")
	state := w.retirement(0, []string{"status", "A"})
	w.eq(*state.LastMerge, aID)
	w.eq(state.Retirement, out.Retirement)
	w.eq(w.retirement(0, args, apply...).AlreadyRetired, true)
	w.retirement(1, retireArgs(bPoint, id), apply...)
	w.eq(w.run(w.wc, w.binary, "--json", "history"), history)
	w.eq(w.svn("status"), beforeStatus)
	w.eq(w.svn("diff"), beforeDiff)
	w.eq(w.read(w.wc, "plain"), "same")
	w.eq(w.svn("propget", "test:other", "props"), "new idea\n")
	w.eq(strings.TrimSpace(w.run(w.root, "git", "--git-dir", filepath.Join(filepath.Dir(w.config), "repository.git"), "rev-parse", "refs/svn-wt/checkpoints/A/2")), checkpoint)
}

func TestRetireRequiresCurrentBatchAndCheckpoint(t *testing.T) {
	w := newWorkflow(t)
	a, b := w.add("A"), w.add("B")
	for _, dir := range []string{a, b} {
		w.write(dir, "plain", "from A")
	}
	aPoint := w.cli("checkpoint", "A", "-m", "handoff").Checkpoint
	w.checkpoint("B")
	first := w.merge("B")
	args := retireArgs(aPoint, first)
	r := w.retirement(0, args, "--dry-run").Retirement
	w.eq(len(r.NeedsReview), 0)
	w.reject("retire", "A", "--by", "A", "--checkpoint", aPoint, "--merge-id", first, "--dry-run")
	w.reject("retire", "A", "--by", "C", "--checkpoint", aPoint, "--merge-id", first, "--dry-run")
	w.change(b, 1, "unrelated")
	w.checkpoint("B")
	w.retirement(1, args, "--preview", r.PreviewID)
	second := w.merge("B")
	w.retirement(1, args, "--preview", r.PreviewID)
	args = retireArgs(aPoint, second)
	w.retirement(1, args, "--preview", r.PreviewID, "--accept-review")
	newPlan := w.retirement(0, args, "--dry-run").Retirement
	w.eq(newPlan.NeedsReview, []retireChange{{Path: "plain", Kind: "modify", Reason: "not_in_batch"}})
	w.retirement(1, args, "--preview", newPlan.PreviewID)
	w.cli("rollback", second)
	w.retirement(1, args, "--preview", newPlan.PreviewID, "--accept-review")
	w.retirement(1, args, "--dry-run")
	third := w.merge("B")
	args = retireArgs(aPoint, third)
	newPlan = w.retirement(0, args, "--dry-run").Retirement
	w.write(a, "new", "not in the old preview")
	aPoint = w.cli("checkpoint", "A", "-m", "more work").Checkpoint
	w.retirement(1, args, "--preview", newPlan.PreviewID, "--accept-review")
	w.retirement(1, retireArgs(aPoint, third), "--preview", newPlan.PreviewID, "--accept-review")
	w.exists(a, "new", true)
	args = retireArgs(aPoint, third)
	final := w.retirement(0, args, "--dry-run").Retirement
	w.eq(len(final.NeedsReview), 2)
	w.retirement(0, args, "--preview", final.PreviewID, "--accept-review")
}

func retireFixture(t *testing.T) (*workflow, string, []string, retirement) {
	w := newWorkflow(t)
	w.must(os.WriteFile(w.config, []byte("include=['.']\nshared=['AGENTS.md']\nexclude=['local']\n"), 0600))
	a, b := w.add("A"), w.add("B")
	for _, dir := range []string{a, b} {
		w.write(dir, "plain", "handed over")
	}
	point := w.cli("checkpoint", "A", "-m", "handoff").Checkpoint
	w.checkpoint("B")
	args := retireArgs(point, w.merge("B"))
	w.write(w.wc, "AGENTS.md", "synced")
	w.list("shared", "sync", "A")
	return w, a, args, w.retirement(0, args, "--dry-run").Retirement
}

// Inject an event at the real Git index check, after the receipt is durable.
// The staged case writes after Git has returned a clean comparison.
func retireGitHook(w *workflow, a, fault string) []string {
	bin := w.t.TempDir()
	git, err := exec.LookPath("git")
	w.must(err)
	script := `#!/bin/sh
case " $* " in
  *" diff --cached "*)
    if [ -d "$SHELF" ]; then
      case "$*:$FAULT" in
        *"/worktrees/A "*:before|*"/admin "*:isolated)
          kill -KILL "$PPID"; exit 1 ;;
        *"/worktrees/A "*:staged)
          "$NATIVE_GIT" "$@" || exit 1
          echo staged-only > "$TASK_DIR/plain"
          "$NATIVE_GIT" -C "$TASK_DIR" add plain || exit 1
          printf 'handed over' > "$TASK_DIR/plain"
          exit 0 ;;
        *"/admin "*:log)
          echo keep > "$TASK_DIR/background.log" ;;
      esac
    fi ;;
esac
exec "$NATIVE_GIT" "$@"
`
	w.must(os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0755))
	return []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "NATIVE_GIT=" + git,
		"TASK_DIR=" + a, "SHELF=" + filepath.Join(filepath.Dir(a), ".svn-wt-retire-A"), "FAULT=" + fault}
}

func retireDB(w *workflow) *sql.DB {
	db, err := sql.Open("sqlite3", filepath.Join(filepath.Dir(w.config), "state.sqlite"))
	w.must(err)
	w.t.Cleanup(func() { db.Close() })
	return db
}

func TestRetireRecovery(t *testing.T) {
	for _, phase := range []string{"before", "isolated", "after"} {
		t.Run(phase, func(t *testing.T) {
			w, a, args, plan := retireFixture(t)
			svnStatus, svnDiff := w.svn("status"), w.svn("diff")
			apply := []string{"--preview", plan.PreviewID}
			if phase == "after" {
				db := retireDB(w)
				_, err := db.Exec(`CREATE TRIGGER interrupt_receipt BEFORE INSERT ON tasks
					WHEN NEW.name='A' AND json_extract(NEW.data,'$.state')='removed'
					BEGIN SELECT RAISE(ABORT,'interrupted final receipt'); END`)
				w.must(err)
				w.contains(w.retirement(1, args, apply...).Error, "interrupted final receipt")
				_, err = db.Exec("DROP TRIGGER interrupt_receipt")
				w.must(err)
			} else {
				_, err := runCommand(w.wc, retireGitHook(w, a, phase), w.binary, append(args, apply...)...)
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
					t.Fatalf("expected interrupted retire, got %v", err)
				}
			}
			var d struct{ Interrupted []struct{ Kind, Task string } }
			w.call(w.wc, 1, &d, "doctor")
			w.eq(len(d.Interrupted), 1)
			w.eq(d.Interrupted[0].Kind, "retire")
			w.eq(d.Interrupted[0].Task, "A")
			w.exists(a, ".", phase != "after")
			if phase != "after" {
				w.write(a, "scratch", "during interruption")
				w.eq(w.reject("recover").Paths, []string{"scratch"})
				w.eq(w.read(a, "scratch"), "during interruption")
				w.remove(a, "scratch")
			}
			w.cli("recover")
			state := w.retirement(0, []string{"status", "A"})
			w.eq(state.State, "removed")
			w.eq(state.LastMerge, (*int)(nil))
			w.eq(state.Retirement.PreviewID, plan.PreviewID)
			w.eq(w.retirement(0, args, apply...).AlreadyRetired, true)
			w.eq(w.cli("doctor").Healthy, true)
			w.eq(w.svn("status"), svnStatus)
			w.eq(w.svn("diff"), svnDiff)
			w.exists(a, ".", false)
		})
	}
}

func TestRetireInterleavedWrites(t *testing.T) {
	for _, fault := range []string{"log", "staged"} {
		t.Run(fault, func(t *testing.T) {
			w, a, args, plan := retireFixture(t)
			w.run(a, "git", "config", "core.excludesFile", filepath.Join(w.root, "ignore"))
			w.write(w.root, "ignore", "*.log\n")
			w.env = retireGitHook(w, a, fault)
			result := w.retirement(1, args, "--preview", plan.PreviewID)
			w.env = nil
			w.eq(w.cli("status", "B").State, "merged")
			if fault == "log" {
				w.eq(result.Paths, []string{"background.log"})
				w.eq(w.read(a, "background.log"), "keep\n")
				w.remove(a, "background.log")
			} else {
				w.eq(result.Paths, []string{"plain"})
				w.eq(w.run(a, "git", "show", ":plain"), "staged-only\n")
				w.eq(w.read(a, "plain"), "handed over")
				w.run(a, "git", "reset", "-q", "--", "plain")
			}
			w.retirement(0, args, "--preview", plan.PreviewID)
		})
	}
}

func TestRetireWorktreeLockAndHiddenBackup(t *testing.T) {
	w, a, args, plan := retireFixture(t)
	w.run(a, "git", "worktree", "lock", "--reason", "editing", a)
	for _, opts := range [][]string{{"--dry-run"}, {"--preview", plan.PreviewID}} {
		w.contains(w.retirement(1, args, opts...).Error, "已锁定")
	}
	w.eq(w.cli("status", "A").State, "ready")
	w.eq(w.cli("status", "B").State, "merged")
	w.run(a, "git", "worktree", "unlock", a)
	w.mkdir(a, "local/.git")
	w.write(a, "local/.git/work-notes", "only copy")
	for _, opts := range [][]string{{"--dry-run"}, {"--preview", plan.PreviewID}} {
		w.eq(w.retirement(1, args, opts...).Paths, []string{"local/.git/work-notes"})
	}
	w.eq(w.read(a, "local/.git/work-notes"), "only copy")
}

func TestRetireProofWithinOneFile(t *testing.T) {
	w := newWorkflow(t)
	a, b := w.add("A"), w.add("B")
	for _, dir := range []string{a, b} {
		w.change(dir, 1, "A")
	}
	point := w.cli("checkpoint", "A", "-m", "line one").Checkpoint
	w.change(b, 20, "unrelated")
	w.checkpoint("B")
	w.merge("B")
	w.replace(b, "common", "unrelated\n", "line 20\n")
	w.checkpoint("B")
	args := retireArgs(point, w.merge("B"))
	plan := w.retirement(0, args, "--dry-run").Retirement
	w.eq(len(plan.Covered), 0)
	w.eq(plan.NeedsReview, []retireChange{{Path: "common", Kind: "modify", Reason: "different_change"}})
	w.retirement(1, args, "--preview", plan.PreviewID)
}

func TestRetireSharedDirectoryProperties(t *testing.T) {
	w := newWorkflow(t)
	w.mkdir(w.wc, "guide")
	w.write(w.wc, "guide/note", "shared")
	w.svn("add", "guide")
	w.svn("propset", "test:key", "old", "guide")
	w.svn("commit", "-m", "add guide fixture")
	w.must(os.WriteFile(w.config, []byte("include=['.']\nshared=['guide/note']\n"), 0600))
	w.add("A")
	w.cli("propdel", "A", "guide", "test:key")
	point := w.cli("checkpoint", "A", "-m", "keep directory").Checkpoint
	w.must(os.WriteFile(w.config, []byte("include=['.']\nshared=[]\n"), 0600))
	b := w.add("B")
	w.cli("propdel", "B", "guide", "test:key")
	w.checkpoint("B")
	id := w.merge("B")
	plan := w.retirement(0, retireArgs(point, id), "--dry-run").Retirement
	w.eq(plan.Covered, []retireChange{{Path: "guide", Kind: "property", Property: "test:key", Reason: "batch_matches"}})
	w.cli("rollback", id)
	w.remove(b, "guide/note")
	w.remove(b, "guide")
	w.checkpoint("B")
	args := retireArgs(point, w.merge("B"))
	plan = w.retirement(0, args, "--dry-run").Retirement
	w.eq(len(plan.Covered), 0)
	w.eq(plan.NeedsReview, []retireChange{{Path: "guide", Kind: "property", Property: "test:key", Reason: "deleted_in_batch"}})
	w.retirement(1, args, "--preview", plan.PreviewID)
}

func TestRetirePartialDirectory(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("requires directory permission enforcement")
	}
	w := newWorkflow(t)
	w.mkdir(w.wc, "z-last")
	w.write(w.wc, "z-last/keep", "checkpointed")
	w.svn("add", "z-last")
	w.svn("commit", "-m", "subdirectory")
	a, b := w.add("A"), w.add("B")
	for _, dir := range []string{a, b} {
		w.write(dir, "plain", "new")
	}
	point := w.cli("checkpoint", "A", "-m", "pass").Checkpoint
	w.checkpoint("B")
	args := retireArgs(point, w.merge("B"))
	plan := w.retirement(0, args, "--dry-run").Retirement
	dir := filepath.Join(a, "z-last")
	w.must(os.Chmod(dir, 0555))
	defer os.Chmod(dir, 0755)
	w.eq(w.retirement(1, args, "--preview", plan.PreviewID).Paths, []string{"z-last/keep"})
	w.exists(a, "plain", false)
	w.eq(w.read(dir, "keep"), "checkpointed")
	w.must(os.Chmod(dir, 0755))
	w.write(dir, "local.log", "after interruption")
	w.eq(w.reject("recover").Paths, []string{"z-last/local.log"})
	w.eq(w.read(dir, "local.log"), "after interruption")
	w.remove(dir, "local.log")
	w.cli("recover")
	w.exists(a, ".", false)
	w.eq(w.cli("doctor").Healthy, true)
}

func TestRecoverLegacyRetireIndex(t *testing.T) {
	w, a, args, plan := retireFixture(t)
	var original struct{ Retirement map[string]any }
	w.call(w.wc, 0, &original, append(args, "--dry-run")...)
	w.run(a, "git", "add", "AGENTS.md")
	tree := strings.TrimSpace(w.run(a, "git", "write-tree"))
	head := strings.TrimSpace(w.run(a, "git", "-c", "user.name=fixture", "-c", "user.email=local@example.com", "commit-tree", tree, "-p", plan.Checkpoint, "-m", "old cleanup"))
	original.Retirement["cleanup_head"] = head
	raw, err := json.Marshal(original.Retirement)
	w.must(err)
	db := retireDB(w)
	_, err = db.Exec(`UPDATE tasks SET data=json_set(data,'$.state','removing','$.retirement',json(?)) WHERE name='A'`, string(raw))
	w.must(err)
	w.write(a, "plain", "real staged change")
	w.run(a, "git", "add", "plain")
	w.write(a, "plain", "handed over")
	w.eq(w.reject("recover").Paths, []string{"AGENTS.md", "plain"})
	w.eq(w.run(a, "git", "show", ":plain"), "real staged change")
	w.run(a, "git", "reset", "-q", "--", "plain")
	w.cli("recover")
	w.eq(w.cli("status", "A").State, "removed")
}

func TestLegacyRetireAfterPartialGitRemoval(t *testing.T) {
	w, a, args, _ := retireFixture(t)
	var preview struct{ Retirement json.RawMessage }
	w.call(w.wc, 0, &preview, append(args, "--dry-run")...)
	db := retireDB(w)
	_, err := db.Exec(`UPDATE tasks SET data=json_set(data,'$.state','removing','$.retirement',json(?)) WHERE name='A'`, string(preview.Retirement))
	w.must(err)
	admin := strings.TrimSpace(w.run(a, "git", "rev-parse", "--absolute-git-dir"))
	w.must(os.Rename(admin, filepath.Join(w.root, "old-git-registration")))
	w.remove(a, "plain")
	w.write(a, "my-test", "new file in partial tree")
	w.eq(w.reject("recover").Paths, []string{"my-test"})
	w.eq(w.read(a, "my-test"), "new file in partial tree")
	w.remove(a, "my-test")
	w.cli("recover")
	w.eq(w.cli("status", "A").State, "removed")
	w.exists(a, ".", false)
}

func TestLegacyRetirementRequiresNewConsent(t *testing.T) {
	w := newWorkflow(t)
	a, b := w.add("A"), w.add("B")
	w.change(a, 1, "first")
	point := w.cli("checkpoint", "A", "-m", "one change").Checkpoint
	w.change(b, 1, "first")
	w.change(b, 20, "second")
	w.checkpoint("B")
	w.merge("B")
	w.replace(b, "common", "second\n", "line 20\n")
	w.checkpoint("B")
	args := retireArgs(point, w.merge("B"))
	var current struct{ Retirement map[string]any }
	w.call(w.wc, 0, &current, append(args, "--dry-run")...)
	old := current.Retirement
	old["covered"], old["needs_review"], old["preview_id"] = old["needs_review"], []any{}, "previous-version-approval"
	raw, err := json.Marshal(old)
	w.must(err)
	_, err = retireDB(w).Exec(`UPDATE tasks SET data=json_set(data,'$.state','removing','$.retirement',json(?)) WHERE name='A'`, string(raw))
	w.must(err)
	w.contains(w.reject("recover").Error, "重新运行")
	plan := w.retirement(0, args, "--dry-run").Retirement
	w.eq(len(plan.NeedsReview), 1)
	w.retirement(1, args, "--preview", plan.PreviewID)
	w.exists(a, "common", true)
	w.retirement(0, args, "--preview", plan.PreviewID, "--accept-review")
	w.exists(a, ".", false)
}
