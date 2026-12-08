package tests

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestForegroundWatchOwnsProjectWatcher(t *testing.T) {
	w := newWorkflow(t)
	a := w.add("A")

	w.write(w.wc, "AGENTS.md", "upstream")
	cmd := exec.Command(w.binary, "--project", w.wc, "--json", "shared", "watch", "A")
	stdout, err := cmd.StdoutPipe()
	w.must(err)
	w.must(cmd.Start())
	defer func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	}()
	ready := make(chan bool, 1)
	go func() { ready <- bufio.NewScanner(stdout).Scan() }()
	select {
	case ok := <-ready:
		w.eq(ok, true)
	case <-time.After(10 * time.Second):
		t.Fatal("foreground watch timed out")
	}
	w.eq(w.read(a, "AGENTS.md"), "rules v1\n")
	w.cli("init")
	w.must(cmd.Process.Signal(syscall.SIGTERM))
	_ = cmd.Wait()
	f, err := os.Open(filepath.Join(filepath.Dir(w.config), "watch.lock"))
	w.must(err)
	defer f.Close()
	w.must(syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB))
	w.must(syscall.Flock(int(f.Fd()), syscall.LOCK_UN))
	w.cli("init")
	w.eq(syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB), syscall.EWOULDBLOCK)
}
