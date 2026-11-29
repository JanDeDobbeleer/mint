package mxc

import (
	"errors"
	"os"
	"path/filepath"
)

func localPath(p string, descendants bool) error {
	if err := rejectWindowsRemoteSyntax(p); err != nil {
		return err
	}

	if !filepath.IsAbs(p) {
		return errors.New("path must be absolute")
	}
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return errors.New("cannot inspect mounted filesystems")
	}
	return mountinfoLocal(string(data), p, descendants)
}

func guestPath(string) error { return nil }
