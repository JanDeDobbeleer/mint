// Command image-builder reproduces the certified WSLC rootfs without extracting archives.
package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	alpineHash = "3f1bd6811370264cc363bb991ff15ac67621b239ea6e25ff2eb22af3d0641473"
	goHash     = "3392582988a273a87ab5043ee1b2c9c17a2c3c00580bf9326c47a2e0aaaeac92"
	imageHash  = "a3c18d2887d3d692d8b5fadedc543d6784e3e1dd722f2805a0ef7d9ea4443636"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	alpine := flag.String("alpine", "", "verified Alpine minirootfs tar.gz")
	goTar := flag.String("go-tar", "", "verified Linux ARM64 Go tar.gz")
	goExe := flag.String("go-exe", "", "trusted Windows ARM64 Go compiler")
	initSource := flag.String("init-source", "", "guest launcher source")
	scratch := flag.String("scratch", "", "private build directory")
	output := flag.String("output", "", "new rootfs tar")
	flag.Parse()
	for _, value := range []string{*alpine, *goTar, *goExe, *initSource, *scratch, *output} {
		if !filepath.IsAbs(value) {
			return errors.New("all paths must be absolute")
		}
	}
	for name, expected := range map[string]string{*alpine: alpineHash, *goTar: goHash} {
		sum, err := hashFile(name)
		if err != nil || sum != expected {
			return fmt.Errorf("source archive SHA-256 mismatch: %s", name)
		}
	}
	init := filepath.Join(*scratch, "guest-init")
	command := exec.Command(*goExe, "build", "-trimpath", "-buildvcs=false", "-ldflags=-buildid=", "-o", init, *initSource)
	command.Env = []string{
		"SystemRoot=" + os.Getenv("SystemRoot"), "GOENV=off", "GO111MODULE=off",
		"GOTOOLCHAIN=local", "GOPROXY=off", "GOSUMDB=off", "GOOS=linux", "GOARCH=arm64",
		"CGO_ENABLED=0", "GOCACHE=" + filepath.Join(*scratch, "cache"), "GOTMPDIR=" + filepath.Join(*scratch, "tmp"),
		"TEMP=" + filepath.Join(*scratch, "tmp"), "TMP=" + filepath.Join(*scratch, "tmp"),
	}
	command.Stdout, command.Stderr = os.Stdout, os.Stderr
	if err := command.Run(); err != nil {
		return fmt.Errorf("build guest launcher: %w", err)
	}
	file, err := os.OpenFile(*output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		_ = file.Close()
		if !ok {
			_ = os.Remove(*output)
		}
	}()
	writer := &canonicalTar{out: file}
	if err := writer.archive(*alpine, false); err != nil {
		return err
	}
	if err := writer.archive(*goTar, true); err != nil {
		return err
	}
	dir := &tar.Header{Name: "usr/local/libexec", Mode: 0755, Typeflag: tar.TypeDir}
	if err := writer.entry(dir, nil); err != nil {
		return err
	}
	initFile, err := os.Open(init)
	if err != nil {
		return err
	}
	info, err := initFile.Stat()
	if err != nil {
		_ = initFile.Close()
		return err
	}
	header := &tar.Header{Name: "usr/local/libexec/mint-offline-init", Mode: 0755, Uname: "root", Gname: "root", Size: info.Size(), Typeflag: tar.TypeReg}
	err = writer.entry(header, initFile)
	closeErr := initFile.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := writer.finish(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	actual, err := hashFile(*output)
	if err != nil || actual != imageHash {
		return fmt.Errorf("built image SHA-256 mismatch: %s", actual)
	}
	ok = true
	fmt.Printf("Built %s\nSHA-256: %s\n", *output, actual)
	return nil
}

func hashFile(name string) (string, error) {
	file, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}

type canonicalTar struct {
	out    io.Writer
	offset int64
}

func (w *canonicalTar) write(data []byte) error {
	n, err := w.out.Write(data)
	w.offset += int64(n)
	if err == nil && n != len(data) {
		return io.ErrShortWrite
	}
	return err
}

func (w *canonicalTar) archive(name string, goTree bool) error {
	file, err := os.Open(name)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	gz, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	defer func() { _ = gz.Close() }()
	reader := tar.NewReader(gz)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		name := header.Name
		if strings.HasPrefix(name, "/") || path.Clean(name) == ".." || strings.HasPrefix(path.Clean(name), "../") || strings.Contains("/"+name+"/", "/../") {
			return fmt.Errorf("unsafe archive member: %s", name)
		}
		if goTree {
			if name != "go" && !strings.HasPrefix(name, "go/") {
				return fmt.Errorf("unexpected Go archive member: %s", name)
			}
			header.Name = "usr/local/" + name
			if header.Typeflag == tar.TypeLink {
				if !strings.HasPrefix(header.Linkname, "go/") {
					return errors.New("unexpected Go hard link")
				}
				header.Linkname = "usr/local/" + header.Linkname
			}
		}
		if err := w.entry(header, reader); err != nil {
			return fmt.Errorf("archive member %s: %w", name, err)
		}
	}
}

func (w *canonicalTar) entry(h *tar.Header, data io.Reader) error {
	if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeDir && h.Typeflag != tar.TypeSymlink && h.Typeflag != tar.TypeLink {
		return errors.New("unsupported tar entry type")
	}
	if h.Typeflag == tar.TypeDir {
		h.Name = strings.TrimSuffix(h.Name, "/") + "/"
	}
	pax := make(map[string]string)
	for key, value := range h.PAXRecords {
		if key != "path" {
			return fmt.Errorf("unsupported PAX field: %s", key)
		}
		pax[key] = value
	}
	for _, field := range []struct {
		key, value string
		length     int
	}{{"path", h.Name, 100}, {"linkpath", h.Linkname, 100}, {"uname", h.Uname, 32}, {"gname", h.Gname, 32}} {
		if _, exists := pax[field.key]; !exists && (len([]rune(field.value)) > field.length || !ascii(field.value)) {
			pax[field.key] = field.value
		}
	}
	if len(pax) > 0 {
		var records []byte
		for _, key := range []string{"path", "linkpath", "uname", "gname"} {
			value, exists := pax[key]
			if !exists {
				continue
			}
			size := len(key) + len(value) + 3
			length := size + 1
			for size+len(strconv.Itoa(length)) != length {
				length = size + len(strconv.Itoa(length))
			}
			records = append(records, []byte(fmt.Sprintf("%d %s=%s\n", length, key, value))...)
		}
		paxHeader := &tar.Header{Name: "././@PaxHeader", Size: int64(len(records)), Typeflag: tar.TypeXHeader}
		if err := w.header(paxHeader); err != nil {
			return err
		}
		if err := w.write(records); err != nil {
			return err
		}
		if err := w.padBlock(int64(len(records))); err != nil {
			return err
		}
	}
	if err := w.header(h); err != nil {
		return err
	}
	if h.Typeflag != tar.TypeReg {
		return nil
	}
	n, err := io.CopyN(w.out, data, h.Size)
	w.offset += n
	if err != nil {
		return err
	}
	return w.padBlock(h.Size)
}

func ascii(s string) bool {
	for _, r := range s {
		if r > 127 {
			return false
		}
	}
	return utf8.ValidString(s)
}

func (w *canonicalTar) header(h *tar.Header) error {
	var block [512]byte
	putString := func(offset, size int, value string) {
		var bytes []byte
		for _, r := range value {
			if r > 127 {
				r = '?'
			}
			bytes = append(bytes, byte(r))
		}
		copy(block[offset:offset+size], bytes)
	}
	putNumber := func(offset, size int, value int64) error {
		if value < 0 {
			return errors.New("negative tar number")
		}
		str := fmt.Sprintf("%0*o", size-1, value)
		if len(str) != size-1 {
			return errors.New("tar number overflow")
		}
		copy(block[offset:offset+size-1], str)
		return nil
	}
	putString(0, 100, h.Name)
	mtime := int64(0)
	if !h.ModTime.IsZero() {
		mtime = h.ModTime.Unix()
	}
	for _, field := range []struct {
		offset, size int
		value        int64
	}{{100, 8, h.Mode & 07777}, {108, 8, int64(h.Uid)}, {116, 8, int64(h.Gid)}, {124, 12, h.Size}, {136, 12, mtime}} {
		if err := putNumber(field.offset, field.size, field.value); err != nil {
			return err
		}
	}
	for i := 148; i < 156; i++ {
		block[i] = ' '
	}
	block[156] = h.Typeflag
	putString(157, 100, h.Linkname)
	copy(block[257:265], []byte("ustar\x0000"))
	putString(265, 32, h.Uname)
	putString(297, 32, h.Gname)
	sum := 0
	for _, b := range block {
		sum += int(b)
	}
	copy(block[148:155], fmt.Sprintf("%06o\x00", sum))
	return w.write(block[:])
}

func (w *canonicalTar) padBlock(size int64) error {
	return w.write(make([]byte, (512-size%512)%512))
}

func (w *canonicalTar) finish() error {
	if err := w.write(make([]byte, 1024)); err != nil {
		return err
	}
	return w.write(make([]byte, (10240-w.offset%10240)%10240))
}
