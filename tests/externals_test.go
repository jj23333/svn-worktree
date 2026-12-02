package tests

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestReadonlyExternalConfigRejectsOrdinaryPaths(t *testing.T) {
	w := newWorkflow(t)
	for _, paths := range []string{`["plain"]`, `["../external"]`, `["."]`, `["a", "a/b"]`, `["a/b", "a"]`} {
		w.must(os.WriteFile(w.config, []byte("include=[\".\"]\nreadonly_externals="+paths+"\n"), 0600))
		w.reject("add", "invalid")
	}
	w.eq(len(w.list("list")), 0)
}

func TestLiveReadonlyExternals(t *testing.T) {
	if _, err := exec.LookPath("fusermount3"); err != nil {
		t.Skip("requires fusermount3")
	}
	f, err := os.OpenFile("/dev/fuse", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("requires accessible /dev/fuse: %v", err)
	}
	f.Close()
	w := newWorkflow(t)
	repo := filepath.Join(w.root, "external-repo")
	upstream := filepath.Join(w.root, "planning")
	w.run(w.root, "svnadmin", "create", repo)
	url := "file://" + repo
	w.run(w.root, "svn", "checkout", url, upstream)
	w.write(upstream, "changed.csv", "old\n")
	w.write(upstream, "gone.csv", "old\n")
	w.run(upstream, "svn", "add", "changed.csv", "gone.csv")
	w.run(upstream, "svn", "commit", "-m", "initial configs")
	w.mkdir(w.wc, "server")
	w.svn("add", "server")
	w.svn("propset", "svn:externals", url+" csv\n"+url+" 'aux data'\n"+url+" other\n", "server")
	w.svn("commit", "-m", "declare externals")
	w.svn("up")
	const csv = "server/csv"
	const aux = "server/aux data"
	old := w.add("old")
	w.must(os.WriteFile(w.config, []byte("include=[\".\"]\nshared=[]\nreadonly_externals=[\"server/csv\",\"server/aux data\"]\n"), 0600))
	home := filepath.Dir(w.config)
	// Always detach mounts before testing.T removes the parent temp directory.
	t.Cleanup(func() {
		for _, task := range []string{"A", "B", "C"} {
			for _, n := range []string{csv, aux} {
				exec.Command("fusermount3", "-u", "--", filepath.Join(home, "worktrees", task, n)).Run()
			}
		}
	})
	a, b := w.add("A"), w.add("B")
	w.eq(w.run(old, "git", "rev-parse", "--is-bare-repository"), "false\n")
	w.exists(old, csv, false)
	type status struct {
		Views []struct {
			Path, Source, Revision, Error string
			Ready                         bool
			ReadOnly                      bool `json:"read_only"`
		} `json:"readonly_externals"`
		Ready          bool `json:"externals_ready"`
		Uncheckpointed []string
	}
	state := func(task string, rc int) status { var v status; w.call(w.wc, rc, &v, "status", task); return v }
	for _, dir := range []string{a, b} {
		w.eq(w.read(dir, csv+"/changed.csv"), "old\n")
		w.exists(dir, csv+"/gone.csv", true)
		w.exists(dir, csv+"/new.csv", false)
		w.exists(dir, "server/other", false)
		w.exists(dir, csv+"/.svn", false)
		w.eq(w.read(dir, aux+"/changed.csv"), "old\n")
		base := filepath.Join(dir, csv)
		for _, err := range []error{
			os.WriteFile(filepath.Join(base, "changed.csv"), []byte("bad"), 0644),
			os.WriteFile(filepath.Join(base, "new.csv"), nil, 0644),
			os.Remove(filepath.Join(base, "gone.csv")),
			os.Chmod(filepath.Join(base, "changed.csv"), 0777),
			os.Rename(filepath.Join(base, "gone.csv"), filepath.Join(base, "moved.csv")),
		} {
			if !errors.Is(err, syscall.EROFS) && !errors.Is(err, syscall.EACCES) {
				t.Fatalf("expected read-only error, got %v", err)
			}
		}
		w.eq(w.run(dir, "git", "status", "--porcelain"), "")
	}
	for _, task := range []string{"A", "B"} {
		v := state(task, 0)
		w.eq(v.Ready, true)
		w.eq(len(v.Views), 2)
		w.eq(v.Views[0].Revision, "1")
	}
	w.eq(w.read(w.wc, csv+"/changed.csv"), "old\n")
	// Neither a source symlink nor version-control metadata is an escape
	// hatch from the mounted view back into the writable working copy.
	w.must(os.Symlink(filepath.Join(w.wc, "plain"), filepath.Join(w.wc, csv, "outside")))
	w.exists(a, csv+"/outside", false)
	_, linkErr := os.ReadFile(filepath.Join(b, csv, "outside"))
	if linkErr == nil {
		t.Fatal("followed a source symlink")
	}
	w.remove(w.wc, csv+"/outside")
	w.write(upstream, "changed.csv", "new\n")
	w.write(upstream, "new.csv", "added\n")
	w.run(upstream, "svn", "add", "new.csv")
	w.run(upstream, "svn", "delete", "gone.csv")
	w.run(upstream, "svn", "commit", "-m", "designer updates three files")
	w.svn("up") // The only update after the designer's commit.
	for task, dir := range map[string]string{"A": a, "B": b} {
		// Read before polling status: no CLI, copying or watcher drives visibility.
		w.eq(w.read(dir, csv+"/changed.csv"), "new\n")
		w.eq(w.read(dir, csv+"/new.csv"), "added\n")
		w.exists(dir, csv+"/gone.csv", false)
		v := state(task, 0)
		w.eq(v.Ready, true)
		w.eq(v.Uncheckpointed, []string{})
		for _, view := range v.Views {
			w.eq(view.ReadOnly, true)
			w.eq(view.Revision, "2")
			w.eq(view.Source, filepath.Join(w.wc, view.Path))
		}
		w.run(dir, "git", "add", "-A")
		w.eq(w.run(dir, "git", "diff", "--cached", "--name-only"), "")
		w.checkpoint(task)
		w.eq(w.cli("merge", task, "--dry-run").Paths, []string{})
		w.eq(w.run(dir, "git", "ls-tree", "-r", "HEAD", "--", csv, aux), "")
	}
	w.reject("propset", "A", csv+"/new.csv", "key", "value")
	w.run(a, "git", "add", "-f", csv+"/new.csv")
	w.reject("checkpoint", "A", "-m", "forced staging")
	w.run(a, "git", "reset", "-q", "--", csv+"/new.csv")
	w.write(a, "plain", "intended change")
	w.checkpoint("A")
	w.eq(w.cli("check", "A").Paths, []string{"plain"})
	id := w.merge("A")
	w.cli("rollback", id)
	w.eq(w.read(w.wc, "plain"), "original\n")
	w.eq(w.read(b, csv+"/new.csv"), "added\n")
	w.run(w.root, "fusermount3", "-u", "--", filepath.Join(a, csv))
	v := state("A", 1)
	w.eq(v.Ready, false)
	w.eq(v.Views[0].Ready, false)
	w.eq(state("B", 0).Ready, true)
	w.reject("doctor")
	w.cli("resume", "A")
	w.eq(state("A", 0).Ready, true)
	// Refuse to mount over unrelated local content and preserve it on retry.
	w.run(w.root, "fusermount3", "-u", "--", filepath.Join(a, csv))
	w.must(os.Chmod(filepath.Join(a, csv), 0755))
	w.write(a, csv+"/mine", "keep")
	w.reject("recover")
	w.eq(w.read(a, csv+"/mine"), "keep")
	w.remove(a, csv+"/mine")
	w.cli("recover")
	w.eq(state("A", 0).Ready, true)
	// A moved mount must not be traversed or ingested as an ordinary tree.
	func() {
		w.must(os.Rename(filepath.Join(a, "server"), filepath.Join(a, "moved-server")))
		defer func() { w.must(os.Rename(filepath.Join(a, "moved-server"), filepath.Join(a, "server"))) }()
		moved := state("A", 1)
		for _, n := range moved.Uncheckpointed {
			if strings.HasSuffix(n, ".csv") {
				t.Fatalf("imported moved external %q", n)
			}
		}
		w.reject("resume", "A")
	}()
	w.eq(state("A", 0).Ready, true)
	c := w.add("C")
	w.write(c, "plain", "intended change")
	point := w.cli("checkpoint", "C", "-m", "handed over").Checkpoint
	merge := w.merge("A")
	retire := []string{"retire", "C", "--by", "A", "--checkpoint", point, "--merge-id", merge}
	plan := w.retirement(0, retire, "--dry-run").Retirement
	w.eq(len(plan.NeedsReview), 0)
	w.eq(state("C", 0).Ready, true)
	w.run(w.root, "fusermount3", "-u", "--", filepath.Join(c, csv))
	w.must(os.Chmod(filepath.Join(c, csv), 0755))
	w.write(c, csv+"/mine", "keep local")
	w.eq(w.retirement(1, retire, "--preview", plan.PreviewID).Paths, []string{filepath.Join(c, csv)})
	w.eq(w.read(c, csv+"/mine"), "keep local")
	w.eq(w.read(c, aux+"/new.csv"), "added\n")
	w.remove(c, csv+"/mine")
	w.retirement(0, retire, "--preview", plan.PreviewID)
	w.exists(c, ".", false)
	w.eq(state("B", 0).Ready, true)
	w.cli("archive", "A")
	w.cli("remove", "A")
	w.exists(a, ".", false)
	w.eq(w.read(b, csv+"/new.csv"), "added\n")
	w.eq(w.read(w.wc, csv+"/new.csv"), "added\n")
	w.eq(strings.TrimSpace(w.run(upstream, "svnlook", "youngest", repo)), "2")
	w.merge("B")
	w.cli("archive", "B")
	w.cli("remove", "B")
}
