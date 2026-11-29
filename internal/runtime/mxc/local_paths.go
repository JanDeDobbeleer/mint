package mxc

import (
	"errors"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

func inspectLocalPath(p string) error {
	if err := localPath(p, false); err != nil {
		return err
	}
	for candidate := p; ; candidate = filepath.Dir(candidate) {
		resolved, err := filepath.EvalSymlinks(candidate)
		if err == nil {
			return localPath(resolved, false)
		}
		if !os.IsNotExist(err) || filepath.Dir(candidate) == candidate {
			return errors.New("cannot resolve path")
		}
	}
}

func rejectWindowsRemoteSyntax(s string) error {
	lower := strings.ToLower(strings.ReplaceAll(s, "/", `\`))
	if strings.Contains(lower, `\\`) || strings.Contains(lower, `\??\`) ||
		strings.Contains(lower, `\device\`) || strings.Contains(lower, `\global??\`) ||
		strings.Contains(lower, `\dosdevices\`) || strings.Contains(lower, `\globalroot\`) {
		return errors.New("UNC and device paths are unsupported")
	}
	return nil
}

func validateEnvironmentPaths(env map[string]string, backend string) error {
	for _, value := range env {
		if err := rejectWindowsRemoteSyntax(value); err != nil {
			return &Failure{"unsafe environment path: " + err.Error()}
		}
		if runtime.GOOS == "windows" {
			if backend == "wslc" {
				for i := 0; i+2 < len(value); i++ {
					if (i == 0 || strings.ContainsRune(";=, \t", rune(value[i-1]))) &&
						((value[i] >= 'A' && value[i] <= 'Z') || (value[i] >= 'a' && value[i] <= 'z')) &&
						value[i+1] == ':' && (value[i+2] == '\\' || value[i+2] == '/') {
						return &Failure{"Windows paths are unsupported in WSLC environment"}
					}
				}
				for _, part := range strings.FieldsFunc(value, func(r rune) bool {
					return r == ':' || r == ';' || r == '=' || r == ',' || r == ' ' || r == '\t'
				}) {
					if err := guestPath(part); err != nil {
						return &Failure{"unsafe environment path: " + err.Error()}
					}
				}
				continue
			}
			// Check drive references even when embedded in an option or path list.
			for i := 0; i+1 < len(value); i++ {
				c := value[i]
				if ((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')) &&
					value[i+1] == ':' {
					if i+2 == len(value) || (value[i+2] != '\\' && value[i+2] != '/') {
						return &Failure{"unsafe drive-relative environment path"}
					}
					end := i + 3
					for end < len(value) && !strings.ContainsRune(";=,\t", rune(value[end])) {
						end++
					}
					if err := inspectLocalPath(value[i:end]); err != nil {
						return &Failure{"unsafe environment path: " + err.Error()}
					}
					i = end - 1
				}
			}
		} else if backend != "wslc" {
			parts := strings.FieldsFunc(value, func(r rune) bool {
				return r == ':' || r == ';' || r == '=' || r == ',' || r == '\t'
			})
			for _, p := range append([]string(nil), parts...) {
				parts = append(parts, strings.Fields(p)...)
			}
			for _, part := range parts {
				if filepath.IsAbs(part) {
					if err := inspectLocalPath(part); err != nil {
						return &Failure{"unsafe environment path: " + err.Error()}
					}
				}
			}
		}
	}
	return nil
}

func networkFilesystem(kind string) bool {
	kind = strings.ToLower(kind)
	return strings.HasPrefix(kind, "fuse") || strings.HasPrefix(kind, "nfs") ||
		strings.HasPrefix(kind, "smb") || strings.HasPrefix(kind, "cifs") ||
		strings.HasPrefix(kind, "davfs") || strings.HasPrefix(kind, "9p") ||
		strings.HasPrefix(kind, "ceph") || strings.HasPrefix(kind, "gluster") ||
		strings.HasPrefix(kind, "afs") || strings.HasPrefix(kind, "lustre") ||
		strings.HasPrefix(kind, "coda") || strings.HasPrefix(kind, "sshfs")
}

func mountOverlaps(mount, target string, descendants bool) bool {
	mount, target = path.Clean(mount), path.Clean(target)
	within := func(parent, child string) bool {
		return parent == "/" || child == parent || strings.HasPrefix(child, parent+"/")
	}
	return within(mount, target) || (descendants && within(target, mount))
}

func mountinfoLocal(data, target string, descendants bool) error {
	for line := range strings.SplitSeq(strings.TrimSpace(data), "\n") {
		parts := strings.SplitN(line, " - ", 2)
		if len(parts) != 2 {
			return errors.New("invalid mount table")
		}
		left, right := strings.Fields(parts[0]), strings.Fields(parts[1])
		if len(left) < 5 || len(right) < 1 {
			return errors.New("invalid mount table")
		}
		mount := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`).Replace(left[4])
		if networkFilesystem(right[0]) && mountOverlaps(mount, target, descendants) {
			return errors.New("path overlaps a network-backed filesystem")
		}
	}
	return nil
}
