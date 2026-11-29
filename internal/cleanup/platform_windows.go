//go:build windows

package cleanup

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

func supported() bool { return true }

func openDirectory(path string, deleteAccess bool) (*os.File, string, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, "", err
	}
	access := uint32(windows.FILE_READ_ATTRIBUTES)
	if deleteAccess {
		access |= windows.DELETE
	}
	handle, err := windows.CreateFile(name, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, "", err
	}
	f := os.NewFile(uintptr(handle), path)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil ||
		info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		_ = f.Close()
		return nil, "", errors.New("cleanup target is not a plain directory")
	}
	id := fmt.Sprintf("%08x:%08x%08x:%08x%08x", info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow,
		info.CreationTime.HighDateTime, info.CreationTime.LowDateTime)
	return f, id, nil
}

func captureIdentity(path string) (string, error) {
	f, id, err := openDirectory(path, false)
	if err != nil {
		return "", err
	}
	return id, f.Close()
}

func removeIfSame(path, expected string) error {
	f, id, err := openDirectory(path, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if id != expected {
		return errors.New("cleanup target identity changed")
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	expectedInfo, err := f.Stat()
	if err != nil {
		return err
	}
	actualInfo, err := root.Stat(".")
	if err != nil || !os.SameFile(expectedInfo, actualInfo) {
		return errors.New("cleanup target changed while opening")
	}
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	names, readErr := dir.Readdirnames(-1)
	closeErr := dir.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		return err
	}
	for _, name := range names {
		if err := root.RemoveAll(name); err != nil {
			return err
		}
	}
	if err := root.Close(); err != nil {
		return err
	}
	deletion, deletionID, err := openDirectory(path, true)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = deletion.Close() }()
	deletionInfo, err := deletion.Stat()
	if err != nil || deletionID != expected || !os.SameFile(expectedInfo, deletionInfo) {
		return errors.New("cleanup target changed before removal")
	}
	deleteFile := byte(1)
	return windows.SetFileInformationByHandle(windows.Handle(deletion.Fd()), windows.FileDispositionInfo, &deleteFile, 1)
}

func lockEntry(root *os.Root, name string) (func(), error) {
	f, err := root.OpenFile(name, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	var overlapped windows.Overlapped
	if err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &overlapped); err != nil {
		_ = f.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, errBusy
		}
		return nil, err
	}
	return func() {
		_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &overlapped)
		_ = f.Close()
	}, nil
}
