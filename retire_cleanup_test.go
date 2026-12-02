package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// Exercise the interval after the last complete inventory. The public path
// may then contain something that was never seen by the worktree inventory.
func TestRetireClaimProtectsLateWrites(t *testing.T) {
	for _, event := range []string{"added", "replaced", "open_writer", "held_after_crash"} {
		t.Run(event, func(t *testing.T) {
			wd, shelf := t.TempDir(), t.TempDir()
			p := &Project{}
			path := filepath.Join(wd, "known")
			check(os.WriteFile(path, []byte("checkpoint"), 0600))
			nodes := Tree{"known": p.node(path, false)}
			var writer *os.File
			switch event {
			case "added":
				check(os.WriteFile(filepath.Join(wd, ".ignored.log"), []byte("late"), 0600))
			case "replaced":
				check(os.WriteFile(path, []byte("my edit"), 0600))
			case "open_writer":
				writer = must(os.OpenFile(path, os.O_WRONLY, 0))
				defer writer.Close()
			case "held_after_crash":
				moveExclusive(path, retireHeldPath(shelf, "known"))
				check(os.WriteFile(path, []byte("replacement"), 0600))
			}
			problem := catch(func() { p.cleanRetireFiles(wd, shelf, nodes, nil, dirIdentity(wd)) })
			if problem == nil {
				t.Fatal("late content unexpectedly removed")
			}
			switch event {
			case "added":
				if string(must(os.ReadFile(filepath.Join(wd, ".ignored.log")))) != "late" {
					t.Fatal("lost ignored log")
				}
			case "held_after_crash":
				if string(must(os.ReadFile(path))) != "replacement" {
					t.Fatal("lost replacement during recovery")
				}
			case "replaced":
				if !slices.Contains(problem.Paths, "known") || string(must(os.ReadFile(path))) != "my edit" {
					t.Fatal(problem)
				}
			case "open_writer":
				_, err := writer.WriteAt([]byte("NEW"), 0)
				check(err)
				if string(must(os.ReadFile(path))) != "NEWckpoint" {
					t.Fatal("writer lost its file")
				}
			}
		})
	}
}
