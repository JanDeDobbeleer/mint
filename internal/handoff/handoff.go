// Package handoff validates Mint's structured messages carried by canonical A2A messages.
package handoff

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"slices"
	"sync"
	"unicode/utf8"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/google/jsonschema-go/jsonschema"
)

const (
	SchemaVersion = "mint.handoff.v1"
	MaxPayload    = 32 << 10
	MaxArtifact   = 16 << 20
	// MaxReplaySnapshot is the byte limit for a serialized replay checkpoint.
	MaxReplaySnapshot = 1 << 20
	// MaxReplayIDs and MaxReplayRuns bound replay state restored from a checkpoint.
	MaxReplayIDs  = 1024
	MaxReplayRuns = 128
	// MaxReplayIDLength and MaxReplayRunLength keep a valid snapshot within its byte budget.
	MaxReplayIDLength  = 128
	MaxReplayRunLength = 128
	metadataKey        = "mint.handoff.v1"
)

type Kind string

const (
	KindAnalysis       Kind = "analysis"
	KindContextRequest Kind = "context-request"
	KindImplementation Kind = "implementation"
	KindReview         Kind = "review"
	KindCheckResult    Kind = "check-result"
)

type Fact struct {
	Statement    string   `json:"statement"`
	EvidenceRefs []string `json:"evidenceRefs"`
}

type ContextRequest struct {
	Source string `json:"source"`
	Reason string `json:"reason"`
}

// Payload contains model-authored content only. Trust and correlation data live in the A2A envelope.
type Payload struct {
	SchemaVersion   string           `json:"schemaVersion"`
	Kind            Kind             `json:"kind"`
	Summary         string           `json:"summary"`
	Facts           []Fact           `json:"facts,omitempty"`
	Constraints     []string         `json:"constraints,omitempty"`
	RequestedChecks []string         `json:"requestedChecks,omitempty"`
	ArtifactRefs    []string         `json:"artifactRefs,omitempty"`
	Requests        []ContextRequest `json:"requests,omitempty"`
}

// Binding is Mint-owned correlation and identity data. Build stores it in the canonical A2A envelope.
type Binding struct {
	Run       string
	Stage     string
	Sender    string
	Recipient string
	Revision  string
	TaskID    string
	ContextID string
	Attempt   int
	Sequence  uint64
}

// Artifact is an already-approved artifact available to a validator.
type Artifact struct {
	ID       string
	Revision string
	Digest   string
	Data     []byte
}

var (
	ErrMalformed        = errors.New("handoff: malformed payload or A2A message")
	ErrTooLarge         = errors.New("handoff: payload or artifact exceeds size limit")
	ErrVersion          = errors.New("handoff: unsupported schema version")
	ErrBinding          = errors.New("handoff: invalid or mismatched binding")
	ErrArtifact         = errors.New("handoff: invalid or unapproved artifact reference")
	ErrReplay           = errors.New("handoff: duplicate or out-of-order message")
	ErrSnapshot         = errors.New("handoff: invalid replay snapshot")
	ErrSnapshotVersion  = errors.New("handoff: unsupported replay snapshot version")
	ErrSnapshotTooLarge = errors.New("handoff: replay snapshot exceeds size limit")
	ErrReplayCapacity   = errors.New("handoff: replay state capacity exceeded")

	digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	payloadSchema = loadPayloadSchema()
)

func loadPayloadSchema() *jsonschema.Resolved {
	var schema jsonschema.Schema
	if err := json.Unmarshal([]byte(PayloadSchema), &schema); err != nil {
		panic("handoff: invalid embedded payload schema")
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		panic("handoff: cannot resolve embedded payload schema")
	}
	return resolved
}

// ParsePayload performs size, duplicate-key, schema, version and kind-specific validation.
func ParsePayload(data []byte) (Payload, error) {
	if len(data) > MaxPayload {
		return Payload{}, ErrTooLarge
	}
	if err := rejectDuplicateKeysAndTrailingJSON(data); err != nil {
		return Payload{}, ErrMalformed
	}

	var value map[string]any
	if err := json.Unmarshal(data, &value); err != nil || value == nil {
		return Payload{}, ErrMalformed
	}
	if err := payloadSchema.Validate(value); err != nil {
		if version, ok := value["schemaVersion"].(string); ok && version != SchemaVersion {
			return Payload{}, ErrVersion
		}
		return Payload{}, ErrMalformed
	}

	var payload Payload
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil {
		return Payload{}, ErrMalformed
	}
	if payload.SchemaVersion != SchemaVersion {
		return Payload{}, ErrVersion
	}
	if err := validatePayloadSemantics(payload); err != nil {
		return Payload{}, err
	}
	return payload, nil
}

// Build creates a canonical A2A agent message and attaches only Mint-owned binding metadata.
func Build(binding Binding, messageID string, payload Payload) (*a2a.Message, error) {
	if err := validateBinding(binding); err != nil || messageID == "" {
		return nil, ErrBinding
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, ErrMalformed
	}
	if _, err := ParsePayload(encoded); err != nil {
		return nil, err
	}
	var data any
	if err := json.Unmarshal(encoded, &data); err != nil {
		return nil, ErrMalformed
	}
	return &a2a.Message{
		ID:        messageID,
		ContextID: binding.ContextID,
		Metadata: map[string]any{
			metadataKey: map[string]any{
				"run":       binding.Run,
				"stage":     binding.Stage,
				"sender":    binding.Sender,
				"recipient": binding.Recipient,
				"revision":  binding.Revision,
				"attempt":   binding.Attempt,
				"sequence":  binding.Sequence,
			},
		},
		Parts:  a2a.ContentParts{a2a.NewDataPart(data)},
		Role:   a2a.MessageRoleAgent,
		TaskID: a2a.TaskID(binding.TaskID),
	}, nil
}

// Validator tracks accepted IDs and sequence numbers for the lifetime of this instance.
// Callers should restore equivalent replay state from their durable checkpoint after restart.
type Validator struct {
	seen     map[string]struct{}
	sequence map[string]uint64
	mu       sync.Mutex
}

const replaySnapshotVersion = "mint.handoff.replay.v1"

type replaySnapshot struct {
	SeenMessageIDs *[]string          `json:"seenMessageIDs"`
	Sequences      *map[string]uint64 `json:"sequences"`
	Version        string             `json:"version"`
}

func NewValidator() *Validator {
	return &Validator{seen: make(map[string]struct{}), sequence: make(map[string]uint64)}
}

// Snapshot serializes the validator's replay protection for caller-authorized durable storage.
func (v *Validator) Snapshot() ([]byte, error) {
	if v == nil {
		return nil, ErrSnapshot
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.seen) > MaxReplayIDs || len(v.sequence) > MaxReplayRuns {
		return nil, ErrSnapshot
	}

	ids := make([]string, 0, len(v.seen))
	for id := range v.seen {
		if !validReplayID(id) {
			return nil, ErrSnapshot
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	sequences := make(map[string]uint64, len(v.sequence))
	for run, sequence := range v.sequence {
		if !validReplayRun(run) || sequence == 0 {
			return nil, ErrSnapshot
		}
		sequences[run] = sequence
	}
	data, err := json.Marshal(replaySnapshot{
		Version:        replaySnapshotVersion,
		SeenMessageIDs: &ids,
		Sequences:      &sequences,
	})
	if err != nil {
		return nil, ErrSnapshot
	}
	if len(data) > MaxReplaySnapshot {
		return nil, ErrSnapshotTooLarge
	}
	return data, nil
}

// Restore replaces replay protection after the caller has authenticated and authorized the snapshot.
// It validates the complete bounded document before replacing any existing state.
func (v *Validator) Restore(data []byte) error {
	if v == nil {
		return ErrSnapshot
	}
	v.mu.Lock()
	defer v.mu.Unlock()

	if len(data) > MaxReplaySnapshot {
		return ErrSnapshotTooLarge
	}
	if err := rejectDuplicateKeysAndTrailingJSON(data); err != nil {
		return ErrSnapshot
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || len(fields) != 3 {
		return ErrSnapshot
	}
	for _, key := range []string{"version", "seenMessageIDs", "sequences"} {
		if _, ok := fields[key]; !ok {
			return ErrSnapshot
		}
	}
	var snapshot replaySnapshot
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&snapshot); err != nil {
		return ErrSnapshot
	}
	if snapshot.Version != replaySnapshotVersion {
		return ErrSnapshotVersion
	}
	if snapshot.SeenMessageIDs == nil || snapshot.Sequences == nil ||
		len(*snapshot.SeenMessageIDs) > MaxReplayIDs || len(*snapshot.Sequences) > MaxReplayRuns {
		return ErrSnapshot
	}

	seen := make(map[string]struct{}, len(*snapshot.SeenMessageIDs))
	for _, id := range *snapshot.SeenMessageIDs {
		if !validReplayID(id) {
			return ErrSnapshot
		}
		if _, exists := seen[id]; exists {
			return ErrSnapshot
		}
		seen[id] = struct{}{}
	}
	sequences := make(map[string]uint64, len(*snapshot.Sequences))
	for run, sequence := range *snapshot.Sequences {
		if !validReplayRun(run) || sequence == 0 {
			return ErrSnapshot
		}
		sequences[run] = sequence
	}

	v.seen = seen
	v.sequence = sequences
	return nil
}

// Accept validates an A2A message against trusted expected binding and approved artifacts.
// Message IDs and sequence numbers are consumed only after all validation succeeds.
func (v *Validator) Accept(msg *a2a.Message, want Binding, artifacts map[string]Artifact) (Payload, error) {
	if v == nil {
		return Payload{}, ErrBinding
	}
	v.mu.Lock()
	defer v.mu.Unlock()

	if err := validateBinding(want); err != nil || msg == nil {
		return Payload{}, ErrBinding
	}
	if msg.ID == "" || msg.Role != a2a.MessageRoleAgent ||
		msg.TaskID != a2a.TaskID(want.TaskID) || msg.ContextID != want.ContextID ||
		len(msg.Extensions) != 0 || len(msg.ReferenceTasks) != 0 ||
		len(msg.Metadata) != 1 || len(msg.Parts) != 1 || msg.Parts[0] == nil {
		return Payload{}, ErrMalformed
	}
	if !validReplayID(msg.ID) {
		return Payload{}, ErrMalformed
	}
	if _, exists := v.seen[msg.ID]; exists {
		return Payload{}, ErrReplay
	}
	if err := checkMetadata(msg.Metadata, want); err != nil {
		return Payload{}, err
	}

	part := msg.Parts[0]
	if part.Filename != "" || part.MediaType != "" || len(part.Metadata) != 0 {
		return Payload{}, ErrMalformed
	}
	raw, err := dataPartJSON(part)
	if err != nil {
		return Payload{}, ErrMalformed
	}
	payload, err := ParsePayload(raw)
	if err != nil {
		return Payload{}, err
	}
	if err := validateReferences(payload, want, artifacts); err != nil {
		return Payload{}, err
	}

	stream := want.Run
	if want.Sequence <= v.sequence[stream] {
		return Payload{}, ErrReplay
	}
	if _, exists := v.seen[msg.ID]; !exists && len(v.seen) >= MaxReplayIDs {
		return Payload{}, ErrReplayCapacity
	}
	if _, exists := v.sequence[stream]; !exists && len(v.sequence) >= MaxReplayRuns {
		return Payload{}, ErrReplayCapacity
	}
	v.seen[msg.ID] = struct{}{}
	v.sequence[stream] = want.Sequence
	return payload, nil
}

func dataPartJSON(part *a2a.Part) ([]byte, error) {
	data, ok := part.Content.(a2a.Data)
	if !ok {
		return nil, ErrMalformed
	}
	raw, err := json.Marshal(data.Value)
	if err != nil {
		return nil, ErrMalformed
	}
	return raw, nil
}

func checkMetadata(metadata map[string]any, want Binding) error {
	raw, ok := metadata[metadataKey]
	if !ok {
		return ErrBinding
	}
	fields, ok := raw.(map[string]any)
	if !ok || len(fields) != 7 {
		return ErrBinding
	}
	for key, expected := range map[string]string{
		"run": want.Run, "stage": want.Stage, "sender": want.Sender,
		"recipient": want.Recipient, "revision": want.Revision,
	} {
		value, ok := fields[key].(string)
		if !ok || value != expected {
			return ErrBinding
		}
	}
	attempt, ok := integerValue(fields["attempt"])
	if !ok || attempt != int64(want.Attempt) {
		return ErrBinding
	}
	sequence, ok := unsignedValue(fields["sequence"])
	if !ok || sequence != want.Sequence {
		return ErrBinding
	}
	return nil
}

func integerValue(value any) (int64, bool) {
	switch n := value.(type) {
	case int:
		return int64(n), true
	case int32:
		return int64(n), true
	case int64:
		return n, true
	case float64:
		if n >= 0 && n <= 1<<53 && n == float64(int64(n)) {
			return int64(n), true
		}
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	}
	return 0, false
}

func unsignedValue(value any) (uint64, bool) {
	switch n := value.(type) {
	case uint:
		return uint64(n), true
	case uint64:
		return n, true
	case uint32:
		return uint64(n), true
	case int:
		if n >= 0 {
			return uint64(n), true
		}
	case int64:
		if n >= 0 {
			return uint64(n), true
		}
	case float64:
		if n >= 0 && n <= 1<<53 && n == float64(uint64(n)) {
			return uint64(n), true
		}
	case json.Number:
		i, err := n.Int64()
		return uint64(i), err == nil && i >= 0
	}
	return 0, false
}

func validateBinding(binding Binding) error {
	if !validReplayRun(binding.Run) || binding.Stage == "" || binding.Sender == "" ||
		binding.Recipient == "" || binding.Revision == "" || binding.TaskID == "" ||
		binding.ContextID == "" || binding.Attempt < 1 || binding.Sequence < 1 {
		return ErrBinding
	}
	return nil
}

func validReplayID(id string) bool {
	return id != "" && len(id) <= MaxReplayIDLength && utf8.ValidString(id)
}

func validReplayRun(run string) bool {
	return run != "" && len(run) <= MaxReplayRunLength && utf8.ValidString(run)
}

func validatePayloadSemantics(payload Payload) error {
	if payload.SchemaVersion != SchemaVersion {
		return ErrVersion
	}
	if slices.ContainsFunc([][]string{payload.Constraints, payload.RequestedChecks, payload.ArtifactRefs}, hasDuplicates) {
		return ErrMalformed
	}
	for _, fact := range payload.Facts {
		if hasDuplicates(fact.EvidenceRefs) {
			return ErrMalformed
		}
	}
	switch payload.Kind {
	case KindAnalysis, KindReview:
		if len(payload.Facts) == 0 || len(payload.Requests) != 0 {
			return ErrMalformed
		}
	case KindContextRequest:
		if len(payload.Requests) == 0 || len(payload.Facts)+len(payload.Constraints)+
			len(payload.RequestedChecks)+len(payload.ArtifactRefs) != 0 {
			return ErrMalformed
		}
	case KindImplementation:
		if len(payload.ArtifactRefs) == 0 || len(payload.Requests) != 0 {
			return ErrMalformed
		}
	case KindCheckResult:
		if len(payload.Facts) == 0 || len(payload.RequestedChecks) == 0 || len(payload.Requests) != 0 {
			return ErrMalformed
		}
	default:
		return ErrMalformed
	}
	return nil
}

func hasDuplicates(values []string) bool {
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if _, ok := seen[value]; ok {
			return true
		}
		seen[value] = struct{}{}
	}
	return false
}

func validateReferences(payload Payload, binding Binding, artifacts map[string]Artifact) error {
	refs := append([]string(nil), payload.ArtifactRefs...)
	for _, fact := range payload.Facts {
		refs = append(refs, fact.EvidenceRefs...)
	}
	for _, id := range refs {
		artifact, ok := artifacts[id]
		if !ok || artifact.ID != id || artifact.Revision != binding.Revision ||
			len(artifact.Data) > MaxArtifact || !digestPattern.MatchString(artifact.Digest) {
			if ok && len(artifact.Data) > MaxArtifact {
				return ErrTooLarge
			}
			return ErrArtifact
		}
		digest := sha256.Sum256(artifact.Data)
		if hex.EncodeToString(digest[:]) != artifact.Digest {
			return ErrArtifact
		}
	}
	return nil
}

func rejectDuplicateKeysAndTrailingJSON(data []byte) error {
	if !utf8.Valid(data) {
		return ErrMalformed
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := scanJSONValue(decoder); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return ErrMalformed
	}
	return nil
}

func scanJSONValue(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delimiter, isDelimiter := token.(json.Delim)
	if !isDelimiter {
		return nil
	}
	switch delimiter {
	case '{':
		seen := make(map[string]struct{})
		for decoder.More() {
			token, err := decoder.Token()
			if err != nil {
				return err
			}
			key, ok := token.(string)
			if !ok {
				return ErrMalformed
			}
			if _, exists := seen[key]; exists {
				return ErrMalformed
			}
			seen[key] = struct{}{}
			if err := scanJSONValue(decoder); err != nil {
				return err
			}
		}
		end, err := decoder.Token()
		if err != nil || end != json.Delim('}') {
			return ErrMalformed
		}
	case '[':
		for decoder.More() {
			if err := scanJSONValue(decoder); err != nil {
				return err
			}
		}
		end, err := decoder.Token()
		if err != nil || end != json.Delim(']') {
			return ErrMalformed
		}
	default:
		return ErrMalformed
	}
	return nil
}
