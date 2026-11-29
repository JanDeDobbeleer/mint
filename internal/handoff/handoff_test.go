package handoff

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
)

func TestParsePayloadRejectsUnknownNestedDuplicateAndTrailingJSON(t *testing.T) {
	if _, err := ParsePayload(make([]byte, MaxPayload+1)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("oversized payload got %v, want ErrTooLarge", err)
	}

	tests := map[string]string{
		"unknown top-level field": `{"schemaVersion":"mint.handoff.v1","kind":"analysis","summary":"ok","extra":true,"facts":[{"statement":"fact","evidenceRefs":["src"]}]}`,
		"unknown nested field":    `{"schemaVersion":"mint.handoff.v1","kind":"analysis","summary":"ok","facts":[{"statement":"fact","evidenceRefs":["src"],"extra":true}]}`,
		"duplicate key":           `{"schemaVersion":"mint.handoff.v1","kind":"analysis","summary":"first","summary":"second","facts":[{"statement":"fact","evidenceRefs":["src"]}]}`,
		"trailing JSON":           `{"schemaVersion":"mint.handoff.v1","kind":"analysis","summary":"ok","facts":[{"statement":"fact","evidenceRefs":["src"]}]} {}`,
		"unsupported version":     `{"schemaVersion":"mint.handoff.v2","kind":"analysis","summary":"ok","facts":[{"statement":"fact","evidenceRefs":["src"]}]}`,
	}
	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := ParsePayload([]byte(input))
			if err == nil {
				t.Fatal("ParsePayload accepted invalid input")
			}
			if name == "unsupported version" && !errors.Is(err, ErrVersion) {
				t.Fatalf("got %v, want ErrVersion", err)
			}
		})
	}
}

func TestAcceptBindsApprovedArtifactAndConsumesOnlyValidMessages(t *testing.T) {
	binding := testBinding(1)
	content := []byte("approved patch")
	sum := sha256.Sum256(content)
	artifact := Artifact{
		ID:       "patch-1",
		Revision: binding.Revision,
		Digest:   hex.EncodeToString(sum[:]),
		Data:     content,
	}
	payload := Payload{
		SchemaVersion: SchemaVersion,
		Kind:          KindImplementation,
		Summary:       "Implementation is ready.",
		ArtifactRefs:  []string{artifact.ID},
	}
	message, err := Build(binding, "message-1", payload)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	validator := NewValidator()
	if _, err := validator.Accept(message, binding, map[string]Artifact{
		artifact.ID: {ID: artifact.ID, Revision: "stale-revision", Digest: artifact.Digest, Data: content},
	}); !errors.Is(err, ErrArtifact) {
		t.Fatalf("stale artifact got %v, want ErrArtifact", err)
	}
	if _, err := validator.Accept(message, binding, map[string]Artifact{
		artifact.ID: {ID: artifact.ID, Revision: artifact.Revision, Digest: "0000000000000000000000000000000000000000000000000000000000000000", Data: content},
	}); !errors.Is(err, ErrArtifact) {
		t.Fatalf("bad digest got %v, want ErrArtifact", err)
	}
	message.Metadata[metadataKey].(map[string]any)["sender"] = "untrusted"
	if _, err := validator.Accept(message, binding, map[string]Artifact{artifact.ID: artifact}); !errors.Is(err, ErrBinding) {
		t.Fatalf("wrong sender got %v, want ErrBinding", err)
	}
	message.Metadata[metadataKey].(map[string]any)["sender"] = binding.Sender
	message.Metadata[metadataKey].(map[string]any)["revision"] = "stale-revision"
	if _, err := validator.Accept(message, binding, map[string]Artifact{artifact.ID: artifact}); !errors.Is(err, ErrBinding) {
		t.Fatalf("stale message got %v, want ErrBinding", err)
	}
	message.Metadata[metadataKey].(map[string]any)["revision"] = binding.Revision

	got, err := validator.Accept(message, binding, map[string]Artifact{artifact.ID: artifact})
	if err != nil {
		t.Fatalf("Accept valid message: %v", err)
	}
	if got.Kind != KindImplementation || got.ArtifactRefs[0] != artifact.ID {
		t.Fatalf("unexpected payload: %#v", got)
	}
	if _, err := validator.Accept(message, binding, map[string]Artifact{artifact.ID: artifact}); !errors.Is(err, ErrReplay) {
		t.Fatalf("duplicate message got %v, want ErrReplay", err)
	}
}

func TestAcceptRejectsMalformedA2APartsAndOutOfOrderSequence(t *testing.T) {
	binding := testBinding(2)
	payload := Payload{
		SchemaVersion: SchemaVersion,
		Kind:          KindAnalysis,
		Summary:       "Analysis.",
		Facts:         []Fact{{Statement: "A verified fact.", EvidenceRefs: []string{"evidence"}}},
	}
	artifactData := []byte("source")
	digest := sha256.Sum256(artifactData)
	artifacts := map[string]Artifact{
		"evidence": {
			ID: "evidence", Revision: binding.Revision,
			Digest: hex.EncodeToString(digest[:]), Data: artifactData,
		},
	}
	message, err := Build(binding, "message-2", payload)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	message.Parts = a2a.ContentParts{a2a.NewTextPart("not structured data")}
	validator := NewValidator()
	if _, err := validator.Accept(message, binding, artifacts); !errors.Is(err, ErrMalformed) {
		t.Fatalf("text part got %v, want ErrMalformed", err)
	}
	message, err = Build(binding, "message-2", payload)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if _, err := validator.Accept(message, binding, artifacts); err != nil {
		t.Fatalf("valid retry after malformed message: %v", err)
	}

	next := testBinding(1)
	next.Run = binding.Run
	next.Sequence = 1
	olderMessage, err := Build(next, "message-old", payload)
	if err != nil {
		t.Fatalf("Build older message: %v", err)
	}
	if _, err := validator.Accept(olderMessage, next, artifacts); !errors.Is(err, ErrReplay) {
		t.Fatalf("older sequence got %v, want ErrReplay", err)
	}
}

func TestReplaySnapshotRestoresDuplicateAndSequenceProtection(t *testing.T) {
	binding := testBinding(2)
	artifactBytes := []byte("evidence")
	sum := sha256.Sum256(artifactBytes)
	artifacts := map[string]Artifact{
		"evidence": {
			ID: "evidence", Revision: binding.Revision,
			Digest: hex.EncodeToString(sum[:]), Data: artifactBytes,
		},
	}
	payload := Payload{
		SchemaVersion: SchemaVersion,
		Kind:          KindAnalysis,
		Summary:       "Analysis.",
		Facts:         []Fact{{Statement: "A verified fact.", EvidenceRefs: []string{"evidence"}}},
	}
	message, err := Build(binding, "restored-message", payload)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	original := NewValidator()
	if _, err := original.Accept(message, binding, artifacts); err != nil {
		t.Fatalf("Accept: %v", err)
	}
	snapshot, err := original.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	restored := NewValidator()
	if err := restored.Restore(snapshot); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if _, err := restored.Accept(message, binding, artifacts); !errors.Is(err, ErrReplay) {
		t.Fatalf("restored duplicate got %v, want ErrReplay", err)
	}
	olderBinding := binding
	olderBinding.Sequence = 1
	older, err := Build(olderBinding, "older-message", payload)
	if err != nil {
		t.Fatalf("Build older message: %v", err)
	}
	if _, err := restored.Accept(older, olderBinding, artifacts); !errors.Is(err, ErrReplay) {
		t.Fatalf("restored older sequence got %v, want ErrReplay", err)
	}
}

func TestMalformedReplaySnapshotDoesNotReplaceExistingProtection(t *testing.T) {
	binding := testBinding(2)
	artifactBytes := []byte("evidence")
	sum := sha256.Sum256(artifactBytes)
	artifacts := map[string]Artifact{
		"evidence": {
			ID: "evidence", Revision: binding.Revision,
			Digest: hex.EncodeToString(sum[:]), Data: artifactBytes,
		},
	}
	payload := Payload{
		SchemaVersion: SchemaVersion,
		Kind:          KindAnalysis,
		Summary:       "Analysis.",
		Facts:         []Fact{{Statement: "A verified fact.", EvidenceRefs: []string{"evidence"}}},
	}
	accepted, err := Build(binding, "protected-message", payload)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	validator := NewValidator()
	if _, err := validator.Accept(accepted, binding, artifacts); err != nil {
		t.Fatalf("Accept: %v", err)
	}

	tests := []struct {
		want error
		name string
		data []byte
	}{
		{
			name: "duplicate key",
			data: []byte(`{"version":"mint.handoff.replay.v1","version":"mint.handoff.replay.v1","seenMessageIDs":[],"sequences":{}}`),
			want: ErrSnapshot,
		},
		{
			name: "unknown field",
			data: []byte(`{"version":"mint.handoff.replay.v1","seenMessageIDs":[],"sequences":{},"extra":true}`),
			want: ErrSnapshot,
		},
		{
			name: "wrong field case",
			data: []byte(`{"Version":"mint.handoff.replay.v1","seenMessageIDs":[],"sequences":{}}`),
			want: ErrSnapshot,
		},
		{
			name: "wrong version",
			data: []byte(`{"version":"mint.handoff.replay.v2","seenMessageIDs":[],"sequences":{}}`),
			want: ErrSnapshotVersion,
		},
		{
			name: "wrong type",
			data: []byte(`{"version":"mint.handoff.replay.v1","seenMessageIDs":{},"sequences":{}}`),
			want: ErrSnapshot,
		},
		{
			name: "oversized",
			data: make([]byte, MaxReplaySnapshot+1),
			want: ErrSnapshotTooLarge,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := validator.Restore(test.data); !errors.Is(err, test.want) {
				t.Fatalf("Restore got %v, want %v", err, test.want)
			}
		})
	}

	if _, err := validator.Accept(accepted, binding, artifacts); !errors.Is(err, ErrReplay) {
		t.Fatalf("existing duplicate protection was lost: %v", err)
	}
	olderBinding := binding
	olderBinding.Sequence = 1
	older, err := Build(olderBinding, "protected-older", payload)
	if err != nil {
		t.Fatalf("Build older message: %v", err)
	}
	if _, err := validator.Accept(older, olderBinding, artifacts); !errors.Is(err, ErrReplay) {
		t.Fatalf("existing sequence protection was lost: %v", err)
	}
}

func TestRestoreRejectsReplayEntryOverflow(t *testing.T) {
	ids := make([]string, MaxReplayIDs+1)
	for i := range ids {
		ids[i] = fmt.Sprintf("message-%d", i)
	}
	sequences := map[string]uint64{"run-1": 1}
	data, err := json.Marshal(replaySnapshot{
		Version:        replaySnapshotVersion,
		SeenMessageIDs: &ids,
		Sequences:      &sequences,
	})
	if err != nil {
		t.Fatalf("marshal test snapshot: %v", err)
	}
	if err := NewValidator().Restore(data); !errors.Is(err, ErrSnapshot) {
		t.Fatalf("overflow snapshot got %v, want ErrSnapshot", err)
	}
}

func testBinding(sequence uint64) Binding {
	return Binding{
		Run:       "run-1",
		Stage:     "implement",
		Sender:    "coder",
		Recipient: "mint",
		Revision:  "revision-7",
		TaskID:    "task-1",
		ContextID: "context-1",
		Attempt:   1,
		Sequence:  sequence,
	}
}
