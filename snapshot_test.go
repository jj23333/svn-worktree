package main

import (
	"bytes"
	"crypto/sha1"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Git's --stdin-paths input is line-delimited, including for non-ASCII names.
// Exercise the true native reader with names requiring C quoting.
func TestBatchImportPaths(t *testing.T) {
	root := t.TempDir()
	p := project(filepath.Join(root, "main"))
	if err := os.MkdirAll(p.root, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(p.home, 0700); err != nil {
		t.Fatal(err)
	}
	git("", "init", "--bare", "--template=", p.repo)
	names := []string{"空 格", "quoted\"path", "line\nbreak", "a\\b", "tab\tname"}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(p.root, name), []byte(name), 0644); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := p.scan(p.root, Config{Include: []string{"."}}, nil, true)
	defer func() {
		if p.blobs != nil {
			p.blobs.close()
		}
	}()
	for _, name := range names {
		ref := sha1.Sum([]byte(fmt.Sprintf("blob %d%c%s", len(name), 0, name)))
		node := snapshot.Files[name]
		if node[1] != fmt.Sprintf("%x", ref) {
			t.Fatalf("wrong object ID for %q: %v", name, node)
		}
		var content bytes.Buffer
		p.stream(node[1], &content)
		if content.String() != name {
			t.Fatalf("wrong object content for %q", name)
		}
	}
}

func TestIncompleteFileReadIsRejected(t *testing.T) {
	if e := catch(func() { hashReader(5, bytes.NewBufferString("four")) }); e == nil {
		t.Fatal("accepted truncated file")
	}
}

func TestFindPackedBlobAndMissingBlob(t *testing.T) {
	p := project(filepath.Join(t.TempDir(), "wc"))
	if err := os.MkdirAll(p.home, 0700); err != nil {
		t.Fatal(err)
	}
	git("", "init", "--bare", "--template=", p.repo)
	id := p.blob("packed file")
	p.g("update-ref", "refs/tests/blob", id)
	p.g("repack", "-ad")
	if _, err := os.Stat(filepath.Join(p.repo, "objects", id[:2], id[2:])); !os.IsNotExist(err) {
		t.Fatal("fixture must have only the packed object")
	}
	missing := strings.Repeat("0", 40)
	found := p.storedBlobs([]string{id, missing})
	if !found[id] || found[missing] {
		t.Fatalf("wrong stored blobs: %v", found)
	}
}
