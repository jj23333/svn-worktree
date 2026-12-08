package tests

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestAddPreviewBeforeObjectImport(t *testing.T) {
	w := newWorkflow(t)
	w.svn("propset", "svn:ignore", ".env", ".")
	w.write(w.wc, ".env", "synthetic credential")
	w.mkdir(w.wc, "cache")
	w.write(w.wc, "cache/out", "excluded")
	w.write(w.wc, "local.cfg", "local")
	cfg := w.read(filepath.Dir(w.config), filepath.Base(w.config))
	w.write(filepath.Dir(w.config), filepath.Base(w.config), strings.Replace(cfg, "exclude = []", `exclude = ["cache"]`, 1)+"\nsensitive_patterns = [\".env\", \"*.cfg\"]\n")
	var r struct {
		Files    []string
		Count    int
		Bytes    int64
		Warnings map[string][]string
	}
	w.call(w.wc, 0, &r, "add", "A", "--dry-run")
	w.eq(r.Files, []string{".env", "AGENTS.md", "common", "local.cfg", "plain"})
	w.eq(r.Count, len(r.Files))
	size := 0
	for _, n := range r.Files {
		size += len(w.read(w.wc, n))
	}
	w.eq(r.Bytes, int64(size))
	w.eq(r.Warnings[".env"], []string{"sensitive"})
	w.eq(r.Warnings["local.cfg"], []string{"sensitive"})
	w.eq(len(w.list("list")), 0)
	repo := filepath.Join(filepath.Dir(w.config), "repository.git")
	count := w.run(w.root, "git", "--git-dir", repo, "count-objects", "-v")
	w.contains(count, "count: 0\n")
	cmd := exec.Command(w.binary, "--project", w.wc, "--json", "add", "A")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.Output()
	w.must(err)
	var created result
	w.must(json.Unmarshal(stdout, &created))
	w.contains(stderr.String(), ".env")
	w.contains(stderr.String(), "local.cfg")
	w.eq(w.read(created.Path, ".env"), "synthetic credential")
	w.mkdir(w.wc, "build")
	w.write(w.wc, "build/big", "")
	w.must(os.Truncate(filepath.Join(w.wc, "build/big"), 50<<20))
	w.call(w.wc, 0, &r, "add", "B", "--dry-run")
	w.eq(r.Warnings["build/big"], []string{"large", "build"})
}
