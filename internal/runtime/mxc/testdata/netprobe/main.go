package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

type result struct {
	Mode  string   `json:"mode"`
	OK    bool     `json:"ok"`
	Value []string `json:"value,omitempty"`
	Error string   `json:"error,omitempty"`
}

func main() {
	if len(os.Args) != 3 {
		os.Exit(2)
	}
	mode, target := os.Args[1], os.Args[2]
	out := result{Mode: mode}
	if mode == "dns-explicit" || mode == "dns-api-default" {
		name, server, hasServer := strings.Cut(target, "@")
		ip := net.ParseIP(server).To4()
		if mode == "dns-explicit" && (!hasServer || ip == nil) {
			out.Error = "invalid DNS target"
		} else {
			name16, err := syscall.UTF16PtrFromString(name)
			if err != nil {
				out.Error = err.Error()
			} else {
				servers := struct {
					Count uint32
					IP    uint32
				}{}
				var extra uintptr
				if mode == "dns-explicit" {
					servers.Count = 1
					servers.IP = binary.LittleEndian.Uint32(ip)
					extra = uintptr(unsafe.Pointer(&servers))
				}
				var records uintptr
				query := syscall.NewLazyDLL("dnsapi.dll").NewProc("DnsQuery_W")
				status, _, _ := query.Call(uintptr(unsafe.Pointer(name16)), 1, 8,
					extra, uintptr(unsafe.Pointer(&records)), 0)
				if records != 0 {
					syscall.NewLazyDLL("dnsapi.dll").NewProc("DnsRecordListFree").Call(records, 1)
				}
				out.OK = status == 0
				if status != 0 {
					out.Error = fmt.Sprintf("DnsQuery_W status=%d", status)
				}
			}
		}
	} else if mode == "dns-system" || mode == "dns-go" || mode == "dns-udp4" || mode == "dns-tcp4" {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		resolver := &net.Resolver{PreferGo: mode == "dns-go"}
		if mode == "dns-udp4" || mode == "dns-tcp4" {
			resolver.PreferGo = true
			transport := strings.TrimPrefix(mode, "dns-")
			resolver.Dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, transport, "1.1.1.1:53")
			}
		}
		addrs, err := resolver.LookupHost(ctx, target)
		out.OK = err == nil && len(addrs) > 0
		out.Value = addrs
		if err != nil {
			out.Error = err.Error()
		}
	} else {
		conn, err := net.DialTimeout(mode, target, 3*time.Second)
		if err == nil {
			if mode == "udp4" || mode == "udp6" {
				_ = conn.SetDeadline(time.Now().Add(time.Second))
				_, err = conn.Write([]byte("mint-offline-probe"))
			}
			_ = conn.Close()
		}
		out.OK = err == nil
		if err != nil {
			out.Error = err.Error()
		}
	}
	if err := json.NewEncoder(os.Stdout).Encode(out); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
}
