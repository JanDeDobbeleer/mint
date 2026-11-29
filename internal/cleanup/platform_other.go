//go:build !windows

package cleanup

import (
	"errors"
	"os"
)

func supported() bool { return false }
func captureIdentity(string) (string, error) {
	return "", errors.New("cleanup platform is unsupported")
}
func removeIfSame(string, string) error { return errors.New("cleanup platform is unsupported") }
func lockEntry(*os.Root, string) (func(), error) {
	return nil, errors.New("cleanup platform is unsupported")
}
