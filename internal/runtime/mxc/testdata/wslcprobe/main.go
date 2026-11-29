//go:build linux

package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func main() {
	if len(os.Args) == 3 && os.Args[1] == "child" {
		for {
			_ = os.WriteFile(os.Args[2], []byte(strconv.FormatInt(time.Now().UnixNano(), 10)), 0600)
			time.Sleep(100 * time.Millisecond)
		}
	}
	if len(os.Args) == 3 && os.Args[1] == "hold" {
		cmd := exec.Command(os.Args[0], "child", os.Args[2])
		if err := cmd.Start(); err != nil {
			panic(err)
		}
		time.Sleep(2 * time.Minute)
		return
	}
	if len(os.Args) != 5 {
		panic("expected work directory, read-only directory, secret path, and host port")
	}
	work, readonly, secret, port := os.Args[1], os.Args[2], os.Args[3], os.Args[4]
	must := func(ok bool, message string) {
		if !ok {
			fmt.Fprintln(os.Stderr, message)
			os.Exit(1)
		}
	}
	data, err := os.ReadFile(readonly + "/marker")
	must(err == nil && string(data) == "readonly", "cannot read staged grant")
	err = os.WriteFile(readonly+"/write", []byte("no"), 0600)
	must(err != nil, "read-only mount is writable")
	err = os.WriteFile(work+"/written", []byte("ok"), 0600)
	must(err == nil, "writable grant is not writable")
	_, err = os.ReadFile(secret)
	must(err != nil, "ungranted host path is readable")

	for _, address := range []string{
		net.JoinHostPort("127.0.0.1", port),
		net.JoinHostPort("::1", port),
		"1.1.1.1:443",
		"[2606:4700:4700::1111]:443",
	} {
		conn, err := net.DialTimeout("tcp", address, 2*time.Second)
		if err == nil {
			_ = conn.Close()
			must(false, "TCP connection succeeded: "+address)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err = (&net.Resolver{PreferGo: true}).LookupHost(ctx, "mint-offline-test.invalid")
	must(err != nil, "DNS unexpectedly resolved")

	for _, address := range []string{"1.1.1.1:53", "[2606:4700:4700::1111]:53"} {
		conn, err := net.DialTimeout("udp", address, time.Second)
		if err == nil {
			_ = conn.SetDeadline(time.Now().Add(time.Second))
			_, err = conn.Write([]byte{0})
			_ = conn.Close()
			must(err != nil, "UDP packet was accepted: "+address)
		}
	}
	for _, name := range []string{
		"/dev/vsock", "/dev/hvsock", "/dev/kvm", "/dev/mem", "/dev/net/tun",
		"/run/WSL", "/mnt/wslg", "/proc/sys/fs/binfmt_misc/WSLInterop",
	} {
		_, err := os.Stat(name)
		must(os.IsNotExist(err), "host IPC/device exposure: "+name)
	}
	fd, err := syscall.Socket(40, syscall.SOCK_STREAM, 0)
	if err == nil {
		_ = syscall.Close(fd)
		must(false, "AF_VSOCK socket available")
	}
	selfNetwork, selfErr := os.Readlink("/proc/self/ns/net")
	initNetwork, initErr := os.Readlink("/proc/1/ns/net")
	must(selfErr == nil && initErr == nil && selfNetwork == initNetwork, "foreign network namespace visible")
	status, err := os.ReadFile("/proc/self/status")
	must(err == nil, "cannot inspect Linux confinement")
	caps := make(map[string]uint64)
	noNewPrivs := false
	for _, line := range strings.Split(string(status), "\n") {
		key, value, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		switch key {
		case "CapEff", "CapPrm", "CapBnd":
			caps[key], err = strconv.ParseUint(strings.TrimSpace(value), 16, 64)
			must(err == nil, "invalid Linux capability set")
		case "NoNewPrivs":
			noNewPrivs = strings.TrimSpace(value) == "1"
		}
	}
	effective, effOK := caps["CapEff"]
	permitted, prmOK := caps["CapPrm"]
	bounding, bndOK := caps["CapBnd"]
	fmt.Fprintf(os.Stderr, "uid=%d CapEff=%x CapPrm=%x CapBnd=%x NoNewPrivs=%t\n",
		os.Getuid(), effective, permitted, bounding, noNewPrivs)
	must(effOK && prmOK && bndOK && effective == 0 && permitted == 0 && (bounding == 0 || noNewPrivs),
		"workload can acquire Linux capabilities")
	fmt.Println("offline filesystem, sockets, DNS, IPC and capabilities denied")
}
