package tests

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestSharedWatchDuringEditorSaves(t *testing.T) {
	w := newWorkflow(t)
	a, b, c := w.add("A"), w.add("B"), w.add("C")
	name := "AGENTS.md"
	ap, bp := filepath.Join(a, name), filepath.Join(b, name)
	fd, err := os.OpenFile(ap, os.O_WRONLY, 0)
	w.must(err)
	defer fd.Close()
	w.write(w.wc, name, "from main")
	// Keep A's original inode open and save B by rename while the real
	// daemon processes all three tasks. C acknowledges that it ran.
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, err = fd.WriteAt([]byte("local A!\n"), 0)
		w.must(err)
		w.write(b, "editor.tmp", "local B")
		w.must(os.Rename(filepath.Join(b, "editor.tmp"), bp))
		if len(w.cli("status", "C").SharedPending) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("watcher did not report the change")
		}
		time.Sleep(20 * time.Millisecond)
	}
	w.must(fd.Sync())
	w.eq(w.read(a, name), "local A!\n")
	w.eq(w.read(b, name), "local B")
	w.eq(w.read(c, name), "rules v1\n")
	w.eq(w.cli("status", "A").SharedPending, []string{name})
	w.eq(w.cli("status", "B").SharedPending, []string{name})
	for _, task := range []string{"A", "B"} {
		w.eq(w.list("shared", "sync", task)[0].LocalEdits, []string{name})
	}
	w.write(c, name, "staged C")
	w.run(c, "git", "add", name)
	w.write(c, name, "rules v1\n")
	w.eq(w.list("shared", "sync", "C")[0].LocalEdits, []string{name})
	w.eq(w.run(c, "git", "show", ":"+name), "staged C")
	w.run(c, "git", "reset", "-q", "--", name)
	w.list("shared", "sync", "C")
	w.eq(w.read(c, name), "from main")
	w.checkpoint("C")
	w.eq(w.cli("check", "C").Paths, []string{})
}

func TestRecoverPartialSharedSyncWithoutWriting(t *testing.T) {
	w := newWorkflow(t)
	w.write(w.wc, "CLAUDE.md", "before")
	a := w.add("A")
	w.write(w.wc, "AGENTS.md", "after")
	w.write(w.wc, "CLAUDE.md", "after")
	pair := map[string][2][2]string{}
	for _, n := range []string{"AGENTS.md", "CLAUDE.md"} {
		old := strings.TrimSpace(w.run(a, "git", "rev-parse", "HEAD:"+n))
		newID := strings.TrimSpace(w.run(a, "git", "hash-object", "-w", "--", filepath.Join(w.wc, n)))
		pair[n] = [2][2]string{{"100644", old}, {"100644", newID}}
	}
	// Previous releases checkpointed both planned writes before installing
	// the files. Simulate interruption after the first rename.
	w.write(a, "AGENTS.md", "after")
	raw, err := json.Marshal(pair)
	w.must(err)
	lock, err := os.Open(filepath.Join(filepath.Dir(w.config), "lock"))
	w.must(err)
	defer lock.Close()
	w.must(syscall.Flock(int(lock.Fd()), syscall.LOCK_EX))
	_, err = retireDB(w).Exec("UPDATE tasks SET data=json_set(data,'$.syncing',json(?)) WHERE name='A'", string(raw))
	w.must(err)
	w.must(syscall.Flock(int(lock.Fd()), syscall.LOCK_UN))
	var recovered struct{ Recovered []string }
	w.call(w.wc, 0, &recovered, "recover")
	w.eq(recovered.Recovered, []string{"A"})
	w.eq(w.read(a, "CLAUDE.md"), "before")
	state := w.cli("status", "A")
	w.eq(state.SharedPending, []string{"CLAUDE.md"})
	w.eq(state.Uncheckpointed, []string{})
	w.list("shared", "sync", "A")
	w.eq(w.read(a, "CLAUDE.md"), "after")
	w.eq(w.cli("status", "A").SharedPending, []string{})
}
