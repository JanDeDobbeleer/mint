//go:build linux

package main

import (
	"fmt"
	"io"
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

type capHeader struct {
	version uint32
	pid     int32
}

type capData struct {
	effective   uint32
	permitted   uint32
	inheritable uint32
}

func main() {
	if len(os.Args) < 2 || len(os.Args[1]) == 0 || os.Args[1][0] != '/' {
		fmt.Fprintln(os.Stderr, "expected an absolute guest executable")
		os.Exit(125)
	}
	runtime.LockOSThread()
	fail := func(op string, err syscall.Errno) {
		if err != 0 {
			fmt.Fprintln(os.Stderr, op, err)
			os.Exit(125)
		}
	}
	_, _, err := syscall.RawSyscall6(syscall.SYS_PRCTL, 38, 1, 0, 0, 0, 0)
	fail("set no-new-privileges:", err)
	for cap := uintptr(0); cap < 64; cap++ {
		_, _, err = syscall.RawSyscall6(syscall.SYS_PRCTL, 24, cap, 0, 0, 0, 0)
		if err == syscall.EINVAL {
			break
		}
		fail("drop capability bounding set:", err)
	}
	_, _, err = syscall.RawSyscall6(syscall.SYS_PRCTL, 47, 4, 0, 0, 0, 0)
	fail("clear ambient capabilities:", err)
	hdr := capHeader{version: 0x20080522}
	var data [2]capData
	_, _, err = syscall.RawSyscall(syscall.SYS_CAPSET, uintptr(unsafe.Pointer(&hdr)), uintptr(unsafe.Pointer(&data[0])), 0)
	fail("drop process capabilities:", err)
	var start [1]byte
	if _, err := io.ReadFull(os.Stdin, start[:]); err != nil || start[0] != 0xa5 {
		fmt.Fprintln(os.Stderr, "owner disconnected before workload start")
		os.Exit(125)
	}
	if err := syscall.Exec(os.Args[1], os.Args[1:], os.Environ()); err != nil {
		fmt.Fprintln(os.Stderr, "execute workload:", err)
		os.Exit(125)
	}
}
