package tests

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDiscardPreviewAndGuards(t *testing.T) {
	w := newWorkflow(t)
	a := w.add("A")
	plan := func(name string) string {
		var r struct {
			ID string `json:"preview_id"`
		}
		w.call(w.wc, 0, &r, "discard", name, "--dry-run")
		if r.ID == "" {
			t.Fatal("empty discard preview")
		}
		return r.ID
	}
	id := plan("A")
	w.reject("discard", "A")
	w.cli("discard", "A", "--preview", id)
	w.exists(a, ".", false)
	b := w.add("B")
	old := plan("B")
	w.write(b, "plain", "checkpoint content")
	w.reject("discard", "B", "--preview", old)
	w.checkpoint("B")
	w.reject("discard", "B", "--preview", old)
	id = plan("B")
	w.write(b, "plain", "staged")
	w.run(b, "git", "add", "plain")
	w.write(b, "plain", "checkpoint content")
	w.reject("discard", "B", "--preview", id)
	w.run(b, "git", "reset", "-q", "--", "plain")
	for _, n := range []string{"untracked", "ignored.tmp"} {
		if n == "ignored.tmp" {
			w.run(b, "git", "config", "--local", "core.excludesFile", filepath.Join(w.root, "excludes"))
			w.write(w.root, "excludes", "*.tmp\n")
		}
		w.write(b, n, "keep")
		w.eq(w.reject("discard", "B", "--preview", id).Paths, []string{n})
		w.eq(w.read(b, n), "keep")
		w.remove(b, n)
	}
	held, err := os.OpenFile(filepath.Join(b, "plain"), os.O_WRONLY, 0)
	w.must(err)
	w.reject("discard", "B", "--preview", id)
	w.must(held.Close())
	w.eq(w.reject("doctor").Healthy, false)
	w.cli("recover")
	w.eq(w.cli("status", "B").State, "removed")
	w.eq(w.read(w.wc, "plain"), "original\n")
	c := w.add("C")
	w.write(c, "plain", "merged")
	w.checkpoint("C")
	w.merge("C")
	w.reject("discard", "C", "--dry-run")
	w.eq(w.read(w.wc, "plain"), "merged")
}
