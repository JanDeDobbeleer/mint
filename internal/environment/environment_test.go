package environment

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type tarEntry struct {
	name, link, body string
	kind             byte
}

func archive(t *testing.T, entries ...tarEntry) []byte {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for _, entry := range entries {
		h := &tar.Header{Name: entry.name, Typeflag: entry.kind, Linkname: entry.link, Mode: 0o644}
		if entry.kind == tar.TypeReg {
			h.Size = int64(len(entry.body))
		}
		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(entry.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func digest(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func newStore(t *testing.T) (*Store, string, []byte) {
	t.Helper()
	dir := t.TempDir()
	key := bytes.Repeat([]byte{0x42}, 32)
	s, err := Open(dir, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, dir, key
}

func descriptor(root, dep []byte) Descriptor {
	return Descriptor{Version: 1, Architecture: "arm64", RootfsSHA256: digest(root),
		Dependencies: []Dependency{{Name: "toolchain", SHA256: digest(dep)}}}
}

func TestStageApproveResolveUpdatePrune(t *testing.T) {
	s, _, _ := newStore(t)
	root := archive(t, tarEntry{name: "./", kind: tar.TypeDir}, tarEntry{name: "bin/tool", kind: tar.TypeReg, body: "old"}, tarEntry{name: "usr/tool", kind: tar.TypeSymlink, link: "../bin/tool"}, tarEntry{name: "absolute", kind: tar.TypeSymlink, link: "/bin/tool"})
	dep := archive(t, tarEntry{name: "tools/tool", kind: tar.TypeReg, body: "dependency"})
	d := descriptor(root, dep)
	sources := map[string]io.Reader{digest(root): bytes.NewReader(root), digest(dep): bytes.NewReader(dep)}
	if err := s.Stage(d, sources); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Resolve(d); err == nil {
		t.Fatal("staging must not approve")
	}
	id, err := s.Approve(d)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := s.Resolve(d)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(resolved.Assets[d.RootfsSHA256])
	if err != nil || !bytes.Equal(got, root) {
		t.Fatal("resolved rootfs differs", err)
	}
	if err := resolved.Close(); err != nil {
		t.Fatal(err)
	}
	changed := d
	changed.Architecture = "amd64"
	if _, err := s.Resolve(changed); err == nil {
		t.Fatal("modified descriptor resolved")
	}
	nextRoot := archive(t, tarEntry{name: "bin/tool", kind: tar.TypeReg, body: "new"})
	next := descriptor(nextRoot, dep)
	nextID, err := s.Update(d, next, map[string]io.Reader{digest(nextRoot): bytes.NewReader(nextRoot)})
	if err != nil || nextID == id {
		t.Fatalf("update: %s %v", nextID, err)
	}
	if _, err := s.Prune([]string{id}, map[string]struct{}{d.RootfsSHA256: {}}); err == nil {
		t.Fatal("revoked an in-use approval")
	}
	result, err := s.Prune([]string{id}, map[string]struct{}{next.RootfsSHA256: {}})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Approvals) != 1 || result.Approvals[0] != id || len(result.Assets) != 1 || result.Assets[0] != d.RootfsSHA256 {
		t.Fatalf("unexpected prune result: %+v", result)
	}
	r, err := s.Resolve(next)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	if _, err := s.Resolve(d); err == nil {
		t.Fatal("obsolete approval still resolves")
	}
}

func TestUnsafeArchives(t *testing.T) {
	tests := []struct {
		name    string
		entries []tarEntry
		rootfs  bool
	}{
		{"traversal", []tarEntry{{name: "../escape", kind: tar.TypeReg}}, true},
		{"absolute", []tarEntry{{name: "/escape", kind: tar.TypeReg}}, true},
		{"windows", []tarEntry{{name: `a\escape`, kind: tar.TypeReg}}, true},
		{"device", []tarEntry{{name: "dev", kind: tar.TypeChar}}, true},
		{"hardlink", []tarEntry{{name: "x", kind: tar.TypeLink, link: "y"}}, true},
		{"escape link", []tarEntry{{name: "a", kind: tar.TypeSymlink, link: "../outside"}}, true},
		{"absolute link escape", []tarEntry{{name: "a", kind: tar.TypeSymlink, link: "/../../outside"}}, true},
		{"symlink parent", []tarEntry{{name: "a", kind: tar.TypeSymlink, link: "dir"}, {name: "a/file", kind: tar.TypeReg}}, true},
		{"symlink chain escape", []tarEntry{{name: "dir/link", kind: tar.TypeSymlink, link: ".."}, {name: "a", kind: tar.TypeSymlink, link: "dir/link/../outside"}}, true},
		{"dependency symlink", []tarEntry{{name: "a", kind: tar.TypeSymlink, link: "b"}}, false},
		{"duplicates", []tarEntry{{name: "a", kind: tar.TypeReg}, {name: "./a", kind: tar.TypeReg}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := archive(t, tt.entries...)
			s, _, _ := newStore(t)
			root := b
			dep := archive(t, tarEntry{name: "safe", kind: tar.TypeReg, body: "ok"})
			if !tt.rootfs {
				root, dep = dep, b
			}
			d := descriptor(root, dep)
			err := s.Stage(d, map[string]io.Reader{digest(root): bytes.NewReader(root), digest(dep): bytes.NewReader(dep)})
			if err == nil {
				t.Fatal("unsafe archive accepted")
			}
		})
	}
}

func TestApprovalAndAssetTampering(t *testing.T) {
	s, dir, key := newStore(t)
	root := archive(t, tarEntry{name: "root", kind: tar.TypeReg, body: "a"})
	dep := archive(t, tarEntry{name: "dep", kind: tar.TypeReg, body: "b"})
	d := descriptor(root, dep)
	if err := s.Stage(d, map[string]io.Reader{digest(root): bytes.NewReader(root), digest(dep): bytes.NewReader(dep)}); err != nil {
		t.Fatal(err)
	}
	id, err := s.Approve(d)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	other, err := Open(dir, bytes.Repeat([]byte{0x43}, len(key)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Resolve(d); err == nil {
		t.Fatal("wrong key accepted")
	}
	_ = other.Close()
	s, err = Open(dir, key)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	approvalPath := filepath.Join(dir, approvalName(id))
	original, err := os.ReadFile(approvalPath)
	if err != nil {
		t.Fatal(err)
	}
	tampered := bytes.Replace(original, []byte("arm64"), []byte("amd64"), 1)
	if err := os.WriteFile(approvalPath, tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Resolve(d); err == nil {
		t.Fatal("tampered approval accepted")
	}
	if _, err := s.Prune(nil, nil); err == nil {
		t.Fatal("prune ignored invalid approval")
	}
	if err := os.WriteFile(approvalPath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, assetName(d.RootfsSHA256)), dep, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Resolve(d); err == nil {
		t.Fatal("tampered asset accepted")
	}
}

func TestBadSourcesAndCleanup(t *testing.T) {
	s, dir, _ := newStore(t)
	root := archive(t, tarEntry{name: "root", kind: tar.TypeReg})
	dep := archive(t, tarEntry{name: "dep", kind: tar.TypeReg})
	d := descriptor(root, dep)
	if err := s.Stage(d, map[string]io.Reader{digest(root): strings.NewReader("wrong")}); err == nil {
		t.Fatal("digest mismatch accepted")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != lockName {
		t.Fatalf("temporary files remain: %v %v", entries, err)
	}
	if _, err := s.Approve(d); err == nil {
		t.Fatal("missing assets approved")
	}
}

func TestStoreRejectsSymlinkAsset(t *testing.T) {
	s, dir, _ := newStore(t)
	root := archive(t, tarEntry{name: "root", kind: tar.TypeReg})
	dep := archive(t, tarEntry{name: "dep", kind: tar.TypeReg})
	d := descriptor(root, dep)
	target := filepath.Join(dir, "unrelated")
	if err := os.WriteFile(target, root, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, assetName(d.RootfsSHA256))); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := s.Stage(d, nil); err == nil {
		t.Fatal("accepted symlink asset")
	}
	if _, err := s.Prune(nil, nil); err == nil {
		t.Fatal("prune accepted symlink asset")
	}
}

func TestTarTrailingContentAndTruncation(t *testing.T) {
	safe := archive(t, tarEntry{name: "file", kind: tar.TypeReg, body: "ok"})
	concatenated := append(bytes.Clone(safe), safe...)
	truncated := safe[:len(safe)-512]
	zeroBody := archive(t, tarEntry{name: "file", kind: tar.TypeReg, body: strings.Repeat("\x00", 1024)})
	missingFooter := zeroBody[:len(zeroBody)-1024]
	for _, b := range [][]byte{concatenated, truncated, missingFooter, make([]byte, 1024)} {
		s, _, _ := newStore(t)
		dep := archive(t, tarEntry{name: "dep", kind: tar.TypeReg})
		d := descriptor(b, dep)
		if err := s.Stage(d, map[string]io.Reader{digest(b): bytes.NewReader(b)}); err == nil {
			t.Fatal("accepted invalid tar")
		}
	}
}

func TestDescriptorStrict(t *testing.T) {
	hash := strings.Repeat("a", 64)
	base := fmt.Sprintf("version: 1\narchitecture: arm64\nrootfs_sha256: %s\ndependencies: []\n", hash)
	if _, err := ParseDescriptor(strings.NewReader(base)); err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{
		base + "commands: [curl]\n",
		base + "credentials: secret\n",
		base + "---\nversion: 1\n",
		base + "version: 1\n",
		strings.Replace(base, hash, strings.ToUpper(hash), 1),
		strings.Replace(base, "arm64", "unknown", 1),
	} {
		if _, err := ParseDescriptor(strings.NewReader(input)); err == nil {
			t.Fatalf("accepted invalid descriptor %q", input)
		}
	}
}

func TestPruneUnapprovedAndInUse(t *testing.T) {
	s, _, _ := newStore(t)
	root := archive(t, tarEntry{name: "a", kind: tar.TypeReg})
	dep := archive(t, tarEntry{name: "b", kind: tar.TypeReg})
	d := descriptor(root, dep)
	if err := s.Stage(d, map[string]io.Reader{digest(root): bytes.NewReader(root), digest(dep): bytes.NewReader(dep)}); err != nil {
		t.Fatal(err)
	}
	r, err := s.Prune(nil, map[string]struct{}{d.RootfsSHA256: {}})
	if err != nil || len(r.Assets) != 1 || r.Assets[0] != digest(dep) {
		t.Fatalf("bad prune result: %+v %v", r, err)
	}
	if _, err := s.Approve(d); err == nil {
		t.Fatal("approved after dependency was pruned")
	}
}
