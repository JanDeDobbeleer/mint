package environment

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
)

const (
	lockName     = "owner.lock"
	maxLockBytes = 1024
)

// ErrStoreLocked indicates that a store owner or an unrecovered lock exists.
var ErrStoreLocked = errors.New("environment store is locked")

// LockOwner identifies an observed lock. Valid is false if creation was
// interrupted and the owner cannot be identified from its record.
type LockOwner struct {
	Nonce string
	PID   int
	Valid bool
}

type lockRecord struct {
	Nonce string `json:"nonce"`
	PID   int    `json:"pid"`
}

func acquireLock(root *os.Root) ([]byte, os.FileInfo, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, nil, err
	}
	data, err := json.Marshal(lockRecord{Nonce: hex.EncodeToString(nonce[:]), PID: os.Getpid()})
	if err != nil {
		return nil, nil, err
	}
	f, err := root.OpenFile(lockName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return nil, nil, ErrStoreLocked
	}
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		// Without an identity, do not remove a lock that may have been replaced.
		return nil, nil, err
	}
	_, writeErr := f.Write(data)
	if writeErr == nil {
		writeErr = f.Sync()
	}
	closeErr := f.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		if current, statErr := root.Lstat(lockName); statErr == nil && current.Mode().IsRegular() && os.SameFile(info, current) {
			_ = root.Remove(lockName)
		}
		return nil, nil, err
	}
	return data, info, nil
}

func (s *Store) lockContents() ([]byte, os.FileInfo, error) {
	f, err := s.openRegular(lockName)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxLockBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if len(data) > maxLockBytes {
		return nil, nil, errors.New("lock record exceeds size limit")
	}
	return data, info, nil
}

func (s *Store) releaseLock() error {
	data, info, err := s.lockContents()
	if err != nil {
		return fmt.Errorf("read owner lock: %w", err)
	}
	if !os.SameFile(s.lockInfo, info) || !bytes.Equal(s.lockData, data) {
		return errors.New("owner lock changed; not removing it")
	}
	return s.root.Remove(lockName)
}

func parseLock(data []byte) LockOwner {
	var record lockRecord
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&record); err != nil {
		return LockOwner{}
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return LockOwner{}
	}
	nonce, err := hex.DecodeString(record.Nonce)
	if err != nil || len(nonce) != 16 || hex.EncodeToString(nonce) != record.Nonce || record.PID <= 0 {
		return LockOwner{}
	}
	return LockOwner{Nonce: record.Nonce, PID: record.PID, Valid: true}
}

// RecoverLock removes an abandoned lock only after check establishes that no
// owner is alive. If Valid is false, check must establish that no process owns
// the store without relying on the incomplete record. The caller must put the
// store in exclusive maintenance mode: no Open, Close, or other RecoverLock
// may run until this function returns. A PID alone is not proof of liveness
// because PIDs can be reused. No automatic stale-lock override is performed.
func RecoverLock(directory string, check func(LockOwner) error) error {
	if check == nil {
		return errors.New("trusted liveness check is required")
	}
	root, err := openDirectory(directory)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	s := &Store{root: root}
	data, info, err := s.lockContents()
	if err != nil {
		return err
	}
	if err := check(parseLock(data)); err != nil {
		return fmt.Errorf("lock recovery denied: %w", err)
	}
	current, currentInfo, err := s.lockContents()
	if err != nil {
		return err
	}
	if !os.SameFile(info, currentInfo) || !bytes.Equal(data, current) {
		return errors.New("owner lock changed during recovery")
	}
	return root.Remove(lockName)
}
