package environment

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"unicode/utf8"
)

const (
	maxArchiveBytes = int64(4 << 30)
	maxEntries      = 100000
	maxEntryName    = 4096
)

// validateTar inspects an archive without extracting it.
func validateTar(r io.Reader, rootfs bool) error {
	counter := &countingReader{r: r}
	tr := tar.NewReader(counter)
	entries := make(map[string]byte)
	links := make(map[string]string)
	var total int64
	count := 0
	for ; ; count++ {
		before := counter.n
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			if counter.n-before < 1024 {
				return errors.New("missing tar end marker")
			}
			break
		}
		if err != nil {
			return fmt.Errorf("read tar: %w", err)
		}
		if count >= maxEntries {
			return errors.New("too many archive entries")
		}
		name, err := archivePath(h.Name)
		if err != nil {
			return err
		}
		if name == "." && h.Typeflag != tar.TypeDir {
			return errors.New("archive root must be a directory")
		}
		if _, exists := entries[name]; exists {
			return fmt.Errorf("duplicate archive path %q", name)
		}
		if h.Size < 0 || h.Size > maxArchiveBytes-total {
			return errors.New("archive contents exceed size limit")
		}
		total += h.Size
		switch h.Typeflag {
		case tar.TypeReg, 0:
		case tar.TypeDir:
			if h.Size != 0 {
				return errors.New("directory has data")
			}
		case tar.TypeSymlink:
			if !rootfs {
				return errors.New("dependency archive contains a symlink")
			}
			if h.Size != 0 {
				return errors.New("symlink has data")
			}
			if err := validateLink(h.Linkname); err != nil {
				return err
			}
			links[name] = h.Linkname
			if count == 0 {
				return errors.New("empty archive")
			}
		default:
			return fmt.Errorf("unsupported tar entry type %d", h.Typeflag)
		}
		entries[name] = h.Typeflag
		if _, err := io.Copy(io.Discard, tr); err != nil {
			return fmt.Errorf("read archive entry: %w", err)
		}
	}
	// A symlink or regular file must not be a parent of another archive entry.
	for name := range entries {
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if kind, ok := entries[parent]; ok && kind != tar.TypeDir {
				return fmt.Errorf("non-directory archive parent %q", parent)
			}
			if err := validateLinks(links); err != nil {
				return err
			}
		}
	}
	// Reject concatenated archives and nonzero data following the tar end marker.
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		for _, b := range buf[:n] {
			if b != 0 {
				return errors.New("nonzero data after tar end")
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
	}
	return nil
}

type countingReader struct {
	r io.Reader
	n int64
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.n += int64(n)
	return n, err
}

func archivePath(name string) (string, error) {
	if name == "" || len(name) > maxEntryName || !utf8.ValidString(name) ||
		strings.ContainsAny(name, "\\:\x00") || strings.HasPrefix(name, "/") {
		return "", errors.New("invalid archive path")
	}
	name = strings.TrimSuffix(name, "/")
	for part := range strings.SplitSeq(name, "/") {
		if part == "" || part == ".." {
			return "", errors.New("invalid archive path component")
		}
	}
	name = path.Clean(name)
	if name == ".." || strings.HasPrefix(name, "../") {
		return "", errors.New("invalid archive path")
	}
	return name, nil
}

func validateLink(target string) error {
	if target == "" || len(target) > maxEntryName || !utf8.ValidString(target) ||
		strings.ContainsAny(target, "\\:\x00") {
		return errors.New("invalid symlink target")
	}
	return nil
}

func validateLinks(links map[string]string) error {
	steps := 0
	for name, target := range links {
		var resolved []string
		if parent := path.Dir(name); !strings.HasPrefix(target, "/") && parent != "." {
			resolved = strings.Split(parent, "/")
		}
		pending := strings.Split(target, "/")
		expansions := 0
		for len(pending) > 0 {
			steps++
			if steps > maxEntries*64 {
				return errors.New("symlink resolution budget exceeded")
			}
			part := pending[0]
			pending = pending[1:]
			switch part {
			case "", ".":
				continue
			case "..":
				if len(resolved) == 0 {
					return errors.New("symlink chain escapes guest root")
				}
				resolved = resolved[:len(resolved)-1]
				continue
			}
			resolved = append(resolved, part)
			if next, ok := links[strings.Join(resolved, "/")]; ok {
				expansions++
				if expansions > 40 {
					return errors.New("symlink chain too long")
				}
				resolved = resolved[:len(resolved)-1]
				if strings.HasPrefix(next, "/") {
					resolved = nil
				}
				pending = append(strings.Split(next, "/"), pending...)
			}
		}
	}
	return nil
}
