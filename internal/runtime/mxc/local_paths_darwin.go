package mxc

import (
	"errors"
	"path/filepath"
	"syscall"
)

func localPath(p string, descendants bool) error {
	if err := rejectWindowsRemoteSyntax(p); err != nil {
		return err
	}
	if !filepath.IsAbs(p) {
		return errors.New("path must be absolute")
	}
	n, err := syscall.Getfsstat(nil, 2)
	if err != nil || n <= 0 {
		return errors.New("cannot inspect mounted filesystems")
	}
	mounts := make([]syscall.Statfs_t, n+16)
	n, err = syscall.Getfsstat(mounts, 2)
	if err != nil || n > len(mounts) {
		return errors.New("cannot inspect mounted filesystems")
	}
	for _, m := range mounts[:n] {
		kind := darwinString(m.Fstypename[:])
		mount := darwinString(m.Mntonname[:])
		if (m.Flags&0x1000 == 0 || networkFilesystem(kind)) && mountOverlaps(mount, p, descendants) {
			return errors.New("path overlaps a network-backed filesystem")
		}
	}
	return nil
}

func darwinString(chars []int8) string {
	b := make([]byte, 0, len(chars))
	for _, c := range chars {
		if c == 0 {
			break
		}

		b = append(b, byte(c))
	}
	return string(b)
}

func guestPath(string) error { return nil }
