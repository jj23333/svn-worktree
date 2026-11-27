package main

import (
	"crypto/sha256"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/moby/sys/mountinfo"

	"svn-worktree/internal/externalview"
)

type externalStatus struct {
	Path     string `json:"path"`
	Source   string `json:"source"`
	Revision string `json:"revision,omitempty"`
	ReadOnly bool   `json:"read_only"`
	Ready    bool   `json:"ready"`
	Error    string `json:"error,omitempty"`
}

// The prefix identifies the owner of this mount even if SVN has replaced
// the source directory. The suffix identifies the actual pinned source inode.
func mountPrefix(src, dst string) string {
	return fmt.Sprintf("svnwt-%x-", sha256.Sum256([]byte(src+"\x00"+dst)))
}
func viewMount(dst string) *mountinfo.Info {
	mounts := must(mountinfo.GetMounts(func(m *mountinfo.Info) (bool, bool) { return m.Mountpoint != dst, false }))
	if len(mounts) > 1 {
		fail("目标有多层挂载，保留现场", dst)
	}
	if len(mounts) == 1 {
		return mounts[0]
	}
	return nil
}
func ownedMount(m *mountinfo.Info, src, dst string) bool {
	return m != nil && m.FSType == "fuse.svnwt" && m.Root == "/" && strings.HasPrefix(m.Source, mountPrefix(src, dst))
}
func healthyMount(m *mountinfo.Info, src, dst string) bool {
	if !ownedMount(m, src, dst) || !slices.Contains(strings.Split(m.Options, ","), "ro") {
		return false
	}
	s, err := os.Lstat(src)
	if err != nil || !s.IsDir() || m.Source != mountPrefix(src, dst)+externalview.Identity(s.Sys().(*syscall.Stat_t)) {
		return false
	}
	d, err := os.Stat(dst)
	return err == nil && d.IsDir()
}
func validateSource(root, n string) {
	src := pathAt(root, n)
	if info := must(os.Lstat(src)); !info.IsDir() {
		fail("只读 external 必须是已检出的独立目录", n)
	}
	var info struct {
		Entry struct {
			Root string `xml:"wc-info>wcroot-abspath"`
		} `xml:"entry"`
	}
	check(xml.Unmarshal(svn(src, "info", "--xml", "--", "."), &info))
	if info.Entry.Root != src {
		fail("路径不是 external 的工作副本根目录", n)
	}
	if entries(root, "--depth", "immediates", "--", target(filepath.Dir(n)))[n].Item != "external" {
		fail("主工程未登记此目录 external", n)
	}
}

func (p *Project) externalStatus(t *Task) ([]externalStatus, bool) {
	results := make([]externalStatus, 0, len(t.Config.ReadonlyExternals))
	ready := true
	for _, n := range t.Config.ReadonlyExternals {
		v := externalStatus{Path: n, Source: filepath.Join(p.root, n)}
		problem := catch(func() {
			src := pathAt(p.root, n)
			dst := pathAt(p.taskdir(t.Name), n)
			v.ReadOnly = healthyMount(viewMount(dst), src, dst)
			validateSource(p.root, n)
			// Inspect local working revisions (including mixed-revision trees)
			// and SVN conflicts without contacting either remote repository.
			var low, high int64
			hasRevision := false
			for path, s := range entries(src, "--", ".") {
				if s.Locked || s.Conflict || s.Props == "conflicted" || slices.Contains([]string{"conflicted", "incomplete", "obstructed", "missing"}, s.Item) {
					fail("external 正在更新或存在未解决的 SVN 状态", filepath.Join(n, path))
				}
				if s.Rev == nil {
					continue
				}
				r, e := strconv.ParseInt(*s.Rev, 10, 64)
				if e != nil || r < 0 {
					continue
				}
				if !hasRevision || r < low {
					low = r
				}
				if !hasRevision || r > high {
					high = r
				}
				hasRevision = true
			}
			if !hasRevision {
				fail("无法读取 external 的本地修订号", n)
			}
			v.Revision = strconv.FormatInt(low, 10)
			if low != high {
				v.Revision += fmt.Sprintf(":%d", high)
			}
			if !v.ReadOnly {
				fail("只读视图未就绪，请执行 resume 或 recover", n)
			}
			v.Ready = true
		})
		if problem != nil {
			v.Error = strings.TrimSpace(problem.Message + " " + strings.Join(problem.Paths, ", "))
			ready = false
		}
		results = append(results, v)
	}
	return results, ready
}

func (p *Project) statusWithViews(t *Task) M {
	out := p.status(t)
	if len(t.Config.ReadonlyExternals) > 0 && t.State != "removed" {
		out["readonly_externals"], out["externals_ready"] = p.externalStatus(t)
	}
	return out
}

func prepareGitExcludes(p *Project, wd string, paths []string) {
	// Git shares info/exclude across linked worktrees. Use the worktree's
	// own configuration and move core.bare to the main (bare) worktree.
	cfg := filepath.Join(p.repo, "config")
	p.g("config", "--file", filepath.Join(p.repo, "config.worktree"), "core.bare", "true")
	if trim(p.g("config", "--file", cfg, "--default", "false", "--get", "core.bare")) == "true" {
		p.g("config", "--file", cfg, "--unset", "core.bare")
	}
	p.g("config", "--file", cfg, "extensions.worktreeConfig", "true")
	admin := trim(git(wd, "rev-parse", "--absolute-git-dir"))
	file := filepath.Join(admin, "svnwt-external-excludes")
	escape := strings.NewReplacer("\\", "\\\\", "[", "\\[", "]", "\\]", "*", "\\*", "?", "\\?", " ", "\\ ")
	var patterns strings.Builder
	for _, n := range paths {
		fmt.Fprintf(&patterns, "/%s/\n", escape.Replace(n))
	}
	atomicFile(file, func(f *os.File) { _, err := f.WriteString(patterns.String()); check(err) })
	git(wd, "config", "--worktree", "core.excludesFile", file)
}

func unmountExternal(dst string) {
	check(command("", nil, nil, io.Discard, "fusermount3", "-u", "--", dst))
}

// Keep the underlying empty directory unwritable after unmount. fusermount
// checks that the user can write to the mountpoint during mount setup.
func mountExternal(src, dst string) {
	check(os.MkdirAll(dst, 0755))
	dir := must(os.OpenFile(dst, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0))
	defer dir.Close()
	names, e := dir.Readdirnames(1)
	if e != nil && !errors.Is(e, io.EOF) {
		check(e)
	}
	if len(names) > 0 {
		fail("挂载位置有本地文件，保留现场", dst)
	}
	check(dir.Chmod(0700))
	defer func() { check(dir.Chmod(0555)) }()
	reader, writer, e := os.Pipe()
	check(e)
	defer reader.Close()
	cmd := exec.Command(must(os.Executable()), "--internal-external", src, dst)
	cmd.ExtraFiles = []*os.File{writer}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	e = cmd.Start()
	writer.Close()
	check(e)
	check(reader.SetReadDeadline(time.Now().Add(15 * time.Second)))
	data, e := io.ReadAll(io.LimitReader(reader, 8192))
	if e != nil || string(data) != "ready\n" {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if e != nil {
			check(fmt.Errorf("读取只读挂载启动结果: %w", e))
		}
		fail("只读挂载失败，请检查 /dev/fuse 和 fusermount3 后执行 resume。"+strings.TrimSpace(string(data)), dst)
	}
	check(cmd.Process.Release())
	if !healthyMount(viewMount(dst), src, dst) {
		fail("创建后的只读挂载验证失败", dst)
	}
}

func (p *Project) ensureViews(t *Task) bool {
	ns := t.Config.ReadonlyExternals
	if len(ns) == 0 {
		return false
	}
	wd := p.worktree(t)
	checkMountLocations(wd, ns, false)
	changed := false
	for _, n := range ns {
		src := pathAt(p.root, n)
		dst := pathAt(wd, n)
		validateSource(p.root, n)
		m := viewMount(dst)
		if healthyMount(m, src, dst) {
			continue
		}
		if m != nil {
			if !ownedMount(m, src, dst) {
				fail("目标已被其他文件系统占用", n)
			}
			unmountExternal(dst)
		}
		if s, e := os.Lstat(dst); e == nil && !s.IsDir() {
			fail("挂载位置已被占用", dst)
		} else if e != nil && !errors.Is(e, os.ErrNotExist) {
			check(e)
		}
		mountExternal(src, dst)
		changed = true
	}
	return changed
}

// A user can rename an ancestor of a mount. Never swallow the mounted
// files into a checkpoint, or let git worktree remove descend into them.
func externalBoundaries(root string) []string {
	var paths []string
	for _, m := range must(mountinfo.GetMounts(mountinfo.PrefixFilter(root))) {
		if m.FSType == "fuse.svnwt" {
			paths = append(paths, must(filepath.Rel(root, m.Mountpoint)))
		}
	}
	return paths
}
func checkMountLocations(wd string, configured []string, removing bool) {
	for _, m := range must(mountinfo.GetMounts(mountinfo.PrefixFilter(wd))) {
		n := must(filepath.Rel(wd, m.Mountpoint))
		if slices.Contains(configured, n) {
			continue
		}
		if removing || m.FSType == "fuse.svnwt" || slices.ContainsFunc(configured, func(dst string) bool { return under(dst, n) }) {
			fail("工作区内有其他挂载或挂载位置已移动，请先恢复原目录或卸载", n)
		}
	}
}

func (p *Project) checkViewRemoval(t *Task) {
	if len(t.Config.ReadonlyExternals) > 0 {
		checkMountLocations(p.taskdir(t.Name), t.Config.ReadonlyExternals, true)
	}
	for _, n := range t.Config.ReadonlyExternals {
		dst := pathAt(p.taskdir(t.Name), n)
		if m := viewMount(dst); m != nil {
			if !ownedMount(m, filepath.Join(p.root, n), dst) {
				fail("拒绝卸载其他文件系统", dst)
			}
		} else if st, e := os.Lstat(dst); !errors.Is(e, os.ErrNotExist) {
			check(e)
			if !st.IsDir() || len(must(os.ReadDir(dst))) != 0 {
				fail("断开的挂载位置有本地内容，保留现场", dst)
			}
		}
	}
}
func (p *Project) detachViews(t *Task) {
	p.checkViewRemoval(t)
	for _, n := range t.Config.ReadonlyExternals {
		dst := pathAt(p.taskdir(t.Name), n)
		if m := viewMount(dst); m != nil {
			if !ownedMount(m, filepath.Join(p.root, n), dst) {
				fail("拒绝卸载其他文件系统", dst)
			}
			unmountExternal(dst)
		}
		// rmdir, never RemoveAll: preserve files placed in a disconnected view.
		if err := syscall.Rmdir(dst); err != nil && err != syscall.ENOENT {
			check(err)
		}
	}
}
