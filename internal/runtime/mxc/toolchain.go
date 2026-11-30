package mxc

import (
	"errors"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"unicode/utf8"
)

// resolveTool finds a command for a host (processcontainer) run and returns its canonical path together with the
// host directories a read-only grant must cover so the tool can start: the executable's directory and, when that
// directory is named "bin", its parent (the usual install root, for example C:\Program Files\Go).
//
// name is either an absolute path or a bare command name looked up on pathList, which must be the daemon's own
// PATH and never one taken from a repository or an agent. Relative PATH entries are ignored, so a binary dropped
// into the workspace cannot be selected by a "." entry. deny lists paths the executable and its grants must not
// overlap: writable grants such as the workspace, denied paths, protected roots and the helper's directory.
func resolveTool(name, pathList string, deny []string) (string, []string, error) {
	if name == "" || !utf8.ValidString(name) || strings.ContainsRune(name, 0) {
		return "", nil, errors.New("command name is empty or invalid")
	}
	var exe string
	switch {
	case filepath.IsAbs(name):
		exe = name
	case strings.ContainsAny(name, `/\`):
		return "", nil, errors.New("command must be an absolute path or a bare name")
	default:
		found, ok := lookTool(name, pathList)
		if !ok {
			return "", nil, errors.New("command not found on the trusted PATH")
		}
		exe = found
	}
	exe, err := canonical(exe)
	if err != nil {
		return "", nil, errors.New("command path cannot be resolved")
	}
	if info, err := os.Stat(exe); err != nil || !info.Mode().IsRegular() {
		return "", nil, errors.New("command is not a regular file")
	}
	dir := filepath.Dir(exe)
	grants := []string{dir}
	if strings.EqualFold(filepath.Base(dir), "bin") {
		grants = append(grants, filepath.Dir(dir))
	}
	for _, grant := range grants {
		if isVolumeRoot(grant) {
			return "", nil, errors.New("command is installed at a volume root, which cannot be granted")
		}
		for _, denied := range deny {
			if filepath.IsAbs(denied) && overlap(grant, filepath.Clean(denied)) {
				return "", nil, errors.New("command location overlaps a writable, denied or protected path")
			}
		}
	}
	return exe, grants, nil
}

func lookTool(name, pathList string) (string, bool) {
	names := []string{name}
	if goruntime.GOOS == "windows" && filepath.Ext(name) == "" {
		// Batch files are unsupported, so only native executables are candidates.
		names = []string{name + ".exe", name + ".com"}
	}
	for _, dir := range filepath.SplitList(pathList) {
		if !filepath.IsAbs(dir) {
			continue
		}
		for _, candidate := range names {
			path := filepath.Join(dir, candidate)
			if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
				return path, true
			}
		}
	}
	return "", false
}

func isVolumeRoot(path string) bool {
	path = filepath.Clean(path)
	return path == filepath.VolumeName(path)+string(filepath.Separator)
}

// addGrants appends grants that no existing grant already covers.
func addGrants(existing, grants []string) []string {
	for _, grant := range grants {
		covered := false
		for _, have := range existing {
			if !strings.EqualFold(have, grant) && !within(have, grant) {
				continue
			}
			covered = true
			break
		}
		if !covered {
			existing = append(existing, grant)
		}
	}
	return existing
}

// within reports whether path is inside root (or equal to it).
func within(root, path string) bool {
	if goruntime.GOOS == "windows" {
		root, path = strings.ToLower(root), strings.ToLower(path)
	}
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
