package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"svn-worktree/internal/externalview"
	"syscall"
	"time"
)

func pointRef(t *Task) string {
	return fmt.Sprintf("refs/svn-wt/checkpoints/%s/%d", t.Name, len(t.Checkpoints))
}

type options struct {
	project, cmd, msg, against       string
	by, checkpoint, mergeID, preview string
	acceptReview                     bool
	names                            []string
	json, dry, help                  bool
}

var params = map[string]int{"init": 0, "config": 0, "list": 0, "doctor": 0, "recover": 0, "history": 0, "add": 1, "path": 1, "status": 1, "diff": 1, "resume": 1, "discard": 1, "archive": 1, "remove": 1, "retire": 1, "checkpoint": 1, "check": 1, "merge": 1, "rollback": 1, "resolve": 2, "propset": 4, "propdel": 3}

const usage = `svn-wt [--project PATH] [--json] COMMAND

  init | config | list | history | doctor | recover
  add TASK [--dry-run] | path TASK | status TASK | diff TASK | resume TASK
  checkpoint TASK -m MESSAGE
  check TASK | merge TASK [--dry-run] | rollback ID [--dry-run]
  resolve TASK PATH --against OID
  shared watch [TASK]       检测并报告待更新路径
  shared sync [TASK]        暂停目标任务写入后应用更新
  propset TASK PATH KEY VALUE | propdel TASK PATH KEY
  discard TASK (--dry-run | --preview PREVIEW_ID)
  archive TASK | remove TASK
  retire TASK --by SUCCESSOR --checkpoint OID --merge-id ID
         (--dry-run | --preview PREVIEW_ID [--accept-review])
`

func parse(argv []string) options {
	o := options{project: "."}
	values := map[string]*string{"--project": &o.project, "--against": &o.against, "-m": &o.msg, "--message": &o.msg,
		"--by": &o.by, "--checkpoint": &o.checkpoint, "--merge-id": &o.mergeID, "--preview": &o.preview}
	literal := false
	for i := 0; i < len(argv); i++ {
		s := argv[i]
		if !literal {
			key, value, inline := strings.Cut(s, "=")
			if strings.HasPrefix(s, "-m") && len(s) > 2 && !strings.HasPrefix(s, "--") {
				key, value, inline = "-m", s[2:], true
			}
			if dst := values[key]; dst != nil {
				if !inline {
					i++
					if i == len(argv) {
						fail("选项缺少参数 " + key)
					}
					value = argv[i]
				}
				*dst = value
				continue
			}
			switch s {
			case "--":
				literal = true
				continue
			case "-h", "--help":
				o.help = true
				continue
			case "--json":
				o.json = true
				continue
			case "--dry-run":
				o.dry = true
				continue
			case "--accept-review":
				o.acceptReview = true
				continue
			}
			if strings.HasPrefix(s, "-") {
				fail("未知选项 " + s)
			}
		}
		if o.cmd == "" {
			o.cmd = s
		} else {
			o.names = append(o.names, s)
		}
	}
	if o.help {
		return o
	}
	if o.cmd == "shared" {
		if len(o.names) < 1 || len(o.names) > 2 || (o.names[0] != "sync" && o.names[0] != "watch") {
			fail("用法: shared sync|watch [TASK]")
		}
	} else if n, ok := params[o.cmd]; !ok || len(o.names) != n {
		fail("无效命令或参数，请查看 svn-wt --help")
	}
	if o.cmd == "retire" {
		if o.by == "" || o.checkpoint == "" || o.mergeID == "" {
			fail("retire 需要 --by、--checkpoint 和 --merge-id")
		}
		if (o.dry && (o.preview != "" || o.acceptReview)) || (!o.dry && o.preview == "") {
			fail("请先用 --dry-run 预览，再用 --preview 执行")
		}
	} else if o.cmd == "discard" {
		if o.dry == (o.preview != "") || o.by != "" || o.checkpoint != "" || o.mergeID != "" || o.acceptReview {
			fail("用法: discard TASK --dry-run 或 discard TASK --preview PREVIEW_ID")
		}
	} else if o.by != "" || o.checkpoint != "" || o.mergeID != "" || o.preview != "" || o.acceptReview {
		fail("接替退役选项仅用于 retire")
	}
	if (o.cmd == "checkpoint" && o.msg == "") || (o.cmd == "resolve" && o.against == "") || (o.dry && o.cmd != "merge" && o.cmd != "rollback" && o.cmd != "retire" && o.cmd != "discard" && o.cmd != "add") {
		fail("请检查命令选项")
	}
	return o
}
func unfinished(t *Task) bool {
	return t.Pending != nil || t.Syncing != nil || t.State == "creating" || t.State == "removing"
}
func (p *Project) incomplete() bool {
	for _, t := range p.tasks() {
		if unfinished(t) {
			return true
		}
	}
	var n int
	check(p.db.QueryRow("SELECT count(*) FROM merges WHERE state='pending'").Scan(&n))
	return n > 0
}
func (p *Project) doctor() M {
	issues := []string{}
	interrupted := []M{}
	for _, t := range p.tasks() {
		if unfinished(t) {
			issues = append(issues, t.Name+" 有未完成的操作")
			if t.DiscardPreview != "" && t.State == "removing" {
				interrupted = append(interrupted, M{"kind": "discard", "task": t.Name, "preview_id": t.DiscardPreview})
			}
			if r := t.Retirement; r != nil && t.State == "removing" {
				interrupted = append(interrupted, M{"kind": "retire", "task": t.Name, "successor": r.Successor, "merge_id": r.MergeID, "preview_id": r.PreviewID})
			}
		} else if t.State != "removed" {
			if e := catch(func() { p.worktree(t) }); e != nil {
				issues = append(issues, e.Message)
			} else if views, ok := p.externalStatus(t); !ok {
				for _, v := range views {
					if !v.Ready {
						issues = append(issues, t.Name+" "+v.Path+" "+v.Error)
					}
				}
			}
		}
	}
	for _, j := range p.batches("pending") {
		b := j.Batch
		var next any = M{"expected_final_state": b.After}
		if b.Cursor < len(b.Steps) {
			next = b.Steps[b.Cursor]
		}
		interrupted = append(interrupted, M{"id": j.ID, "completed_steps": b.Cursor, "total_steps": len(b.Steps), "next": next})
		issues = append(issues, fmt.Sprintf("合并记录 %d 等待恢复", j.ID))
	}
	if f, e := os.ReadFile(filepath.Join(p.home, "watch-error")); e == nil {
		issues = append(issues, string(f))
	}
	return M{"healthy": len(issues) == 0, "issues": issues, "interrupted": interrupted}
}
func (p *Project) recover() M {
	done := []any{}
	for _, t := range p.tasks() {
		switch {
		case t.State == "creating":
			p.finishCreate(t)
		case t.State == "removing":
			if t.Retirement != nil {
				p.recoverRetire(t)
			} else if t.DiscardPreview != "" && t.RetireCleanup != nil {
				p.finishRetire(t, false)
			} else {
				p.finishRemove(t)
			}
		case t.Pending != nil:
			p.finishCheckpoint(t)
		case t.Syncing != nil:
			p.finishSync(t, false)
		default:
			continue
		}
		done = append(done, t.Name)
	}
	for _, j := range p.batches("pending") {
		svn(p.root, "cleanup", "--", ".")
		p.replay(j.ID, j.Batch)
		done = append(done, j.ID)
	}
	// Recover durable writes before repairing disposable filesystem views.
	// A missing source on one task must not hold up unrelated tasks.
	var problems []string
	for _, t := range p.tasks() {
		if t.State == "removed" || len(t.Config.ReadonlyExternals) == 0 {
			continue
		}
		if e := catch(func() {
			if p.ensureViews(t) {
				done = append(done, t.Name)
			}
		}); e != nil {
			problems = append(problems, t.Name+" "+e.Message+" "+strings.Join(e.Paths, ", "))
		}
	}
	if len(problems) > 0 {
		return M{"recovered": done, "error": strings.Join(problems, "\n")}
	}
	return M{"recovered": done}
}
func (p *Project) dispatch(o options) any {
	a := o.names
	switch o.cmd {
	case "init", "config":
		return M{"project": p.root, "config_file": filepath.Join(p.home, "config.toml"), "config": p.config()}
	case "doctor":
		return p.doctor()
	case "recover":
		return p.recover()
	case "history":
		return p.history()
	case "list":
		r := []M{}
		for _, t := range p.tasks() {
			r = append(r, M{"name": t.Name, "path": p.taskdir(t.Name), "state": t.State, "checkpoints": len(t.Checkpoints), "last_merge": t.LastMerge})
		}
		return r
	}
	if p.incomplete() {
		if o.cmd == "retire" {
			t := p.task(a[0])
			if t.State == "removing" && t.Retirement != nil && t.RetireCleanup == nil {
				return p.retire(t, o)
			}
		}
		fail("有中断的操作，请执行 doctor 和 recover")
	}
	switch o.cmd {
	case "add":
		return p.add(a[0], o.dry)
	case "rollback":
		return p.rollback(must(strconv.ParseInt(a[0], 10, 64)), o.dry)
	case "shared":
		ts := p.tasks()
		if len(a) == 2 {
			ts = []*Task{p.task(a[1])}
		}
		r := []M{}
		for _, t := range ts {
			if len(a) == 2 || (t.State != "removed" && t.State != "archived") {
				if a[0] == "watch" {
					r = append(r, p.detectShared(t))
				} else {
					r = append(r, p.syncShared(t))
				}
			}
		}
		return r
	}
	t := p.task(a[0])
	switch o.cmd {
	case "path":
		return M{"path": p.worktree(t)}
	case "status":
		return p.statusWithViews(t)
	case "diff":
		s := p.live(t, true)
		return M{"diff": p.diff(overlay(p.tree(t.Anchor), t.BaseOverlay), s.Files), "directories": changed(set(s.Dirs), set(t.BaseDirs)), "property_paths": changed(t.WorkProps, t.BaseProps)}
	case "checkpoint":
		return p.checkpoint(t, o.msg)
	case "resolve":
		return p.resolve(t, rel(a[1], false), o.against)
	case "merge", "check":
		return p.merge(t, o.dry || o.cmd == "check")
	case "resume":
		active(t)
		p.ensureViews(t)
		sync := p.detectShared(t)
		t.State = "active"
		p.save(t)
		return M{"name": t.Name, "path": p.taskdir(t.Name), "shared": sync}
	case "archive":
		p.requirePoint(t)
		if t.LastMerge == nil || len(p.status(t)["pending"].([]string)) > 0 {
			fail("任务还有未合入的修改或从未合入")
		}
		t.State = "archived"
		p.save(t)
		return M{"name": t.Name, "state": t.State}
	case "discard":
		return p.discard(t, o)
	case "remove":
		return p.remove(t)
	case "retire":
		return p.retire(t, o)
	case "propset":
		return p.prop(t, rel(a[1], false), a[2], &a[3])
	case "propdel":
		return p.prop(t, rel(a[1], false), a[2], nil)
	}
	fail("未知命令")
	return nil
}
func (p *Project) watchTasks() []*Task {
	var ts []*Task
	for _, t := range p.tasks() {
		if (t.State == "active" || t.State == "ready" || t.State == "merged") && len(t.Config.Shared) > 0 {
			ts = append(ts, t)
		}
	}
	return ts
}

// The foreground reservation asks an existing daemon to yield at its next
// tick and prevents management commands from starting a replacement.
func (p *Project) tryWatchLock(name string) *os.File {
	f := must(os.OpenFile(filepath.Join(p.home, name), os.O_CREATE|os.O_RDWR, 0600))
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		f.Close()
		if err == syscall.EWOULDBLOCK {
			return nil
		}
		check(err)
	}
	return f
}
func (p *Project) foregroundWatcher() func() {
	closeProject := p.open(false)
	reservation := p.tryWatchLock("watch-foreground.lock")
	closeProject()
	if reservation == nil {
		fail("已有前台 shared watch 正在运行")
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if owner := p.tryWatchLock("watch.lock"); owner != nil {
			return func() { owner.Close(); reservation.Close() }
		}
		if time.Now().After(deadline) {
			reservation.Close()
			fail("等待后台 Watcher 交接超时，请检查现有 Watcher 版本后重试")
		}
		time.Sleep(100 * time.Millisecond)
	}
}
func (p *Project) ensureWatcher() {
	if len(p.watchTasks()) == 0 {
		return
	}
	reservation := p.tryWatchLock("watch-foreground.lock")
	if reservation == nil {
		return
	}
	defer reservation.Close()
	f := p.tryWatchLock("watch.lock")
	if f == nil {
		return
	}
	defer f.Close()
	cmd := exec.Command(must(os.Executable()), "--internal-watch", p.root)
	cmd.ExtraFiles = []*os.File{f}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	check(cmd.Start())
	check(cmd.Process.Release())
}
func (p *Project) watch() {
	var prev map[string]signature
	owner := os.NewFile(3, "watch.lock")
	if owner == nil {
		return
	}
	defer owner.Close()
	for exists(p.root) && exists(p.home) {
		done := false
		f := catch(func() {
			close := p.open(false)
			defer close()
			reservation := p.tryWatchLock("watch-foreground.lock")
			if reservation == nil {
				done = true
				return
			}
			reservation.Close()
			ts := p.watchTasks()
			if len(ts) == 0 {
				done = true
				return
			}
			if p.incomplete() {
				return
			}
			now := map[string]signature{}
			for _, t := range ts {
				now["task:"+t.Name+":"+t.Anchor] = signature{}
				for _, d := range t.Config.Shared {
					path := p.root
					if d != "." {
						path = pathAt(p.root, d)
					}
					if !exists(path) {
						continue
					}
					check(filepath.WalkDir(path, func(f string, entry os.DirEntry, e error) error {
						if e != nil {
							return e
						}
						n := must(filepath.Rel(p.root, f))
						if entry.Name() == ".git" || entry.Name() == ".svn" || t.Config.excluded(n) || (entry.IsDir() && f != p.root && (exists(filepath.Join(f, ".svn")) || exists(filepath.Join(f, ".git")))) {
							if entry.IsDir() {
								return filepath.SkipDir
							}
							return nil
						}
						if !entry.IsDir() {
							now["file:"+n] = signatureOf(must(entry.Info()))
						}
						return nil
					}))
				}
			}
			if !reflect.DeepEqual(prev, now) {
				for _, t := range ts {
					p.detectShared(t)
				}
				prev = now
				os.Remove(filepath.Join(p.home, "watch-error"))
			}
		})
		if done {
			return
		}
		if f != nil && exists(p.home) {
			os.WriteFile(filepath.Join(p.home, "watch-error"), []byte(f.Message), 0600)
		}
		time.Sleep(2 * time.Second)
	}
}
func printResult(o options, r any) {
	if !o.json {
		if m, ok := r.(M); ok {
			if o.cmd == "path" {
				fmt.Println(m["path"])
				return
			}
			if o.cmd == "diff" {
				fmt.Print(m["diff"])
				for _, n := range m["directories"].([]string) {
					fmt.Println("目录变更 ", n)
				}
				for _, n := range m["property_paths"].([]string) {
					fmt.Println("SVN 属性变更 ", n)
				}
				return
			}
			if m["dry_run"] == true && (o.cmd == "merge" || o.cmd == "rollback") {
				for _, op := range m["operations"].([]M) {
					fmt.Println(op["operation"], strings.Join(op["paths"].([]string), "  "))
				}
				fmt.Print(m["diff"])
				if len(m["property_changes"].(map[string]M)) > 0 {
					fmt.Println(string(jsonData(m["property_changes"])))
				}
				if len(m["paths"].([]string)) == 0 {
					fmt.Println("没有待写入主工程的改动")
				}
				return
			}
		}
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	if !o.json {
		enc.SetIndent("", "  ")
	}
	check(enc.Encode(r))
}
func runCLI() int {
	if len(os.Args) == 4 && os.Args[1] == "--internal-external" {
		ready := os.NewFile(3, "mount-ready")
		defer ready.Close()
		src, dst := os.Args[2], os.Args[3]
		if err := externalview.Serve(src, dst, mountPrefix(src, dst), ready); err != nil {
			fmt.Fprintln(ready, err)
			return 1
		}
		return 0
	}
	if len(os.Args) == 3 && os.Args[1] == "--internal-watch" {
		project(os.Args[2]).watch()
		return 0
	}
	o := parse(os.Args[1:])
	if o.help {
		fmt.Print(usage)
		return 0
	}
	p := project(discover(o.project))
	watch := o.cmd == "shared" && o.names[0] == "watch"
	if watch {
		release := p.foregroundWatcher()
		defer release()
	}
	for {
		var result any
		func() {
			close := p.open(o.cmd == "init")
			defer close()
			p.identity(o.cmd == "init")
			result = p.dispatch(o)
			switch o.cmd {
			case "init", "add", "resume", "merge", "rollback", "recover", "shared":
				if !watch && !(o.cmd == "add" && o.dry) && !p.incomplete() {
					p.ensureWatcher()
				}
			}
		}()
		if !watch {
			printResult(o, result)
			if (o.cmd == "recover" || o.cmd == "retire") && result.(M)["error"] != nil {
				return 1
			}
			if (o.cmd == "status" || o.cmd == "add") && result.(M)["externals_ready"] == false {
				return 1
			}
			if o.cmd == "doctor" && result.(M)["healthy"] == false {
				return 1
			}
			return 0
		}
		for _, v := range result.([]M) {
			if len(v["shared_pending"].([]string)) > 0 {
				printResult(o, result)
				break
			}
		}
		time.Sleep(2 * time.Second)
	}
}
func main() {
	code := 0
	if e := catch(func() { code = runCLI() }); e != nil {
		if slices.Contains(os.Args[1:], "--json") {
			fmt.Println(string(jsonData(e)))
		} else {
			fmt.Fprintln(os.Stderr, "svn-wt:", e.Message, strings.Join(e.Paths, " "))
			for _, n := range keys(e.Against) {
				fmt.Fprintln(os.Stderr, n, " --against", e.Against[n])
			}
		}
		code = 1
	}
	os.Exit(code)
}
