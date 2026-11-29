package flow

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/strictjson"
)

const maxCheckpoint = 64 << 20
const checkpointVersion = "mint.local-run.v1"

type Checkpoint struct {
	CheckedDigest   string  `json:"checkedDigest,omitempty"`
	Result          *Result `json:"result"`
	ConfigDigest    string  `json:"configDigest"`
	WorkspaceDigest string  `json:"workspaceDigest"`
	Version         string  `json:"version"`
	Replay          []byte  `json:"replay"`
}

type checkpointEnvelope struct {
	Signature string          `json:"signature"`
	Payload   json.RawMessage `json:"payload"`
}

func WorkspaceDigest(workspace string) (string, error) {
	files, err := Snapshot(workspace)
	if err != nil {
		return "", err
	}
	return SnapshotDigest(files), nil
}

func SnapshotDigest(files map[string]File) string {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	hash := sha256.New()
	for _, name := range names {
		file := files[name]
		digest := sha256.Sum256(file.Data)
		_, _ = fmt.Fprintf(hash, "%s\x00%d\x00%x\n", name, file.Mode, digest)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func checkpointMAC(payload []byte, key core.Secret) string {
	mac := hmac.New(sha256.New, []byte(key.Reveal()))
	_, _ = mac.Write([]byte(checkpointVersion + "\x00"))
	_, _ = mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

func EncodeCheckpoint(checkpoint Checkpoint, key core.Secret) ([]byte, error) {
	if key.IsZero() || checkpoint.Result == nil || checkpoint.ConfigDigest == "" || checkpoint.WorkspaceDigest == "" {
		return nil, errors.New("checkpoint requires a signing key and bound run, configuration and workspace")
	}
	checkpoint.Version = checkpointVersion
	payload, err := json.Marshal(checkpoint)
	if err != nil || len(payload) > maxCheckpoint {
		return nil, errors.New("checkpoint exceeds its serialization budget")
	}
	return json.Marshal(checkpointEnvelope{Payload: payload, Signature: checkpointMAC(payload, key)})
}

func DecodeCheckpoint(data []byte, key core.Secret, configDigest string) (*Checkpoint, error) {
	if key.IsZero() {
		return nil, errors.New("checkpoint signing key is unavailable")
	}
	var envelope checkpointEnvelope
	if err := strictjson.Decode(data, maxCheckpoint, &envelope); err != nil {
		return nil, errors.New("checkpoint is malformed or oversized")
	}
	want, _ := hex.DecodeString(checkpointMAC(envelope.Payload, key))
	got, err := hex.DecodeString(envelope.Signature)
	if err != nil || !hmac.Equal(want, got) {
		return nil, errors.New("checkpoint signature does not verify")
	}
	var checkpoint Checkpoint
	if err := strictjson.Decode(envelope.Payload, maxCheckpoint, &checkpoint); err != nil ||
		checkpoint.Version != checkpointVersion || checkpoint.Result == nil || checkpoint.ConfigDigest != configDigest {
		return nil, errors.New("checkpoint version, fields, or configuration do not match")
	}
	return &checkpoint, nil
}

func SaveCheckpoint(path string, checkpoint Checkpoint, key core.Secret) error {
	data, err := EncodeCheckpoint(checkpoint, key)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".checkpoint-")
	if err != nil {
		return errors.New("cannot create checkpoint transaction")
	}
	temp := file.Name()
	defer func() { _ = os.Remove(temp) }()
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return errors.New("cannot write checkpoint")
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return errors.New("cannot persist checkpoint")
	}
	if err := file.Close(); err != nil {
		return errors.New("cannot finish checkpoint transaction")
	}
	if err := os.Rename(temp, path); err != nil {
		return errors.New("cannot commit checkpoint transaction")
	}
	return nil
}

func (e *Engine) ReplaySnapshot() ([]byte, error) { return e.validator.Snapshot() }

func (e *Engine) CheckedDigest() string { return e.checked }
