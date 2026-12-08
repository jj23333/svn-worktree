// Command benchmarks exercises the release binary against temporary SVN repositories.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"svn-worktree/internal/testutil"
)

func check(err error) {
	if err != nil {
		panic(err)
	}
}
func must[T any](v T, err error) T { check(err); return v }
func require(ok bool, message string) {
	if !ok {
		panic(message)
	}
}
func contents(path string) string { return string(must(os.ReadFile(path))) }
func write(path, data string)     { check(os.WriteFile(path, []byte(data), 0644)) }
func command(dir string, env []string, want int, name string, args ...string) ([]byte, *os.ProcessState) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var errout bytes.Buffer
	cmd.Stderr = &errout
	out, err := cmd.Output()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		panic(err)
	}
	status := cmd.ProcessState.Sys().(syscall.WaitStatus)
	code := status.ExitStatus()
	if status.Signaled() {
		code = -int(status.Signal())
	}
	if code != want {
		panic(fmt.Errorf("%s %v exited %d, expected %d: %s %s", name, args, code, want, out, errout.Bytes()))
	}
	return out, cmd.ProcessState
}
func run(dir, name string, args ...string) string {
	b, _ := command(dir, nil, 0, name, args...)
	return strings.TrimSpace(string(b))
}

func limits() string {
	var cg string
	for _, line := range strings.Split(contents("/proc/self/cgroup"), "\n") {
		if name, ok := strings.CutPrefix(line, "0::"); ok {
			cg = filepath.Join("/sys/fs/cgroup", name)
			break
		}
	}
	require(cg != "", "benchmark requires cgroup v2")
	cpu := strings.Fields(contents(filepath.Join(cg, "cpu.max")))
	require(len(cpu) == 2 && cpu[0] != "max", "benchmark requires a CPU quota")
	quota := must(strconv.ParseInt(cpu[0], 10, 64))
	period := must(strconv.ParseInt(cpu[1], 10, 64))
	mem := must(strconv.ParseInt(strings.TrimSpace(contents(filepath.Join(cg, "memory.max"))), 10, 64))
	require(quota > 0 && period > 0 && float64(quota)/float64(period) <= 0.6 && mem > 0 && mem <= 768<<20 &&
		strings.TrimSpace(contents(filepath.Join(cg, "memory.swap.max"))) == "0", "use make bench to set CPU, memory and swap limits")
	require(run("", "stat", "-f", "-c", "%T", os.TempDir()) == "tmpfs", "benchmark needs a tmpfs temporary directory")
	return cg
}

type suite struct {
	bin string
	csv *csv.Writer
}
type sample struct {
	*suite
	name, root, wc, repo string
}
type response struct {
	Path           string
	MergeID        int `json:"merge_id"`
	Against        map[string]string
	SharedPending  []string `json:"shared_pending"`
	Uncheckpointed []string
	Recovered      []json.RawMessage
}

func object(raw []byte) response {
	var r response
	check(json.Unmarshal(raw, &r))
	return r
}
func (s sample) record(label string, index int, elapsed time.Duration, rss, user, system string) {
	check(s.csv.Write([]string{"go", s.name, label, strconv.Itoa(index), fmt.Sprintf("%.6f", elapsed.Seconds()), rss, user, system}))
	s.csv.Flush()
	check(s.csv.Error())
}
func (s sample) measure(label string, count, code int, args ...string) []byte {
	var out []byte
	for i := 1; i <= count; i++ {
		start := time.Now()
		raw, state := command(s.wc, nil, code, s.bin, append([]string{"--json"}, args...)...)
		elapsed := time.Since(start)
		require(json.Valid(raw), "invalid CLI JSON in "+label)
		usage := state.SysUsage().(*syscall.Rusage)
		s.record(label, i, elapsed, strconv.FormatInt(usage.Maxrss, 10), fmt.Sprintf("%.2f", state.UserTime().Seconds()), fmt.Sprintf("%.2f", state.SystemTime().Seconds()))
		out = raw
	}
	return out
}
func (s sample) bench(label string, args ...string) []byte { return s.measure(label, 1, 0, args...) }
func (s sample) query(label string, args ...string) []byte { return s.measure(label, 3, 0, args...) }
func (s sample) add(label, task string) string             { return object(s.bench(label, "add", task)).Path }
func (s suite) withFixture(name, dir string, files, mib int, fn func(sample)) {
	fmt.Println(name)
	root := must(os.MkdirTemp(dir, "svn-wt-bench-"))
	defer os.RemoveAll(root)
	b := sample{&s, name, root, filepath.Join(root, "main"), filepath.Join(root, "repo")}
	run(root, "svnadmin", "create", b.repo)
	u := url.URL{Scheme: "file", Path: b.repo}
	run(root, "svn", "checkout", "-q", u.String(), b.wc)
	write(filepath.Join(b.wc, "AGENTS.md"), "rules\n")
	write(filepath.Join(b.wc, "edit.txt"), "before\n")
	for i := 0; i < files; i++ {
		d := filepath.Join(b.wc, "src", fmt.Sprintf("d%03d", i/100))
		if i%100 == 0 {
			check(os.MkdirAll(d, 0755))
		}
		line := fmt.Sprintf("value_%05d = %d\n", i, i)
		write(filepath.Join(d, fmt.Sprintf("f%05d.txt", i)), strings.Repeat(line, 100)[:1023]+"\n")
	}
	if mib > 0 {
		f := must(os.Create(filepath.Join(b.wc, "data.bin")))
		random := rand.New(rand.NewSource(4191))
		_, err := io.CopyN(f, random, int64(mib)<<20)
		closeErr := f.Close()
		check(err)
		check(closeErr)
	}
	run(b.wc, "svn", "add", "-q", "--force", ".")
	run(b.wc, "svn", "commit", "-q", "-m", "fixture")
	b.bench("init", "init")
	fn(b)
}

func (s sample) binaryChange(work string) {
	path := filepath.Join(work, "data.bin")
	size := must(os.Stat(path)).Size()
	offset := size / 2
	f := must(os.OpenFile(path, os.O_RDWR, 0))
	var b [1]byte
	must(f.ReadAt(b[:], offset))
	b[0] ^= 255
	must(f.WriteAt(b[:], offset))
	check(f.Close())
	s.bench("checkpoint_binary", "checkpoint", "A", "-m", "binary")
	s.bench("merge_binary", "merge", "A")
	f = must(os.Open(filepath.Join(s.wc, "data.bin")))
	defer f.Close()
	var result [1]byte
	must(f.ReadAt(result[:], offset))
	require(b == result, "binary merge mismatch")
}

func profile(s sample) {
	a, b := s.add("add_first", "A"), s.add("add_second", "B")
	time.Sleep(2500 * time.Millisecond)
	for _, q := range []struct {
		label string
		args  []string
	}{
		{"config", []string{"config"}}, {"list", []string{"list"}}, {"path", []string{"path", "A"}},
		{"status", []string{"status", "A"}}, {"shared_sync", []string{"shared", "sync", "A"}},
		{"doctor", []string{"doctor"}}, {"recover_idle", []string{"recover"}},
	} {
		s.query(q.label, q.args...)
	}
	s.bench("propset", "propset", "A", "edit.txt", "bench:key", "demo")
	s.bench("propdel", "propdel", "A", "edit.txt", "bench:key")
	write(filepath.Join(a, "edit.txt"), "alpha\n")
	s.query("diff", "diff", "A")
	s.bench("checkpoint", "checkpoint", "A", "-m", "text")
	s.query("check", "check", "A")
	s.query("preview", "merge", "A", "--dry-run")
	id := strconv.Itoa(object(s.bench("merge", "merge", "A")).MergeID)
	s.query("history", "history")
	s.bench("rollback_preview", "rollback", id, "--dry-run")
	s.bench("rollback", "rollback", id)
	require(contents(filepath.Join(s.wc, "edit.txt")) == "before\n", "rollback mismatch")
	s.bench("remerge", "merge", "A")
	s.bench("resume", "resume", "A")
	write(filepath.Join(b, "edit.txt"), "alpha plus beta\n")
	s.bench("checkpoint_resolution", "checkpoint", "B", "-m", "combined")
	oid := object(s.measure("conflict", 1, 1, "check", "B")).Against["edit.txt"]
	s.bench("resolve", "resolve", "B", "edit.txt", "--against", oid)
	s.bench("merge_resolved", "merge", "B")
	require(contents(filepath.Join(s.wc, "edit.txt")) == "alpha plus beta\n", "resolved merge mismatch")
	write(filepath.Join(a, "new.txt"), "new\n")
	s.bench("checkpoint_add", "checkpoint", "A", "-m", "add")
	s.bench("preview_add", "merge", "A", "--dry-run")
	s.bench("merge_add", "merge", "A")
	if s.name == "32MiB-asset" {
		s.binaryChange(a)
	} else {
		dir := filepath.Join(a, "src/d000")
		entries := must(os.ReadDir(dir))
		require(len(entries) == 100, "expected 100 modified files")
		for _, e := range entries {
			f := must(os.OpenFile(filepath.Join(dir, e.Name()), os.O_APPEND|os.O_WRONLY, 0))
			must(f.WriteString("batch change\n"))
			check(f.Close())
		}
		s.bench("checkpoint_100", "checkpoint", "A", "-m", "100 files")
		s.bench("merge_100", "merge", "A")
		for _, e := range entries {
			require(strings.HasSuffix(contents(filepath.Join(s.wc, "src/d000", e.Name())), "batch change\n"), "missing merge: "+e.Name())
		}
	}
	require(run("", "svnlook", "youngest", s.repo) == "1", "unexpected SVN revision")
	run(s.wc, "svn", "commit", "-q", "-m", "accepted")
	for _, task := range []string{"A", "B"} {
		s.bench("archive_"+task, "archive", task)
		s.bench("remove_"+task, "remove", task)
	}
	for _, dir := range []string{a, b} {
		_, err := os.Stat(dir)
		require(os.IsNotExist(err), "worktree was not removed")
	}
}

func largeStatus(s sample) {
	a := s.add("add_first", "A")
	f := must(os.Create(filepath.Join(a, "new.bin")))
	check(f.Truncate(256 << 20))
	check(f.Close())
	for _, q := range []struct {
		label string
		n     int
	}{{"first_status", 1}, {"repeat_status", 3}} {
		paths := object(s.measure(q.label, q.n, 0, "status", "A")).Uncheckpointed
		require(len(paths) == 1 && paths[0] == "new.bin", "large status mismatch")
	}
}
func recovery(s sample) {
	a, b := s.add("add_first", "A"), s.add("add_second", "B")
	start := time.Now()
	write(filepath.Join(s.wc, "AGENTS.md"), "changed rules")
	for _, task := range []string{"A", "B"} {
		for len(object([]byte(run(s.wc, s.bin, "--json", "status", task))).SharedPending) == 0 {
			require(time.Since(start) < 30*time.Second, "shared notification timed out")
			time.Sleep(100 * time.Millisecond)
		}
	}
	s.record("watch_notification", 1, time.Since(start), "", "", "")
	for _, wd := range []string{a, b} {
		require(contents(filepath.Join(wd, "AGENTS.md")) == "rules\n", "unexpected background write")
	}
	s.bench("apply_shared_updates", "shared", "sync")
	for _, wd := range []string{a, b} {
		require(contents(filepath.Join(wd, "AGENTS.md")) == "changed rules", "shared sync failed")
	}
	check(os.Rename(filepath.Join(a, "edit.txt"), filepath.Join(a, "moved.txt")))
	s.bench("checkpoint_rename", "checkpoint", "A", "-m", "move")
	env := must(testutil.CrashSVN(s.root, s.wc, "move"))
	command(s.wc, env, -int(syscall.SIGKILL), s.bin, "--json", "merge", "A")
	require(len(object(s.bench("recover_interrupted", "recover")).Recovered) > 0, "expected a recovered operation")
	require(contents(filepath.Join(s.wc, "moved.txt")) == "before\n", "move recovery mismatch")
	require(run("", "svnlook", "youngest", s.repo) == "1", "unexpected SVN revision")
}
func disk(s sample) {
	a := s.add("add_first", "A")
	time.Sleep(2500 * time.Millisecond)
	s.query("status", "status", "A")
	s.binaryChange(a)
	run(s.wc, "svn", "commit", "-q", "-m", "accepted")
	s.bench("archive_A", "archive", "A")
	s.bench("remove_A", "remove", "A")
}

func benchmark(small bool) {
	cg := limits()
	base := must(filepath.Abs("."))
	fs := "tmpfs"
	if small {
		fs = "ext4"
		require(run("", "findmnt", "-T", "/tmp", "-no", "FSTYPE") == fs, "/tmp must be on ext4")
		run("", "ionice", "-c", "3", "-p", strconv.Itoa(os.Getpid()))
	}
	output := filepath.Join(base, "benchmarks", "runs")
	check(os.MkdirAll(output, 0755))
	dir := must(os.MkdirTemp(output, time.Now().UTC().Format("20060102T150405Z")+"-"+fs+"-"))
	ok := false
	defer func() {
		if !ok {
			os.RemoveAll(dir)
		}
	}()
	file := must(os.Create(filepath.Join(dir, "results.csv")))
	defer file.Close()
	s := suite{filepath.Join(base, "svn-wt"), csv.NewWriter(file)}
	check(s.csv.Write([]string{"implementation", "fixture", "operation", "sample", "wall_seconds", "max_rss_kib", "user_cpu_s", "system_cpu_s"}))
	if small {
		s.withFixture("ext4-4MiB", "/tmp", 100, 4, disk)
	} else {
		s.withFixture("10002-files", "", 10000, 0, profile)
		s.withFixture("32MiB-asset", "", 100, 32, profile)
		s.withFixture("256MiB-status", "", 1, 0, largeStatus)
		s.withFixture("recovery-watch", "", 100, 0, recovery)
	}
	s.csv.Flush()
	check(s.csv.Error())
	check(file.Close())
	readLimit := func(name string) string { return strings.TrimSpace(contents(filepath.Join(cg, name))) }
	metadata := map[string]any{"system": run("", "uname", "-srmo"), "git": run("", "git", "--version"), "svn": run("", "svn", "--version", "--quiet"),
		"benchmark_go": runtime.Version(), "go_sha256": fmt.Sprintf("%x", sha256.Sum256(must(os.ReadFile(s.bin)))), "filesystem": fs,
		"cpu_max": readLimit("cpu.max"), "memory_max": readLimit("memory.max"), "swap_max": readLimit("memory.swap.max"),
		"memory_peak_bytes": must(strconv.ParseInt(readLimit("memory.peak"), 10, 64)), "memory_events": strings.Split(readLimit("memory.events"), "\n")}
	check(os.WriteFile(filepath.Join(dir, "environment.json"), append(must(json.MarshalIndent(metadata, "", "  ")), '\n'), 0644))
	ok = true
	fmt.Println(dir)
}
func main() {
	testutil.DispatchSVN()
	small := flag.Bool("small-ext4", false, "run the small ext4 workload")
	flag.Parse()
	defer func() {
		if err := recover(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}()
	benchmark(*small)
}
