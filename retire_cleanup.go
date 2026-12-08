package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// The worktree stays at its published path. Its Git registration is moved
// aside before the last index check, so native Git cannot stage into an index
// we are about to discard. No reset or recursive worktree removal is needed.
type retireCleanup struct {
	Phase      string    `json:"phase"`
	Admin      string    `json:"admin"`
	AdminID    [2]uint64 `json:"admin_id"`
	WorkID     [2]uint64 `json:"work_id"`
	Gitfile    Node      `json:"gitfile"`
	Dirs       []string  `json:"dirs"`
	PriorState string    `json:"prior_state"`
	Legacy     bool      `json:"legacy,omitempty"`
}

func dirIdentity(path string) [2]uint64 {
	info := must(os.Lstat(path))
	if !info.IsDir() {
		fail("预期独立目录", path)
	}
	s := signatureOf(info)
	return [2]uint64{s.Device, s.Inode}
}

func moveExclusive(src, dst string) {
	check(unix.Renameat2(unix.AT_FDCWD, src, unix.AT_FDCWD, dst, unix.RENAME_NOREPLACE))
	syncDir(filepath.Dir(src))
	syncDir(filepath.Dir(dst))
}

func ownsIndexLock(admin, guard string) bool {
	if guard == "" {
		return false
	}
	owner, err := os.Lstat(guard)
	lock, lockErr := os.Lstat(filepath.Join(admin, "index.lock"))
	return err == nil && lockErr == nil && os.SameFile(owner, lock)
}

// A hard link identifies our native Git lock across process death. A lock
// left by another process must never be mistaken for this retirement's lock.
func lockDetachedIndex(admin, guard string) {
	f := must(os.OpenFile(guard, os.O_CREATE|os.O_WRONLY, 0600))
	check(f.Close())
	if err := os.Link(guard, filepath.Join(admin, "index.lock")); err != nil && !ownsIndexLock(admin, guard) {
		fail("Git 暂存区已锁定或无法加锁: "+err.Error(), filepath.Join(admin, "index.lock"))
	}
}

func (p *Project) checkRetireIndex(t *Task, admin, guard string) {
	if lock := filepath.Join(admin, "locked"); exists(lock) {
		fail("Git 工作区已锁定: "+strings.TrimSpace(string(must(os.ReadFile(lock)))), lock)
	}
	if lock := filepath.Join(admin, "index.lock"); exists(lock) && !ownsIndexLock(admin, guard) {
		fail("Git 暂存区已锁定，请先解除锁定", lock)
	}
	g := func(argv ...string) []byte {
		return git(p.home, args([]string{"--no-optional-locks", "--git-dir", admin, "--work-tree", p.home}, argv...)...)
	}
	if trim(g("symbolic-ref", "HEAD")) != "refs/heads/tasks/"+t.Name {
		fail("Git 分支与任务登记不符", admin)
	}
	head := trim(g("rev-parse", "HEAD"))
	legacyHead := ""
	if t.Retirement != nil {
		legacyHead = t.Retirement.CleanupHead
	}
	if head != t.Tip && head != legacyHead {
		fail("任务工作区 HEAD 与预期检查点不符", admin)
	}
	staged := func(commit string) string {
		return trimNUL(g("diff", "--cached", "--ita-visible-in-index", "--no-renames", "--name-only", "-z", commit, "--"))
	}
	if paths := staged(head); paths != "" {
		// Old versions could die between updating the index and updating HEAD.
		// Accept only the exact recorded cleanup tree, without rewriting the index.
		if legacyHead != "" && head == t.Tip && staged(legacyHead) == "" {
			return
		}
		fail("工作区有未处理的暂存内容", strings.Split(paths, "\x00")...)
	}
}

// Walk the actual filesystem, including ignored paths and nested VCS metadata.
// Only the linked worktree's own .git file and verified external views receive
// special handling. Once deletion starts, missing verified entries are normal.
func (p *Project) retireInventory(t *Task, c *retireCleanup, nodes Tree, partial bool, views []string) []string {
	root := p.taskdir(t.Name)
	if dirIdentity(root) != c.WorkID {
		fail("任务工作目录已被替换，保留现场", root)
	}
	checkMountLocations(root, views, true)
	var dirs, unknown, dirty []string
	seen := map[string]bool{}
	check(filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || path == root {
			return err
		}
		n := must(filepath.Rel(root, path))
		if slices.Contains(views, n) && entry.IsDir() {
			return filepath.SkipDir
		}
		if entry.IsDir() {
			dirs = append(dirs, n)
			if nodes[n] != absent {
				dirty = append(dirty, n)
			}
			return nil
		}
		seen[n] = true
		switch {
		case nodes[n] == absent:
			unknown = append(unknown, n)
		case p.node(path, false) != nodes[n]:
			dirty = append(dirty, n)
		}
		return nil
	}))
	if len(unknown) != 0 {
		fail("工作区中有未跟踪文件，已保留副本，请核对备份并移出后重试", unknown...)
	}
	if !partial {
		dirty = union(dirty, difference(keys(nodes), keys(seen)), changed(set(managed(dirs, t.Config)), set(t.TipDirs)), changed(t.WorkProps, t.TipProps))
	}
	if c.Dirs != nil {
		dirty = union(dirty, difference(dirs, c.Dirs))
	}
	if len(dirty) > 0 {
		fail("工作区有尚未生成检查点的修改", dirty...)
	}
	return unique(dirs)
}

func gitPointer(base, path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(base, path)
}

func (p *Project) checkAdminPath(t *Task, admin string) {
	if filepath.Dir(admin) != filepath.Join(p.repo, "worktrees") ||
		gitPointer(admin, trim(must(os.ReadFile(filepath.Join(admin, "gitdir"))))) != filepath.Join(p.taskdir(t.Name), ".git") {
		fail("Git 工作区登记不符", admin)
	}
}

func (p *Project) retireAreas(t *Task) (string, string) {
	n := ".svn-wt-retire-" + t.Name
	return filepath.Join(p.repo, n), filepath.Join(filepath.Dir(p.taskdir(t.Name)), n)
}

func (p *Project) prepareRetire(t *Task) *retireCleanup {
	wd := p.worktree(t)
	admin := trim(git(wd, "rev-parse", "--absolute-git-dir"))
	p.checkAdminPath(t, admin)
	p.checkRetireIndex(t, admin, "")
	p.checkViewRemoval(t)
	metadata, shelf := p.retireAreas(t)
	if exists(metadata) || exists(shelf) {
		fail("退役临时目录已被占用", metadata, shelf)
	}
	c := &retireCleanup{Phase: "checking", Admin: filepath.Base(admin), AdminID: dirIdentity(admin), WorkID: dirIdentity(wd),
		Gitfile: p.node(filepath.Join(wd, ".git"), false), PriorState: t.State}
	nodes := p.tip(t)
	nodes[".git"] = c.Gitfile
	c.Dirs = p.retireInventory(t, c, nodes, false, t.Config.ReadonlyExternals)
	return c
}

// Imported only for an already authorized retirement interrupted in the old
// Git removal/reset. The Git registration and worktree can be gone separately.
func (p *Project) legacyRetireCleanup(t *Task) *retireCleanup {
	c := &retireCleanup{Phase: "checking", Legacy: true}
	wd := p.taskdir(t.Name)
	regs := filepath.Join(p.repo, "worktrees")
	if exists(regs) {
		for _, e := range must(os.ReadDir(regs)) {
			dir := filepath.Join(regs, e.Name())
			v, err := os.ReadFile(filepath.Join(dir, "gitdir"))
			if err == nil && gitPointer(dir, trim(v)) == filepath.Join(wd, ".git") {
				p.checkAdminPath(t, dir)
				p.checkRetireIndex(t, dir, "")
				c.Admin, c.AdminID = e.Name(), dirIdentity(dir)
				break
			}
		}
	}
	if exists(wd) {
		c.WorkID = dirIdentity(wd)
		path := filepath.Join(wd, ".git")
		if exists(path) {
			if !must(os.Lstat(path)).Mode().IsRegular() {
				fail("工作区 .git 已变化", path)
			}
			target, ok := strings.CutPrefix(trim(must(os.ReadFile(path))), "gitdir: ")
			target = gitPointer(wd, target)
			if !ok || filepath.Dir(target) != regs || (c.Admin != "" && filepath.Base(target) != c.Admin) ||
				(c.Admin == "" && filepath.Base(target) != t.Name) {
				fail("工作区 .git 登记不符", path)
			}
			c.Gitfile = p.node(path, false)
		}
		p.checkViewRemoval(t)
		nodes := p.tip(t)
		if c.Gitfile != absent {
			nodes[".git"] = c.Gitfile
		}
		c.Dirs = p.retireInventory(t, c, nodes, true, t.Config.ReadonlyExternals)
	}
	return c
}

func (p *Project) finishRetire(t *Task, applying bool) {
	c := t.RetireCleanup
	if c == nil {
		c = p.legacyRetireCleanup(t)
		t.RetireCleanup = c
		p.save(t)
	}
	wd := p.taskdir(t.Name)
	metadata, shelf := p.retireAreas(t)
	privateAdmin := filepath.Join(metadata, "admin")
	guard := filepath.Join(metadata, "index-guard")
	check(os.MkdirAll(metadata, 0700))
	check(os.MkdirAll(shelf, 0700))
	nodes := p.tip(t)
	if c.Gitfile != absent {
		nodes[".git"] = c.Gitfile
	}
	if c.Phase == "checking" {
		problem := catch(func() {
			if c.Admin != "" {
				original := filepath.Join(p.repo, "worktrees", c.Admin)
				if !exists(privateAdmin) {
					if dirIdentity(original) != c.AdminID {
						fail("Git 登记已被替换", original)
					}
					p.checkRetireIndex(t, original, "")
					moveExclusive(original, privateAdmin)
				}
				if dirIdentity(privateAdmin) != c.AdminID {
					fail("隔离的 Git 登记不符", privateAdmin)
				}
				lockDetachedIndex(privateAdmin, guard)
				p.checkRetireIndex(t, privateAdmin, guard)
			}
			if exists(wd) {
				p.checkViewRemoval(t)
				c.Dirs = p.retireInventory(t, c, nodes, c.Legacy, t.Config.ReadonlyExternals)
				p.detachViews(t)
			} else if !c.Legacy {
				fail("任务工作目录丢失", wd)
			}
		})
		if problem != nil {
			// No work files have been removed yet. Restore normal Git access
			// so a caller can inspect a late staged change or remove a lock.
			if c.Admin != "" && exists(privateAdmin) && dirIdentity(privateAdmin) == c.AdminID {
				if ownsIndexLock(privateAdmin, guard) {
					check(os.Remove(filepath.Join(privateAdmin, "index.lock")))
				}
				moveExclusive(privateAdmin, filepath.Join(p.repo, "worktrees", c.Admin))
			}
			if applying && !c.Legacy {
				if exists(guard) {
					check(os.Remove(guard))
				}
				check(os.Remove(shelf))
				check(os.Remove(metadata))
				t.State, t.Retirement, t.RetireCleanup, t.DiscardPreview = c.PriorState, nil, nil, ""
				p.save(t)
			}
			panic(*problem)
		}
		c.Phase = "cleaning"
		p.save(t)
	}
	if c.Phase == "cleaning" {
		if c.Admin != "" {
			if dirIdentity(privateAdmin) != c.AdminID {
				fail("隔离的 Git 登记不符", privateAdmin)
			}
			lockDetachedIndex(privateAdmin, guard)
			p.checkRetireIndex(t, privateAdmin, guard)
		}
		if exists(wd) {
			p.retireInventory(t, c, nodes, true, nil)
			if problem := catch(func() { p.cleanRetireFiles(wd, shelf, nodes, c.Dirs, c.WorkID) }); problem != nil {
				// rmdir may have encountered a file created since the inventory.
				// Preserve it and report the individual path for backup.
				if exists(wd) {
					p.retireInventory(t, c, nodes, true, nil)
				}
				panic(*problem)
			}
		}
		if entries := must(os.ReadDir(shelf)); len(entries) != 0 {
			fail("退役暂存目录仍有文件，保留现场", shelf)
		}
		c.Phase = "finalizing"
		p.save(t)
	}
	if c.Phase != "finalizing" {
		fail("未知的退役恢复阶段")
	}
	if exists(wd) {
		fail("退役目录被重新创建，保留现场", wd)
	}
	checkMountLocations(metadata, nil, true)
	// Only detached private Git bookkeeping may be recursively removed.
	if exists(privateAdmin) {
		if dirIdentity(privateAdmin) != c.AdminID {
			fail("隔离的 Git 登记已被替换", privateAdmin)
		}
		check(os.RemoveAll(privateAdmin))
	}
	if exists(guard) {
		check(os.Remove(guard))
	}
	check(os.Remove(metadata))
	check(os.Remove(shelf))
	t.State, t.RetireCleanup = "removed", nil
	p.save(t)
}

// Pin each parent without traversing symlinks. A concurrently replaced parent
// cannot redirect a rename or rmdir into the SVN working copy.
func retireParent(root int, n string) (int, error) {
	parent := filepath.Dir(n)
	how := unix.OpenHow{Flags: unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV}
	fd, err := unix.Openat2(root, parent, &how)
	if !errors.Is(err, unix.ENOSYS) {
		return fd, err
	}
	// Older kernels lack openat2. The inventory verifies mount boundaries;
	// pin and check each component instead of following mutable pathnames.
	fd, err = unix.Dup(root)
	if err != nil {
		return -1, err
	}
	for _, part := range strings.Split(parent, "/") {
		if part == "." {
			continue
		}
		next, err := unix.Openat(fd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		unix.Close(fd)
		if err != nil {
			return -1, err
		}
		fd = next
	}
	return fd, nil
}

func retireHeldPath(shelf, n string) string {
	return filepath.Join(shelf, fmt.Sprintf("%x", sha256.Sum256([]byte(n))))
}

func (p *Project) cleanRetireFiles(wd, shelf string, nodes Tree, dirs []string, workID [2]uint64) {
	root := must(unix.Open(wd, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0))
	defer unix.Close(root)
	var st unix.Stat_t
	check(unix.Fstat(root, &st))
	if [2]uint64{uint64(st.Dev), st.Ino} != workID {
		fail("任务工作目录已被替换，保留现场", wd)
	}
	for _, n := range keys(nodes) {
		held := retireHeldPath(shelf, n)
		parent, err := retireParent(root, n)
		if errors.Is(err, unix.ENOENT) && !exists(held) {
			continue
		}
		check(err)
		func() {
			defer unix.Close(parent)
			name := filepath.Base(n)
			if !exists(held) {
				err := unix.Renameat2(parent, name, unix.AT_FDCWD, held, unix.RENAME_NOREPLACE)
				if errors.Is(err, unix.ENOENT) {
					return
				}
				if err != nil {
					fail("暂时无法回收文件: "+err.Error(), n)
				}
			}
			// Check the object we actually claimed, not an earlier occupant
			// of the public path. A concurrent replacement is never unlinked.
			if problem := catch(func() { p.discardRetireFile(held, nodes[n]) }); problem != nil {
				if err := unix.Renameat2(unix.AT_FDCWD, held, parent, name, unix.RENAME_NOREPLACE); err != nil {
					fail("文件已变化，暂存的原件和工作目录均已保留", n, held)
				}
				fail(problem.Message, n)
			}
		}()
	}
	for _, n := range dirOrder(dirs, true) {
		parent, err := retireParent(root, n)
		if errors.Is(err, unix.ENOENT) {
			continue
		}
		check(err)
		err = unix.Unlinkat(parent, filepath.Base(n), unix.AT_REMOVEDIR)
		unix.Close(parent)
		if err != nil && !errors.Is(err, unix.ENOENT) {
			fail("目录清理未完成，保留现场: "+err.Error(), n)
		}
	}
	if dirIdentity(wd) != workID {
		fail("任务工作目录已被替换，保留现场", wd)
	}
	if err := syscall.Rmdir(wd); err != nil {
		fail("目录清理未完成，保留现场: "+err.Error(), wd)
	}
	syncDir(filepath.Dir(wd))
}

func (p *Project) discardRetireFile(held string, want Node) {
	var lease *os.File
	if must(os.Lstat(held)).Mode().IsRegular() {
		// Renaming isolates the pathname, but an editor can still have the
		// inode open for writing. Keep a read lease through the final unlink.
		lease = must(os.Open(held))
		defer lease.Close()
		if _, err := unix.FcntlInt(lease.Fd(), unix.F_SETLEASE, unix.F_RDLCK); err != nil {
			fail("无法取得文件读租约，已保留文件: " + err.Error())
		}
	}
	if p.node(held, false) != want {
		fail("文件已变化，保留现场")
	}
	if lease != nil && must(unix.FcntlInt(lease.Fd(), unix.F_GETLEASE, 0)) != unix.F_RDLCK {
		fail("文件读租约已被请求解除，保留现场")
	}
	check(syscall.Unlink(held))
}
