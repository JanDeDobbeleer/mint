package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
	"unsafe"
)

type result struct {
	AppContainer bool              `json:"app_container"`
	Capabilities []string          `json:"capabilities"`
	NamedSIDs    map[string]string `json:"named_sids"`
	Reads        []readResult      `json:"reads"`
	PipeResult   string            `json:"pipe_result"`
	Child        *result           `json:"child,omitempty"`
}

type readResult struct {
	Path  string `json:"path"`
	Error string `json:"error"`
	Code  uint32 `json:"code"`
}

func namedSIDs() (map[string]string, error) {
	proc := syscall.NewLazyDLL("kernelbase.dll").NewProc("DeriveCapabilitySidsFromName")
	free := syscall.NewLazyDLL("kernel32.dll").NewProc("LocalFree")
	out := make(map[string]string)
	for _, name := range []string{"internetClient", "internetClientServer", "privateNetworkClientServer", "networkLoopback", "enterpriseAuthentication", "registryRead", "lpacCom", "lpacCryptoServices"} {
		p, _ := syscall.UTF16PtrFromString(name)
		var groups, caps uintptr
		var groupCount, capCount uint32
		ok, _, err := proc.Call(uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&groups)), uintptr(unsafe.Pointer(&groupCount)), uintptr(unsafe.Pointer(&caps)), uintptr(unsafe.Pointer(&capCount)))
		if ok == 0 {
			return nil, err
		}
		groupList := unsafe.Slice((**syscall.SID)(unsafe.Pointer(groups)), groupCount)
		capList := unsafe.Slice((**syscall.SID)(unsafe.Pointer(caps)), capCount)
		for _, sid := range capList {
			value, err := sid.String()
			if err != nil {
				return nil, err
			}
			out[name] = value
		}
		for _, sid := range append(groupList, capList...) {
			free.Call(uintptr(unsafe.Pointer(sid)))
		}
		if groups != 0 {
			free.Call(groups)
		}
		if caps != 0 {
			free.Call(caps)
		}
	}
	return out, nil
}

func tokenInfo() (bool, []string, error) {
	process, err := syscall.GetCurrentProcess()
	if err != nil {
		return false, nil, err
	}
	var token syscall.Token
	if err := syscall.OpenProcessToken(process, syscall.TOKEN_QUERY, &token); err != nil {
		return false, nil, err
	}
	defer func() { _ = token.Close() }()
	var app, n uint32
	if err := syscall.GetTokenInformation(token, 29, (*byte)(unsafe.Pointer(&app)), 4, &n); err != nil {
		return false, nil, err
	}
	err = syscall.GetTokenInformation(token, 30, nil, 0, &n)
	if err != syscall.ERROR_INSUFFICIENT_BUFFER || n < 4 {
		return false, nil, fmt.Errorf("capability size: %v", err)
	}
	buf := make([]byte, n)
	if err := syscall.GetTokenInformation(token, 30, &buf[0], n, &n); err != nil {
		return false, nil, err
	}
	count := *(*uint32)(unsafe.Pointer(&buf[0]))
	caps := make([]string, 0, count)
	if count == 0 {
		return app != 0, caps, nil
	}
	offset := unsafe.Offsetof(struct {
		Count uint32
		Sids  [1]syscall.SIDAndAttributes
	}{}.Sids)
	if uint64(offset)+uint64(count)*uint64(unsafe.Sizeof(syscall.SIDAndAttributes{})) > uint64(len(buf)) {
		return false, nil, fmt.Errorf("invalid token capabilities")
	}
	for _, entry := range unsafe.Slice((*syscall.SIDAndAttributes)(unsafe.Pointer(&buf[offset])), count) {
		sid, err := entry.Sid.String()
		if err != nil {
			return false, nil, err
		}
		caps = append(caps, sid)
	}
	return app != 0, caps, nil
}

func main() {
	app, caps, err := tokenInfo()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	r := result{AppContainer: app, Capabilities: caps}
	r.NamedSIDs, err = namedSIDs()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	for _, path := range []string{
		`\\127.0.0.1\mint-no-such-share\synthetic`,
		`\\?\UNC\127.0.0.1\mint-no-such-share\synthetic`,
		`\\.\pipe\mint-no-such-pipe`,
	} {
		f, err := os.Open(path)
		if err == nil {
			_ = f.Close()
			r.Reads = append(r.Reads, readResult{Path: path})
		} else {
			var code syscall.Errno
			_ = errors.As(err, &code)
			r.Reads = append(r.Reads, readResult{Path: path, Error: err.Error(), Code: uint32(code)})
		}
	}
	if len(os.Args) == 1 {
		pipeName := fmt.Sprintf(`\\.\pipe\LOCAL\mint-probe-%d`, os.Getpid())
		pipeName16, _ := syscall.UTF16PtrFromString(pipeName)
		pipe, _, pipeErr := syscall.NewLazyDLL("kernel32.dll").NewProc("CreateNamedPipeW").Call(
			uintptr(unsafe.Pointer(pipeName16)), 3, 0, 1, 4096, 4096, 0, 0)
		if pipe == ^uintptr(0) {
			r.PipeResult = "create: " + pipeErr.Error()
		} else {
			defer func() { _ = syscall.CloseHandle(syscall.Handle(pipe)) }()
			r.PipeResult = "created"
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "child", pipeName)
		cmd.Env = os.Environ()
		data, err := cmd.Output()
		if err != nil {
			fmt.Fprintln(os.Stderr, "child:", err)
			os.Exit(2)
		}
		var child result
		if err := json.Unmarshal(data, &child); err != nil {
			fmt.Fprintln(os.Stderr, "child JSON:", err)
			os.Exit(2)
		}
		r.Child = &child
	} else if len(os.Args) == 3 {
		pipe, err := os.OpenFile(os.Args[2], os.O_RDWR, 0)
		if err != nil {
			r.PipeResult = "open: " + err.Error()
		} else {
			_ = pipe.Close()
			r.PipeResult = "opened"
		}
	}
	if err := json.NewEncoder(os.Stdout).Encode(r); err != nil {
		os.Exit(2)
	}
}
