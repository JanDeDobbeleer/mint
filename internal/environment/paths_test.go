package environment

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestResolvedPathsAndLifetime(t *testing.T) {
	s, _, _ := newStore(t)
	root := archive(t, tarEntry{name: "root", kind: '0', body: "root"})
	dep := archive(t, tarEntry{name: "dep", kind: '0', body: "dependency"})
	d := descriptor(root, dep)
	if err := s.Stage(d, map[string]io.Reader{digest(root): bytes.NewReader(root), digest(dep): bytes.NewReader(dep)}); err != nil {
		t.Fatal(err)
	}
	id, err := s.Approve(d)
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.Resolve(d)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range [][]byte{root, dep} {
		path := r.Paths[digest(expected)]
		if !filepath.IsAbs(path) {
			t.Fatalf("path is not absolute: %q", path)
		}
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, expected) {
			t.Fatalf("path does not refer to verified asset: %v", err)
		}
	}
	if _, err := s.Prune([]string{id}, nil); err == nil {
		t.Fatal("prune allowed while paths are held")
	}
	if err := s.Close(); err == nil {
		t.Fatal("store closed while paths are held")
	}
	if _, err := Open(s.path, bytes.Repeat([]byte{0x42}, 32)); !errors.Is(err, ErrStoreLocked) {
		t.Fatalf("store lock was released: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Prune([]string{id}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestResolveRejectsReplacedAssetPath(t *testing.T) {
	s, dir, _ := newStore(t)
	root := archive(t, tarEntry{name: "root", kind: '0', body: "root"})
	dep := archive(t, tarEntry{name: "dep", kind: '0', body: "dependency"})
	d := descriptor(root, dep)
	if err := s.Stage(d, map[string]io.Reader{digest(root): bytes.NewReader(root), digest(dep): bytes.NewReader(dep)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Approve(d); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(dir, assetName(d.RootfsSHA256))
	target := filepath.Join(dir, "replacement")
	if err := os.Rename(name, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, name); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := s.Resolve(d); err == nil {
		t.Fatal("resolved a symlink asset")
	}
}

func TestOpenRejectsSymlinkDirectoryComponent(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(target, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	for _, path := range []string{link, filepath.Join(link, "nested")} {
		if _, err := Open(path, bytes.Repeat([]byte{1}, 32)); err == nil {
			t.Fatalf("opened a symlink directory: %s", path)
		}
	}
}

func TestResolveRejectsReplacedStoreDirectory(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "store")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir, bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	root := archive(t, tarEntry{name: "root", kind: '0', body: "root"})
	dep := archive(t, tarEntry{name: "dep", kind: '0', body: "dependency"})
	d := descriptor(root, dep)
	if err := s.Stage(d, map[string]io.Reader{digest(root): bytes.NewReader(root), digest(dep): bytes.NewReader(dep)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Approve(d); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(base, "other")
	if err := os.Mkdir(other, 0o700); err != nil {
		t.Fatal(err)
	}
	s.path = other
	if _, err := s.Resolve(d); err == nil {
		t.Fatal("resolved with a different directory identity")
	}
	s.path = dir
	moved := filepath.Join(base, "moved")
	if err := os.Rename(dir, moved); err != nil {
		t.Logf("cannot rename open store: %v", err)
		return
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Resolve(d); err == nil {
		t.Fatal("resolved after store directory replacement")
	}
}
