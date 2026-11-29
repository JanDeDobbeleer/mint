package environment

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestLockAcrossProcesses(t *testing.T) {
	s, dir, key := newStore(t)
	if _, err := Open(dir, key); !errors.Is(err, ErrStoreLocked) {
		t.Fatalf("second store: %v", err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, "-test.run=^TestLockChild$")
	cmd.Env = append(os.Environ(), "MINT_TEST_LOCK_DIR="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child did not reject lock: %v: %s", err, out)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	again, err := Open(dir, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := again.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestLockChild(t *testing.T) {
	dir := os.Getenv("MINT_TEST_LOCK_DIR")
	if dir == "" {
		return
	}
	s, err := Open(dir, bytes.Repeat([]byte{0x42}, 32))
	if err == nil {
		_ = s.Close()
		t.Fatal("child acquired owned store")
	}
	if !errors.Is(err, ErrStoreLocked) {
		t.Fatal(err)
	}
}

func TestCrashLeavesRecoverableLock(t *testing.T) {
	dir := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, "-test.run=^TestCrashLockChild$")
	cmd.Env = append(os.Environ(), "MINT_TEST_CRASH_LOCK_DIR="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child: %v: %s", err, out)
	}
	if _, err := Open(dir, bytes.Repeat([]byte{1}, 32)); !errors.Is(err, ErrStoreLocked) {
		t.Fatalf("crashed owner did not leave a lock: %v", err)
	}
	if err := RecoverLock(dir, func(owner LockOwner) error {
		if !owner.Valid || owner.PID != cmd.Process.Pid {
			return fmt.Errorf("unexpected owner: %+v", owner)
		}
		// CombinedOutput waited for this exact child to exit.
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir, bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
}

func TestCrashLockChild(t *testing.T) {
	dir := os.Getenv("MINT_TEST_CRASH_LOCK_DIR")
	if dir == "" {
		return
	}
	if _, err := Open(dir, bytes.Repeat([]byte{1}, 32)); err != nil {
		t.Fatal(err)
	}
	os.Exit(0)
}

func TestCloseDoesNotRemoveChangedLock(t *testing.T) {
	s, dir, key := newStore(t)
	name := filepath.Join(dir, lockName)
	replaced := []byte(`{"nonce":"00000000000000000000000000000000","pid":123}`)
	if err := os.WriteFile(name, replaced, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err == nil {
		t.Fatal("accepted changed owner record")
	}
	if data, err := os.ReadFile(name); err != nil || !bytes.Equal(data, replaced) {
		t.Fatalf("changed lock removed or altered: %v", err)
	}
	if _, err := Open(dir, key); !errors.Is(err, ErrStoreLocked) {
		t.Fatalf("changed lock did not prevent acquisition: %v", err)
	}
}

func TestCloseDoesNotRemoveReplacementFile(t *testing.T) {
	s, dir, _ := newStore(t)
	name := filepath.Join(dir, lockName)
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(name, filepath.Join(dir, "original-lock")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err == nil {
		t.Fatal("accepted replacement file")
	}
	if _, err := os.Stat(name); err != nil {
		t.Fatalf("replacement was removed: %v", err)
	}
}

func TestCloseDoesNotRemoveSymlinkLock(t *testing.T) {
	s, dir, _ := newStore(t)
	name := filepath.Join(dir, lockName)
	original := filepath.Join(dir, "original-lock")
	if err := os.Rename(name, original); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(original, name); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := s.Close(); err == nil {
		t.Fatal("accepted symlink lock")
	}
	if info, err := os.Lstat(name); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink was removed: %v", err)
	}
}

func TestRecoverLockRequiresTrustedCheck(t *testing.T) {
	dir := t.TempDir()
	record := []byte(`{"nonce":"00000000000000000000000000000000","pid":123}`)
	name := filepath.Join(dir, lockName)
	if err := os.WriteFile(name, record, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RecoverLock(dir, nil); err == nil {
		t.Fatal("recovered without a check")
	}
	checkErr := errors.New("owner may be alive")
	if err := RecoverLock(dir, func(owner LockOwner) error {
		if !owner.Valid || owner.PID != 123 || owner.Nonce != "00000000000000000000000000000000" {
			t.Fatalf("bad owner: %+v", owner)
		}
		return checkErr
	}); !errors.Is(err, checkErr) {
		t.Fatalf("liveness check: %v", err)
	}
	if _, err := Open(dir, bytes.Repeat([]byte{1}, 32)); !errors.Is(err, ErrStoreLocked) {
		t.Fatalf("failed recovery did not keep lock: %v", err)
	}
	if err := RecoverLock(dir, func(owner LockOwner) error {
		if !owner.Valid || owner.PID != 123 {
			return errors.New("unexpected owner")
		}
		// The test created this record without starting an owner.
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir, bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
}

func TestRecoverIncompleteAndChangedLock(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, lockName)
	if err := os.WriteFile(name, []byte(`{"nonce":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RecoverLock(dir, func(owner LockOwner) error {
		if owner.Valid {
			t.Fatal("incomplete record marked valid")
		}
		return os.WriteFile(name, []byte("changed"), 0o600)
	}); err == nil {
		t.Fatal("removed lock changed during check")
	}
	if _, err := os.Stat(name); err != nil {
		t.Fatal(err)
	}
	if err := RecoverLock(dir, func(owner LockOwner) error {
		if owner.Valid {
			return fmt.Errorf("unexpected valid owner: %+v", owner)
		}
		// The test itself created the incomplete record.
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
