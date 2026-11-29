package mxc

import (
	"errors"
	"io/fs"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

var getDriveType = func(root string) uint32 {
	ptr, err := syscall.UTF16PtrFromString(root)
	if err != nil {
		return 0
	}
	n, _, _ := syscall.NewLazyDLL("kernel32.dll").NewProc("GetDriveTypeW").Call(uintptr(unsafe.Pointer(ptr)))
	return uint32(n)
}

func localPath(p string, descendants bool) error {
	if err := rejectWindowsRemoteSyntax(p); err != nil {
		return err
	}

	p = strings.ReplaceAll(p, "/", `\`)
	volume := filepath.VolumeName(p)
	if len(volume) != 2 || volume[1] != ':' || len(p) < 3 || p[2] != '\\' {
		return errors.New("path must use a local drive")
	}
	for component := range strings.SplitSeq(p[3:], `\`) {
		if strings.Contains(component, ":") {
			return errors.New("device and alternate stream paths are unsupported")
		}
		name := strings.ToUpper(strings.TrimRight(strings.SplitN(component, ".", 2)[0], " "))
		if name == "CON" || name == "PRN" || name == "AUX" || name == "NUL" ||
			name == "CONIN$" || name == "CONOUT$" ||
			(len(name) == 4 && (strings.HasPrefix(name, "COM") || strings.HasPrefix(name, "LPT")) && name[3] >= '1' && name[3] <= '9') {
			return errors.New("device paths are unsupported")
		}
	}
	switch getDriveType(volume + `\`) {
	case 2, 3, 5, 6: // removable, fixed, optical, RAM disk
		if descendants {
			return filepath.WalkDir(p, func(_ string, entry fs.DirEntry, err error) error {
				if err != nil {
					return errors.New("cannot inspect filesystem tree")
				}
				info, err := entry.Info()
				if err != nil {
					return errors.New("cannot inspect filesystem tree")
				}
				data, ok := info.Sys().(*syscall.Win32FileAttributeData)
				if !ok || data.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
					return errors.New("filesystem tree contains a reparse point")
				}
				return nil
			})
		}
		return nil
	default:
		return errors.New("drive is remote or unavailable")
	}
}

func guestPath(p string) error {
	for part := range strings.SplitSeq(p, "/") {
		if part == "." || part == ".." {
			return errors.New("guest path traversal is unsupported")
		}
	}
	p = path.Clean(filepath.ToSlash(p))
	if !strings.HasPrefix(p, "/mnt/") {
		return nil
	}
	p = strings.TrimPrefix(p, "/mnt/")
	if len(p) >= 1 && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) &&
		(len(p) == 1 || p[1] == '/') {
		return localPath(string(p[0])+`:\`, false)
	}
	return nil
}
