// Package testutil provides a subprocess fixture for crash-recovery tests.
package testutil

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
)

// CrashSVN makes a temporary "svn" symlink to the running test or benchmark.
// Only calls in the main working copy trigger the fault. Preview copies use SVN normally.
func CrashSVN(dir, wc, fault string) ([]string, error) {
	native, err := exec.LookPath("svn")
	if err != nil {
		return nil, err
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if err := os.Symlink(self, filepath.Join(dir, "svn")); err != nil {
		return nil, err
	}
	return []string{"PATH=" + dir + ":" + os.Getenv("PATH"), "SVNWT_NATIVE_SVN=" + native,
		"SVNWT_CRASH_WC=" + wc, "SVNWT_CRASH_AT=" + fault}, nil
}

// DispatchSVN handles the symlink invocation before the usual entry point.
func DispatchSVN() {
	native := os.Getenv("SVNWT_NATIVE_SVN")
	if filepath.Base(os.Args[0]) != "svn" || native == "" {
		return
	}
	dir, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	mainWC := dir == os.Getenv("SVNWT_CRASH_WC")
	args := os.Args[1:]
	fault := os.Getenv("SVNWT_CRASH_AT")
	if mainWC && fault == "writes" && slices.Contains(args, "status") {
		common, _ := os.ReadFile("common")
		plain, _ := os.ReadFile("plain")
		if string(common) == "new common\n" && string(plain) == "new plain\n" {
			killParent()
			os.Exit(1)
		}
	}
	if mainWC && fault == "move" && slices.Contains(args, "move") {
		cmd := exec.Command(native, args...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		killParent()
		os.Exit(0)
	}
	if err := syscall.Exec(native, append([]string{native}, args...), os.Environ()); err != nil {
		panic(err)
	}
}

func killParent() {
	if err := syscall.Kill(os.Getppid(), syscall.SIGKILL); err != nil {
		panic(err)
	}
}
