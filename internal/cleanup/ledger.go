// Package cleanup tracks owned temporary resources and reclaims only quiescent entries.
package cleanup

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var tokenPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
var errBusy = errors.New("cleanup is already running")

const ledgerDirectory = "cleanup-ledger-v2"

type record struct {
	Identity string `json:"identity"`
	Path     string `json:"path"`
	Token    string `json:"token"`
	Kind     string `json:"kind"`
	Phase    string `json:"phase"`
}

type envelope struct {
	Record record `json:"record"`
	MAC    string `json:"mac"`
}

// Manager requires a private state directory controlled by the caller.
type Manager struct {
	root     *os.Root
	stateDir string
	tempDir  string
	key      []byte
}

// Entry is an owned resource. Call Finish only after every user of it has stopped.
type Entry struct {
	record record
}

func New(stateDir, tempDir string, key []byte) (*Manager, error) {
	if !supported() || len(key) < 32 || !filepath.IsAbs(stateDir) || !filepath.IsAbs(tempDir) {
		return nil, errors.New("cleanup ledger requires supported private absolute directories and a signing key")
	}
	stateDir, tempDir = filepath.Clean(stateDir), filepath.Clean(tempDir)
	if filepath.Dir(stateDir) == stateDir || filepath.Dir(tempDir) == tempDir {
		return nil, errors.New("cleanup ledger cannot use a filesystem root")
	}
	parent, err := os.OpenRoot(stateDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = parent.Close() }()
	if err := parent.Mkdir(ledgerDirectory, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	info, err := parent.Lstat(ledgerDirectory)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("cleanup ledger is not a private directory")
	}
	root, err := parent.OpenRoot(ledgerDirectory)
	if err != nil {
		return nil, err
	}
	return &Manager{root: root, stateDir: stateDir, tempDir: tempDir, key: bytes.Clone(key)}, nil
}

func (m *Manager) Close() error {
	clear(m.key)
	return m.root.Close()
}

func (m *Manager) valid(r record) bool {
	if !tokenPattern.MatchString(r.Token) || !filepath.IsAbs(r.Path) || filepath.Clean(r.Path) != r.Path || r.Identity == "" {
		return false
	}
	switch r.Kind {
	case "workspace":
		return filepath.Dir(r.Path) == m.tempDir && len(filepath.Base(r.Path)) > len("mint-workspace-") &&
			strings.HasPrefix(filepath.Base(r.Path), "mint-workspace-")
	case "controller":
		return filepath.Dir(r.Path) == m.stateDir && len(filepath.Base(r.Path)) > len("controller-") &&
			strings.HasPrefix(filepath.Base(r.Path), "controller-")
	default:
		return false
	}
}

func (m *Manager) encode(r record) ([]byte, error) {
	payload, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, m.key)
	_, _ = mac.Write([]byte("mint:cleanup-ledger:v2\x00"))
	_, _ = mac.Write(payload)
	return json.Marshal(envelope{Record: r, MAC: hex.EncodeToString(mac.Sum(nil))})
}

func (m *Manager) write(name string, r record) error {
	data, err := m.encode(r)
	if err != nil {
		return err
	}
	f, err := m.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	if writeErr == nil {
		writeErr = f.Sync()
	}
	return errors.Join(writeErr, f.Close())
}

// Begin persists ownership before the resource is populated or passed to a runtime.
func (m *Manager) Begin(path, kind string) (*Entry, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, err
	}
	identity, err := captureIdentity(path)
	if err != nil {
		return nil, err
	}
	r := record{Identity: identity, Path: path, Token: hex.EncodeToString(random[:]), Kind: kind, Phase: "active"}
	if !m.valid(r) {
		return nil, errors.New("cleanup resource is outside its permitted parent")
	}
	if err := m.write(r.Token+".active", r); err != nil {
		return nil, err
	}
	return &Entry{record: r}, nil
}

// Finish records verified quiescence and attempts cleanup immediately.
func (m *Manager) Finish(e *Entry) error {
	if e == nil || !m.valid(e.record) {
		return errors.New("invalid cleanup entry")
	}
	r := e.record
	r.Phase = "ready"
	if err := m.write(r.Token+".ready", r); err != nil {
		return err
	}
	return m.collect(r.Token)
}

func (m *Manager) read(name string) (record, error) {
	var empty record
	info, err := m.root.Lstat(name)
	if err != nil {
		return empty, err
	}
	if !info.Mode().IsRegular() {
		return empty, errors.New("cleanup entry is not a regular file")
	}
	f, err := m.root.Open(name)
	if err != nil {
		return empty, err
	}
	data, readErr := io.ReadAll(io.LimitReader(f, 8193))
	closeErr := f.Close()
	if readErr != nil || closeErr != nil || len(data) > 8192 {
		return empty, errors.New("cleanup entry cannot be read within its budget")
	}
	var item envelope
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&item) != nil || dec.Decode(new(any)) != io.EOF || !m.valid(item.Record) || item.Record.Phase != "ready" {
		return empty, errors.New("cleanup entry is invalid")
	}
	expected, err := m.encode(item.Record)
	if err != nil || !hmac.Equal(data, expected) {
		return empty, errors.New("cleanup entry authentication failed")
	}
	return item.Record, nil
}

func (m *Manager) collect(token string) error {
	if !tokenPattern.MatchString(token) {
		return errors.New("invalid cleanup token")
	}
	unlock, err := lockEntry(m.root, "sweep.lock")
	if errors.Is(err, errBusy) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unlock()
	r, err := m.read(token + ".ready")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if r.Token != token {
		return errors.New("cleanup token does not match signed entry")
	}
	if err := removeIfSame(r.Path, r.Identity); err != nil {
		return fmt.Errorf("cleanup %s: %w", r.Kind, err)
	}
	if err := m.root.Remove(token + ".active"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return m.root.Remove(token + ".ready")
}

// Sweep retries quiescent entries. Active or unverified entries are never removed.
func (m *Manager) Sweep() error {
	dir, err := m.root.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	var result error
	seen := 0
	for {
		entries, readErr := dir.ReadDir(256)
		seen += len(entries)
		if seen > 10000 {
			return errors.Join(result, errors.New("cleanup ledger exceeds its entry budget"))
		}
		for _, entry := range entries {
			name := entry.Name()
			if len(name) != 38 || name[32:] != ".ready" || !tokenPattern.MatchString(name[:32]) {
				continue
			}
			if err := m.collect(name[:32]); err != nil {
				result = errors.Join(result, err)
			}
		}
		if errors.Is(readErr, io.EOF) {
			return result
		}
		if readErr != nil {
			return errors.Join(result, readErr)
		}
	}
}
