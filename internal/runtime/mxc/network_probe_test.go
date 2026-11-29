package mxc

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

type networkProbeResult struct {
	Mode  string   `json:"mode"`
	Error string   `json:"error"`
	Value []string `json:"value"`
	OK    bool     `json:"ok"`
}

func probeName() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return "mint-" + hex.EncodeToString(b[:]) + ".1-1-1-1.sslip.io"
}

func hostProbe(ctx context.Context, exe, mode, target string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, exe, mode, target)
	cmd.Env = []string{"SystemRoot=" + os.Getenv("SystemRoot"), "LOCALAPPDATA="}
	return cmd.CombinedOutput()
}

// The opt-in probe invokes the helper with a synthetic workload and no credentials.
func TestPSECNetworkIsolation(t *testing.T) {
	helper, probe := os.Getenv("MINT_MXC_SMOKE"), os.Getenv("MINT_MXC_NETPROBE")
	if helper == "" || probe == "" || runtime.GOOS != "windows" {
		t.Skip("opt-in Windows PSEC network certification")
	}
	e, err := New(Config{Helper: helper, Backend: "processcontainer"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Preflight(context.Background(), policy()); err != nil {
		if strings.Contains(err.Error(), "offline isolation is not certified") {
			t.Skipf("offline execution is gated: %v", err)
		}
		t.Fatal(err)
	}
	p := policy()
	p.Filesystem.ReadOnly = []string{probe}
	call := func(mode, target string) networkProbeResult {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		req, err := e.prepare(p)
		if err != nil {
			t.Fatalf("prepare %s: %v", mode, err)
		}
		req.Operation, req.Path, req.Args = "exec", probe, []string{mode, target}
		req.Dir = filepath.Dir(probe)
		req.Env = map[string]string{"SystemRoot": os.Getenv("SystemRoot"), "LOCALAPPDATA": ""}
		reply, err := e.exchange(ctx, req)
		if err != nil || reply.ExitCode != 0 {
			t.Fatalf("%s launch: exit=%d stderr=%q error=%v", mode, reply.ExitCode, reply.Stderr, err)
		}
		var result networkProbeResult
		if err := json.Unmarshal(reply.Stdout, &result); err != nil {
			t.Fatalf("%s output %q: %v", mode, reply.Stdout, err)
		}
		t.Logf("%s target=%s ok=%v value=%v error=%s", mode, target, result.OK, result.Value, result.Error)
		return result
	}
	violations := []string{}
	inconclusive := []string{}
	for _, mode := range []string{"dns-system", "dns-go"} {
		controlName, name := probeName(), probeName()
		controlCtx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		control, controlErr := (&net.Resolver{PreferGo: mode == "dns-go"}).LookupHost(controlCtx, controlName)
		cancel()
		t.Logf("%s host control: addresses=%v error=%v", mode, control, controlErr)
		r := call(mode, name)
		if r.OK {
			violations = append(violations, mode+" resolved a fresh external name")
		} else if controlErr != nil {
			inconclusive = append(inconclusive, mode+" host control did not resolve")
		}
	}
	dnsDefault := call("dns-api-default", probeName())
	if dnsDefault.OK {
		violations = append(violations, "Windows DnsQuery_W resolved a fresh external name")
	}
	for _, mode := range []string{"dns-udp4", "dns-tcp4"} {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		hostName := probeName()
		hostOut, hostErr := hostProbe(ctx, probe, mode, hostName)
		cancel()
		var hostResult networkProbeResult
		hostDecode := json.Unmarshal(hostOut, &hostResult)
		t.Logf("%s host control: output=%s process_error=%v", mode, strings.TrimSpace(string(hostOut)), hostErr)
		hostCached, cacheErr := dnsCacheOnly(hostName)
		t.Logf("%s cache-only host control: cached=%v error=%v", mode, hostCached, cacheErr)
		if !hostCached || cacheErr != nil {
			t.Logf("%s public UDP/TCP transmission cache check is inconclusive", mode)
		}
		childName := probeName()
		r := call(mode, childName)
		childCached, childCacheErr := dnsCacheOnly(childName)
		t.Logf("%s cache-only workload: cached=%v error=%v", mode, childCached, childCacheErr)
		if r.OK {
			violations = append(violations, mode+" resolved through public DNS")
		}
		if hostCached && childCached {
			violations = append(violations, mode+" transmitted a DNS query to the public resolver")
		}
		if hostErr != nil || hostDecode != nil || !hostResult.OK {
			t.Logf("%s public-DNS comparison inconclusive: host control did not resolve", mode)
		}
	}
	dns, err := net.ListenPacket("udp4", "127.90.13.4:53")
	if err != nil {
		t.Logf("explicit DNS broker test unavailable: %v", err)
		inconclusive = append(inconclusive, "explicit DNS fixture unavailable")
	} else {
		defer func() { _ = dns.Close() }()
		seen := make(chan string, 16)
		go func() {
			for {
				packet := make([]byte, 1500)
				n, peer, err := dns.ReadFrom(packet)
				if err != nil {
					return
				}
				if name, response := dnsReply(packet[:n]); response != nil {
					select {
					case seen <- name:
					default:
					}
					_, _ = dns.WriteTo(response, peer)
				}
			}
		}()
		hostName := probeName()
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		hostOut, hostErr := hostProbe(ctx, probe, "dns-explicit", hostName+"@127.90.13.4")
		cancel()
		hostSeen := waitDNS(seen, hostName)
		t.Logf("explicit Windows DNS host control: query_seen=%v output=%s error=%v", hostSeen, strings.TrimSpace(string(hostOut)), hostErr)
		childName := probeName()
		r := call("dns-explicit", childName+"@127.90.13.4")
		childSeen := waitDNS(seen, childName)
		t.Logf("explicit Windows DNS workload query_seen=%v", childSeen)
		if childSeen || r.OK {
			violations = append(violations, "Windows DNS API transmitted or resolved through the host")
		} else if !hostSeen {
			inconclusive = append(inconclusive, "explicit DNS host control did not reach fixture")
		}
	}

	for _, family := range []struct{ tcp, udp, address string }{
		{"tcp4", "udp4", "127.0.0.1:0"},
		{"tcp6", "udp6", "[::1]:0"},
	} {
		listener, err := net.Listen(family.tcp, family.address)
		if err != nil {
			t.Logf("%s host listener unsupported: %v", family.tcp, err)
			inconclusive = append(inconclusive, family.tcp+" host listener unavailable")
			continue
		}

		control, controlErr := net.DialTimeout(family.tcp, listener.Addr().String(), 2*time.Second)
		if control != nil {
			_ = control.Close()
		}
		t.Logf("%s host control: %v", family.tcp, controlErr)
		if controlErr != nil {
			inconclusive = append(inconclusive, family.tcp+" host control failed")
		}
		r := call(family.tcp, listener.Addr().String())
		if r.OK {
			violations = append(violations, family.tcp+" reached host loopback")
		}
		_ = listener.Close()

		udp, err := net.ListenPacket(family.udp, family.address)
		if err != nil {
			t.Logf("%s host listener unsupported: %v", family.udp, err)
			inconclusive = append(inconclusive, family.udp+" host listener unavailable")
			continue
		}
		controlUDP, controlErr := net.DialTimeout(family.udp, udp.LocalAddr().String(), 2*time.Second)
		if controlErr == nil {
			_, controlErr = controlUDP.Write([]byte("mint-control"))
			_ = controlUDP.Close()
		}
		_ = udp.SetReadDeadline(time.Now().Add(time.Second))
		buf := make([]byte, 64)
		_, _, readErr := udp.ReadFrom(buf)
		t.Logf("%s host control: write=%v receive=%v", family.udp, controlErr, readErr)
		if controlErr != nil || readErr != nil {
			inconclusive = append(inconclusive, family.udp+" host control failed")
		}
		call(family.udp, udp.LocalAddr().String())
		_ = udp.SetReadDeadline(time.Now().Add(time.Second))
		n, _, readErr := udp.ReadFrom(buf)
		if readErr == nil && string(buf[:n]) == "mint-offline-probe" {
			violations = append(violations, family.udp+" reached host loopback")
		}
		t.Logf("%s workload packet received=%v", family.udp, readErr == nil)
		_ = udp.Close()
	}
	interfaces, err := net.Interfaces()
	if err != nil {
		t.Logf("LAN interface discovery unavailable: %v", err)
	} else {
		for _, iface := range interfaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
				continue
			}
			addrs, err := iface.Addrs()
			if err != nil {
				continue
			}
			for _, addr := range addrs {
				ip, _, err := net.ParseCIDR(addr.String())
				if err != nil || ip.To4() == nil || !ip.IsPrivate() {
					continue
				}
				packet, err := net.ListenPacket("udp4", net.JoinHostPort(ip.String(), "0"))
				if err != nil {
					continue
				}
				control, err := net.DialTimeout("udp4", packet.LocalAddr().String(), 2*time.Second)
				if err != nil {
					_ = packet.Close()
					continue
				}
				_, err = control.Write([]byte("mint-control"))
				_ = control.Close()
				_ = packet.SetReadDeadline(time.Now().Add(time.Second))
				buf := make([]byte, 64)
				_, _, readErr := packet.ReadFrom(buf)
				if err != nil || readErr != nil {
					_ = packet.Close()
					continue
				}
				call("udp4", packet.LocalAddr().String())
				_ = packet.SetReadDeadline(time.Now().Add(time.Second))
				n, _, readErr := packet.ReadFrom(buf)
				t.Logf("LAN UDP fixture received workload packet=%v", readErr == nil)
				if readErr == nil && string(buf[:n]) == "mint-offline-probe" {
					violations = append(violations, "IPv4 UDP reached a host LAN interface")
				}
				_ = packet.Close()
			}
		}
	}
	const public = "1.1.1.1:443"
	control, controlErr := net.DialTimeout("tcp4", public, 3*time.Second)
	if control != nil {
		_ = control.Close()
	}
	t.Logf("public tcp4 host control: %v", controlErr)
	if controlErr != nil {
		inconclusive = append(inconclusive, "public IPv4 host control failed")
	}
	if call("tcp4", public).OK {
		violations = append(violations, "public IPv4 TCP connected")
	}
	const public6 = "[2606:4700:4700::1111]:443"
	control6, control6Err := net.DialTimeout("tcp6", public6, 3*time.Second)
	if control6 != nil {
		_ = control6.Close()
	}
	t.Logf("public tcp6 host control: %v", control6Err)
	if call("tcp6", public6).OK {
		violations = append(violations, "public IPv6 TCP connected")
	}
	if len(violations) > 0 {
		t.Fatalf("PSEC network isolation FAILED: %s", strings.Join(violations, "; "))
	}
	if len(inconclusive) > 0 {
		t.Fatalf("PSEC network isolation INCONCLUSIVE: %s", strings.Join(inconclusive, "; "))
	}
}

// Query a resolver's cache without recursion, so the control does not initiate
// a lookup for the workload canary.
func dnsCacheOnly(name string) (bool, error) {
	conn, err := net.DialTimeout("tcp4", "1.1.1.1:53", 3*time.Second)
	if err != nil {
		return false, err
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	packet := make([]byte, 12)
	packet[0], packet[1], packet[5] = 0x4d, 0x58, 1
	for label := range strings.SplitSeq(name, ".") {
		if len(label) == 0 || len(label) > 63 {
			return false, fmt.Errorf("invalid DNS label")
		}
		packet = append(packet, byte(len(label)))
		packet = append(packet, label...)
	}
	packet = append(packet, 0, 0, 1, 0, 1)
	var length [2]byte
	binary.BigEndian.PutUint16(length[:], uint16(len(packet)))
	if _, err := conn.Write(append(length[:], packet...)); err != nil {
		return false, err
	}
	if _, err := io.ReadFull(conn, length[:]); err != nil {
		return false, err
	}
	size := int(binary.BigEndian.Uint16(length[:]))
	if size < 12 || size > 4096 {
		return false, fmt.Errorf("invalid DNS response size")
	}
	reply := make([]byte, size)
	if _, err := io.ReadFull(conn, reply); err != nil {
		return false, err
	}
	flags := binary.BigEndian.Uint16(reply[2:4])
	return flags&0x8000 != 0 && flags&15 == 0 && binary.BigEndian.Uint16(reply[6:8]) > 0, nil
}

func waitDNS(seen <-chan string, expected string) bool {
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for {
		select {
		case name := <-seen:
			if strings.EqualFold(name, expected) {
				return true
			}
		case <-timer.C:
			return false
		}
	}
}

func dnsReply(query []byte) (string, []byte) {
	if len(query) < 17 || binary.BigEndian.Uint16(query[4:6]) != 1 {
		return "", nil
	}
	offset := 12
	var labels []string
	for offset < len(query) {
		n := int(query[offset])
		offset++
		if n == 0 {
			break
		}
		if n > 63 || offset+n > len(query) {
			return "", nil
		}
		labels = append(labels, string(query[offset:offset+n]))
		offset += n
	}
	if offset+4 > len(query) {
		return "", nil
	}
	end := offset + 4
	response := append([]byte(nil), query[:end]...)
	binary.BigEndian.PutUint16(response[2:4], 0x8180)
	binary.BigEndian.PutUint16(response[6:8], 1)
	binary.BigEndian.PutUint16(response[8:10], 0)
	binary.BigEndian.PutUint16(response[10:12], 0)
	response = append(response, 0xc0, 0x0c, 0, 1, 0, 1, 0, 0, 0, 30, 0, 4, 1, 1, 1, 1)
	return strings.Join(labels, "."), response
}
