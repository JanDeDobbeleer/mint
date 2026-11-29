//go:build !windows && !linux && !darwin

package mxc

import "errors"

func localPath(string, bool) error {
	return errors.New("filesystem locality cannot be verified on this platform")
}

func guestPath(string) error { return nil }
