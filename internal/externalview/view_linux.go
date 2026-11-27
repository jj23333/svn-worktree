// Package externalview serves live, read-only directory views for SVN worktrees.
package externalview

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"golang.org/x/sys/unix"
)

// All lookups are relative to one pinned source directory. SVN can replace
// files during update; each new open resolves the current path again.
type node struct {
	fs.Inode
	root int
	rel  string
}

func visible(name string) bool {
	return !strings.EqualFold(name, ".svn") && !strings.EqualFold(name, ".git")
}

func (n *node) open(rel string, flags int) (*os.File, error) {
	fd, err := unix.Openat2(n.root, rel, &unix.OpenHow{
		Flags:   uint64(flags | unix.O_CLOEXEC),
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), rel), nil
}
func (n *node) attr(rel string, out *fuse.Attr) syscall.Errno {
	f, err := n.open(rel, unix.O_PATH)
	if errors.Is(err, unix.ELOOP) {
		return syscall.ENOENT
	}
	if err != nil {
		return fs.ToErrno(err)
	}
	defer f.Close()
	var st syscall.Stat_t
	if err = syscall.Fstat(int(f.Fd()), &st); err != nil {
		return fs.ToErrno(err)
	}
	switch st.Mode & syscall.S_IFMT {
	case syscall.S_IFREG, syscall.S_IFDIR:
	default:
		return syscall.ENOENT
	}
	out.FromStat(&st)
	out.Mode &^= 0222
	return 0
}
func (n *node) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	if !visible(name) {
		return nil, syscall.ENOENT
	}
	rel := filepath.Join(n.rel, name)
	if err := n.attr(rel, &out.Attr); err != 0 {
		return nil, err
	}
	child := &node{root: n.root, rel: rel}
	return n.NewInode(ctx, child, fs.StableAttr{Mode: out.Mode & syscall.S_IFMT, Ino: out.Ino}), 0
}
func (n *node) Getattr(ctx context.Context, handle fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	if f, ok := handle.(fs.FileGetattrer); ok {
		err := f.Getattr(ctx, out)
		out.Mode &^= 0222
		return err
	}
	return n.attr(n.rel, &out.Attr)
}
func (n *node) Readdir(ctx context.Context) (fs.DirStream, syscall.Errno) {
	f, err := n.open(n.rel, unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return nil, fs.ToErrno(err)
	}
	defer f.Close()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, fs.ToErrno(err)
	}
	files := make([]fuse.DirEntry, 0, len(entries))
	for _, e := range entries {
		if !visible(e.Name()) {
			continue
		}
		mode := uint32(syscall.S_IFREG)
		if e.IsDir() {
			mode = syscall.S_IFDIR
		} else if !e.Type().IsRegular() {
			continue
		}
		files = append(files, fuse.DirEntry{Name: e.Name(), Mode: mode})
	}
	return fs.NewListDirStream(files), 0
}
func (n *node) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	if flags&(syscall.O_ACCMODE|syscall.O_TRUNC|syscall.O_APPEND) != 0 {
		return nil, 0, syscall.EROFS
	}
	// Pin and check the inode before reopening: a concurrently replaced FIFO
	// or device must never be opened by the filesystem server.
	pin, err := n.open(n.rel, unix.O_PATH)
	if err != nil {
		return nil, 0, fs.ToErrno(err)
	}
	defer pin.Close()
	info, err := pin.Stat()
	if err != nil {
		return nil, 0, fs.ToErrno(err)
	}
	if !info.Mode().IsRegular() {
		return nil, 0, syscall.ENOENT
	}
	f, err := os.Open(fmt.Sprintf("/proc/self/fd/%d", pin.Fd()))
	if err != nil {
		return nil, 0, fs.ToErrno(err)
	}
	return readHandle{fs.NewLoopbackFileFromOS(f)}, fuse.FOPEN_DIRECT_IO, 0
}

// Export only read operations on this fd, including when a caller uses ioctl.
type readOperations interface {
	fs.FileReader
	fs.FileGetattrer
	fs.FileReleaser
}
type readHandle struct{ readOperations }

func Identity(st *syscall.Stat_t) string { return fmt.Sprintf("%x-%x", st.Dev, st.Ino) }

// Serve reports startup through the inherited pipe, which has no other writers.
// The process lifetime after startup is the lifetime of the FUSE mount.
func Serve(source, target, prefix string, ready *os.File) error {
	fd, err := unix.Open(source, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	var st syscall.Stat_t
	if err = syscall.Fstat(fd, &st); err != nil {
		return err
	}
	zero := time.Duration(0)
	root := &node{root: fd, rel: "."}
	opts := &fs.Options{AttrTimeout: &zero, EntryTimeout: &zero, NegativeTimeout: &zero, NullPermissions: true,
		MountOptions: fuse.MountOptions{Name: "svnwt", FsName: prefix + Identity(&st), Options: []string{"ro", "default_permissions", "noexec"}, DisableXAttrs: true}}
	server, err := fs.Mount(target, root, opts)
	if err != nil {
		return err
	}
	if _, err = ready.WriteString("ready\n"); err != nil {
		return errors.Join(err, server.Unmount())
	}
	ready.Close()
	server.Wait()
	return nil
}
