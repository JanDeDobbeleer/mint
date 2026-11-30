package flow

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	maxWorkspaceBytes = 512 << 20
	maxWorkspaceFiles = 100000
	maxFileBytes      = 64 << 20
)

type File struct {
	Data []byte
	Mode fs.FileMode
}

func Snapshot(workspace string) (map[string]File, error) {
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return nil, errors.New("cannot open staged workspace")
	}
	defer func() { _ = root.Close() }()
	files := make(map[string]File)
	total := 0
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return errors.New("cannot inspect staged workspace")
		}
		if strings.EqualFold(entry.Name(), ".git") || strings.EqualFold(entry.Name(), ".mint-cache") {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() > maxFileBytes {
			return errors.New("staged workspace contains a link, special file, or oversized file")
		}
		file, err := root.Open(name)
		if err != nil {
			return errors.New("cannot read staged workspace")
		}
		actual, statErr := file.Stat()
		if statErr != nil || !os.SameFile(info, actual) || !actual.Mode().IsRegular() {
			_ = file.Close()
			return errors.New("staged workspace changed during inspection")
		}
		data, readErr := io.ReadAll(io.LimitReader(file, maxFileBytes+1))
		_ = file.Close()
		total += len(data)
		if readErr != nil || len(data) > maxFileBytes || total > maxWorkspaceBytes || len(files) >= maxWorkspaceFiles {
			return errors.New("staged workspace exceeds its file or byte budget")
		}
		files[name] = File{Data: data, Mode: info.Mode().Perm()}
		return nil
	})
	return files, err
}

func pathOverlap(first, second string) bool {
	within := func(root, child string) bool {
		relative, err := filepath.Rel(root, child)
		return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
	}
	return within(first, second) || within(second, first)
}

func PrepareWorkspace(source string, denied []string) (string, error) {
	source, err := filepath.Abs(source)
	if err != nil {
		return "", errors.New("invalid source workspace")
	}
	source, err = filepath.EvalSymlinks(source)
	if err != nil {
		return "", errors.New("cannot resolve source workspace")
	}
	for _, path := range denied {
		path, err := filepath.Abs(path)
		if err != nil {
			return "", errors.New("invalid protected directory")
		}
		if canonical, err := filepath.EvalSymlinks(path); err == nil {
			path = canonical
		}
		if pathOverlap(source, path) {
			return "", errors.New("source workspace overlaps a credential or controller directory")
		}
	}
	files, err := Snapshot(source)
	if err != nil {
		return "", err
	}
	workspace, err := os.MkdirTemp("", "mint-workspace-")
	if err != nil {
		return "", errors.New("cannot create private offline workspace")
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(workspace)
		}
	}()
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return "", errors.New("cannot open private offline workspace")
	}
	defer func() { _ = root.Close() }()
	for name, file := range files {
		if err := root.MkdirAll(filepath.Dir(filepath.FromSlash(name)), 0o700); err != nil {
			return "", errors.New("cannot stage workspace directory")
		}
		output, err := root.OpenFile(filepath.FromSlash(name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, file.Mode|0o600)
		if err != nil {
			return "", errors.New("cannot stage workspace file")
		}
		_, writeErr := output.Write(file.Data)
		closeErr := output.Close()
		if writeErr != nil || closeErr != nil {
			return "", errors.New("cannot persist staged workspace file")
		}
	}
	ok = true
	return workspace, nil
}

func WorkspaceDigest(workspace string) (string, error) {
	files, err := Snapshot(workspace)
	if err != nil {
		return "", err
	}
	return SnapshotDigest(files), nil
}

func SnapshotDigest(files map[string]File) string {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	hash := sha256.New()
	for _, name := range names {
		file := files[name]
		digest := sha256.Sum256(file.Data)
		_, _ = fmt.Fprintf(hash, "%s\x00%d\x00%x\n", name, file.Mode, digest)
	}
	return hex.EncodeToString(hash.Sum(nil))
}
