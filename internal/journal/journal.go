// Package journal persists authenticated run checkpoints in repository Git objects.
// Audit refs must be protected from deletion and force updates. An administrator
// who erases or rewrites every GitHub anchor can defeat rollback detection; no
// repository-only protocol can detect that without an independent authority.
// An anchored code update may be recovered only from its signed previous head;
// all other branch/audit discrepancies require operator intervention.
package journal

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/githubapi"
	"github.com/JanDeDobbeleer/mint/internal/state"
)

const (
	// MaxCheckpoint bounds an opaque checkpoint before base64 encoding.
	MaxCheckpoint = 64 << 20
	// MaxChunk is the maximum size of one committed checkpoint blob.
	MaxChunk = 1 << 20
	// MaxWorkspaceFile is the maximum size of one workspace blob.
	MaxWorkspaceFile = 10 << 20
	// MaxSequence bounds the number of audit refs in one run.
	MaxSequence = 10000
	// MaxRuns and MaxListBytes bound one discovery result.
	MaxRuns      = 10000
	MaxListBytes = 256 << 20
	// MaxListAuditRefs bounds the audit-ref scan used to detect orphaned claims.
	MaxListAuditRefs = 100000
	// LeaseDuration is the duration of a newly acquired or renewed lease.
	LeaseDuration = 10 * time.Minute
)

var (
	ErrClaimed  = errors.New("journal: run already claimed")
	ErrConflict = errors.New("journal: concurrent or stale state")
	ErrInvalid  = errors.New("journal: invalid or unauthenticated state")
	ErrLease    = errors.New("journal: lease is not held")
	// ErrNotFound means GitHub returned 404 for the run ref.
	ErrNotFound = errors.New("journal: run ref not found")
	// ErrMergeConflict means GitHub could not merge the candidate.
	ErrMergeConflict = errors.New("journal: merge conflict")
	// ErrMergePending means a temporary merge ref already exists or its creation is ambiguous.
	ErrMergePending = errors.New("journal: temporary merge requires reconciliation")
	// ErrCleanup means a temporary ref or scoped request cleanup failed.
	ErrCleanup = errors.New("journal: temporary merge cleanup failed")
	// ErrCommitted means a durable mutation may have succeeded. Never retry it blindly.
	ErrCommitted = errors.New("journal: remote write committed; reload before continuing")
	ErrRemote    = errors.New("journal: remote request failed")
)

var (
	repositoryRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	shaRE        = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
	digestRE     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	runRE        = regexp.MustCompile(`^[0-9a-f]{32}$`)
	ownerRE      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
)

// API is the repository-scoped GitHub client used by the journal.
type API interface {
	Request(context.Context, string, string, any) (*githubapi.Response, error)
}

// Journal owns a private copy of its signing key.
type Journal struct {
	api        API
	key        core.Secret
	now        func() time.Time
	repository string
	owner      string
	author     state.Author
}

// Record is a verified snapshot. Callers must treat it as immutable.
type Record struct {
	Head        string
	JournalHead string
	Checkpoint  []byte
	State       state.State
	CommentID   int64
}

// File is a regular workspace file. Mode must be 100644 or 100755.
type File struct {
	Mode string
	Data []byte
}

// New constructs a journal for a repository and unique worker owner.
func New(api API, repository string, author state.Author, key core.Secret, owner string) (*Journal, error) {
	if api == nil || !repositoryRE.MatchString(repository) || author.UserID <= 0 || author.AppID < 0 ||
		key.IsZero() || !ownerRE.MatchString(owner) {
		return nil, ErrInvalid
	}
	return &Journal{api: api, repository: repository, author: author, key: core.NewSecretString(key.Reveal()), owner: owner, now: time.Now}, nil
}

// Close destroys the journal's private signing key.
func (j *Journal) Close() { j.key.Destroy() }

// Owner returns the worker identity used for lease ownership.
func (j *Journal) Owner() string { return j.owner }

// RunKey maps a run identifier to a domain-separated 32-character lowercase hex key.
func RunKey(run string) string {
	sum := sha256.Sum256([]byte("mint:run:v1\x00" + run))
	return hex.EncodeToString(sum[:16])
}

func normalizeRun(run string) string {
	if runRE.MatchString(run) {
		return run
	}
	return RunKey(run)
}

func validRun(run string) bool                 { return len(run) > 0 && len(run) <= 4096 }
func (j *Journal) path(s string) string        { return "/repos/" + j.repository + s }
func (j *Journal) updateRef(key string) string { return j.path("/git/refs/heads/mint/" + key) }

func (j *Journal) request(ctx context.Context, method, path string, body any) (*githubapi.Response, error) {
	r, err := j.api.Request(ctx, method, path, body)
	if r == nil || ((r.Status < 200 || r.Status >= 300) && (method != http.MethodGet || r.Status != http.StatusNotModified || !r.NotModified)) {
		if err != nil {
			return r, err
		}
		return r, ErrRemote
	}
	return r, err
}

func status(err error, response *githubapi.Response, code int) bool {
	var fatal interface{ NonRetryable() }
	if errors.As(err, &fatal) {
		return false
	}
	var apiErr githubapi.APIError
	return (response != nil && response.Status == code) || (errors.As(err, &apiErr) && apiErr.Status == code)
}

func remoteError(err error) error {
	var fatal interface{ NonRetryable() }
	if errors.As(err, &fatal) {
		return errors.Join(ErrRemote, githubapi.CredentialCleanupError{})
	}
	if delay, retryable := core.RetryDelay(err); retryable {
		return errors.Join(ErrRemote, core.ErrTransient{After: delay})
	}
	return ErrRemote
}

func decode(r *githubapi.Response, out any) error {
	if r == nil || len(r.Body) > 16<<20 || json.Unmarshal(r.Body, out) != nil {
		return ErrInvalid
	}
	return nil
}

func (j *Journal) head(ctx context.Context, key string) (string, error) {
	return j.refHead(ctx, "mint/"+key)
}

func (j *Journal) refHead(ctx context.Context, name string) (string, error) {
	r, err := j.request(ctx, http.MethodGet, j.path("/git/ref/heads/"+name), nil)
	if err != nil {
		if status(err, r, http.StatusNotFound) {
			return "", ErrNotFound
		}
		return "", remoteError(err)
	}
	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if decode(r, &ref) != nil || !shaRE.MatchString(ref.Object.SHA) {
		return "", ErrInvalid
	}
	return ref.Object.SHA, nil
}

// Claim creates the run ref atomically. A pre-existing or ambiguous ref is never adopted.
func (j *Journal) Claim(ctx context.Context, run, baseSHA string, issue int64, flow, configDigest string) (Record, error) {
	return j.claim(ctx, run, baseSHA, issue, flow, configDigest, "")
}

// ClaimScheduled records the trigger in the signed initial claim.
func (j *Journal) ClaimScheduled(ctx context.Context, run, baseSHA, flow, configDigest, scheduledAt string) (Record, error) {
	if !validScheduledAt(scheduledAt) {
		return Record{}, ErrInvalid
	}
	return j.claim(ctx, run, baseSHA, 0, flow, configDigest, scheduledAt)
}

func validScheduledAt(value string) bool {
	if value == "" || len(value) > len("2006-01-02T15:04:05-07:00") {
		return false
	}
	t, err := time.Parse(time.RFC3339, value)
	return err == nil && t.Format(time.RFC3339) == value
}

func (j *Journal) claim(ctx context.Context, run, baseSHA string, issue int64, flow, configDigest, scheduledAt string) (Record, error) {
	if !validRun(run) || !shaRE.MatchString(baseSHA) || issue < 0 || len(flow) == 0 || len(flow) > 256 || !digestRE.MatchString(configDigest) {
		return Record{}, ErrInvalid
	}
	key := normalizeRun(run)
	if _, err := j.head(ctx, key); err == nil {
		return Record{}, ErrClaimed
	} else if !errors.Is(err, ErrNotFound) {
		return Record{}, err
	}
	audits, err := j.listAudits(ctx, key)
	if err != nil {
		return Record{}, err
	}
	if len(audits) != 0 {
		return Record{}, ErrClaimed
	}
	s := state.State{Run: key, Base: baseSHA, Flow: flow, Issue: strconv.FormatInt(issue, 10), ScheduledAt: scheduledAt, Config: configDigest, Owner: j.owner,
		LeaseUntil: j.now().UTC().Add(LeaseDuration).Truncate(time.Second), Seq: 1, Head: baseSHA}
	base, err := j.readCommit(ctx, baseSHA)
	if err != nil {
		return Record{}, err
	}
	body, err := state.Encode(s, j.key, "")
	if err != nil || len(body) > state.MaxPayload {
		return Record{}, ErrInvalid
	}
	codeHead, cleanup, err := j.createObject(ctx, "/git/commits", map[string]any{
		"message": "Mint claim\n\n" + body + trailer(s), "tree": base.Tree.SHA, "parents": []string{baseSHA},
	})
	if err != nil {
		return Record{}, err
	}
	s.Head = codeHead
	rec, dirty, err := j.prepare(ctx, Record{State: s, Head: codeHead, JournalHead: baseSHA}, s, nil, baseSHA)
	if err != nil {
		return Record{}, err
	}
	cleanup = cleanup || dirty
	if !s.LeaseUntil.After(j.now().UTC()) {
		return Record{}, ErrLease
	}
	dirty, auditErr := j.reserveAudit(ctx, rec)
	if auditErr != nil {
		if errors.Is(auditErr, ErrConflict) {
			refs, listErr := j.listAudits(ctx, key)
			if listErr == nil && len(refs) > 0 {
				return Record{}, ErrClaimed
			}
			return Record{}, remoteError(listErr)
		}
		return rec, auditErr
	}
	cleanup = cleanup || dirty
	r, err := j.request(ctx, http.MethodPost, j.path("/git/refs"), map[string]any{"ref": "refs/heads/mint/" + key, "sha": codeHead})
	if r == nil || r.Status != http.StatusCreated {
		if status(err, r, http.StatusUnprocessableEntity) {
			return rec, errors.Join(ErrCommitted, ErrConflict)
		}
		head, headErr := j.head(ctx, key)
		if headErr != nil || head != codeHead {
			return rec, ErrCommitted
		}
		cleanup = true
	} else {
		cleanup = cleanup || err != nil
	}
	return j.postComment(ctx, rec, cleanup)
}

type gitCommit struct {
	SHA     string `json:"sha"`
	Message string `json:"message"`
	Tree    struct {
		SHA string `json:"sha"`
	} `json:"tree"`
	Parents []struct {
		SHA string `json:"sha"`
	} `json:"parents"`
}

func (j *Journal) readCommit(ctx context.Context, sha string) (gitCommit, error) {
	var c gitCommit
	if !shaRE.MatchString(sha) {
		return c, ErrInvalid
	}
	r, err := j.request(ctx, http.MethodGet, j.path("/git/commits/"+sha), nil)
	if err != nil {
		return c, remoteError(err)
	}
	if decode(r, &c) != nil || c.SHA != sha || !shaRE.MatchString(c.Tree.SHA) {
		return c, ErrInvalid
	}
	return c, nil
}

type treeEntry struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	Type string `json:"type"`
	SHA  string `json:"sha"`
}

func (j *Journal) treeEntry(ctx context.Context, tree, name string) (treeEntry, error) {
	entries, err := j.readTree(ctx, tree)
	if err != nil {
		return treeEntry{}, err
	}
	var found treeEntry
	for _, entry := range entries {
		if entry.Path == name {
			if found.Path != "" {
				return treeEntry{}, ErrInvalid
			}
			found = entry
		}
	}
	if found.Path == "" || !shaRE.MatchString(found.SHA) {
		return treeEntry{}, ErrInvalid
	}
	return found, nil
}

func (j *Journal) readTree(ctx context.Context, tree string) ([]treeEntry, error) {
	var result struct {
		Tree      []treeEntry `json:"tree"`
		Truncated bool        `json:"truncated"`
	}
	r, err := j.request(ctx, http.MethodGet, j.path("/git/trees/"+tree), nil)
	if err != nil {
		return nil, remoteError(err)
	}
	if decode(r, &result) != nil || result.Truncated || len(result.Tree) > 100000 {
		return nil, ErrInvalid
	}
	return result.Tree, nil
}

func (j *Journal) file(ctx context.Context, tree string, parts ...string) ([]byte, error) {
	for i, part := range parts {
		entry, err := j.treeEntry(ctx, tree, part)
		if err != nil {
			return nil, err
		}
		if i < len(parts)-1 {
			if entry.Type != "tree" || entry.Mode != "040000" {
				return nil, ErrInvalid
			}
			tree = entry.SHA
			continue
		}
		if entry.Type != "blob" || entry.Mode != "100644" {
			return nil, ErrInvalid
		}
		return j.readBlob(ctx, entry.SHA)
	}
	return nil, ErrInvalid
}

func (j *Journal) readBlob(ctx context.Context, sha string) ([]byte, error) {
	if !shaRE.MatchString(sha) {
		return nil, ErrInvalid
	}
	r, err := j.request(ctx, http.MethodGet, j.path("/git/blobs/"+sha), nil)
	if err != nil {
		return nil, remoteError(err)
	}
	var blob struct {
		SHA      string `json:"sha"`
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
		Size     int    `json:"size"`
	}
	if decode(r, &blob) != nil || blob.SHA != sha || blob.Encoding != "base64" || blob.Size < 0 || blob.Size > MaxChunk || len(blob.Content) > 2*MaxChunk {
		return nil, ErrInvalid
	}
	data, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(blob.Content, "\n", ""))
	if err != nil || len(data) != blob.Size {
		return nil, ErrInvalid
	}
	return data, nil
}

type manifestPayload struct {
	State        string   `json:"state"`
	Parent       string   `json:"parent"`
	PreviousCode string   `json:"previous_code"`
	Chunks       []string `json:"chunks"`
}

type manifestEnvelope struct {
	MAC     string          `json:"mac"`
	Payload manifestPayload `json:"payload"`
}

func (j *Journal) manifest(s state.State, parent, previousCode string, chunks []string) ([]byte, error) {
	body, err := state.Encode(s, j.key, "")
	if err != nil {
		return nil, ErrInvalid
	}
	payload := manifestPayload{State: body, Parent: parent, PreviousCode: previousCode, Chunks: chunks}
	content, err := json.Marshal(payload)
	if err != nil {
		return nil, ErrInvalid
	}
	mac := hmac.New(sha256.New, []byte(j.key.Reveal()))
	_, _ = mac.Write([]byte("mint:journal-manifest:v1\x00"))
	_, _ = mac.Write(content)
	data, err := json.Marshal(manifestEnvelope{Payload: payload, MAC: base64.RawURLEncoding.EncodeToString(mac.Sum(nil))})
	if err != nil || len(data) > state.MaxPayload {
		return nil, ErrInvalid
	}
	return data, nil
}

func (j *Journal) verifyManifest(data []byte) (state.State, manifestPayload, error) {
	if len(data) > state.MaxPayload {
		return state.State{}, manifestPayload{}, ErrInvalid
	}
	var envelope manifestEnvelope
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&envelope) != nil {
		return state.State{}, manifestPayload{}, ErrInvalid
	}
	if dec.Decode(new(any)) != io.EOF {
		return state.State{}, manifestPayload{}, ErrInvalid
	}
	// Re-encoding makes the MAC independent of JSON whitespace but binds all known fields.
	content, err := json.Marshal(envelope.Payload)
	if err != nil || len(envelope.Payload.Chunks) == 0 || len(envelope.Payload.Chunks) > MaxCheckpoint/MaxChunk {
		return state.State{}, manifestPayload{}, ErrInvalid
	}
	mac := hmac.New(sha256.New, []byte(j.key.Reveal()))
	_, _ = mac.Write([]byte("mint:journal-manifest:v1\x00"))
	_, _ = mac.Write(content)
	sig, err := base64.RawURLEncoding.DecodeString(envelope.MAC)
	if err != nil || !hmac.Equal(sig, mac.Sum(nil)) {
		return state.State{}, manifestPayload{}, ErrInvalid
	}
	s, err := state.Decode(envelope.Payload.State, j.key)
	if err != nil {
		return state.State{}, manifestPayload{}, ErrInvalid
	}
	return s, envelope.Payload, nil
}

func (j *Journal) readCheckpoint(ctx context.Context, tree, key string, chunks []string, digest string) ([]byte, error) {
	for _, name := range []string{".mint", "runs", key, "chunks"} {
		entry, err := j.treeEntry(ctx, tree, name)
		if err != nil {
			return nil, err
		}
		if entry.Type != "tree" || entry.Mode != "040000" {
			return nil, ErrInvalid
		}
		tree = entry.SHA
	}
	entries, err := j.readTree(ctx, tree)
	if err != nil {
		return nil, err
	}
	if len(entries) != len(chunks) {
		return nil, ErrInvalid
	}
	byName := make(map[string]treeEntry, len(entries))
	for _, entry := range entries {
		if _, ok := byName[entry.Path]; ok {
			return nil, ErrInvalid
		}
		byName[entry.Path] = entry
	}
	var checkpoint []byte
	for i, expected := range chunks {
		entry := byName[fmt.Sprintf("%03d", i)]
		if !digestRE.MatchString(expected) || entry.Mode != "100644" || entry.Type != "blob" {
			return nil, ErrInvalid
		}
		data, err := j.readBlob(ctx, entry.SHA)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != expected || (i < len(chunks)-1 && len(data) != MaxChunk) ||
			(i > 0 && len(data) == 0) || len(checkpoint)+len(data) > MaxCheckpoint {
			return nil, ErrInvalid
		}
		checkpoint = append(checkpoint, data...)
	}
	sum := sha256.Sum256(checkpoint)
	if hex.EncodeToString(sum[:]) != digest {
		return nil, ErrInvalid
	}
	return checkpoint, nil
}

func trailer(s state.State) string {
	return fmt.Sprintf("\n\nMint-Run: %s\nMint-Sequence: %d\nMint-Owner: %s", s.Run, s.Seq, s.Owner)
}

func auditName(key string, seq uint64) string {
	return fmt.Sprintf("mint-state/%s/%020d", key, seq)
}

func (j *Journal) reserveAudit(ctx context.Context, record Record) (bool, error) {
	r, err := j.request(ctx, http.MethodPost, j.path("/git/refs"), map[string]any{
		"ref": "refs/heads/" + auditName(record.State.Run, record.State.Seq), "sha": record.JournalHead,
	})
	if r != nil && r.Status == http.StatusCreated {
		return err != nil, nil
	}
	if status(err, r, http.StatusUnprocessableEntity) {
		return false, ErrConflict
	}
	return false, ErrCommitted
}

func (j *Journal) listAudits(ctx context.Context, key string) (map[uint64]string, error) {
	if !runRE.MatchString(key) {
		return nil, ErrInvalid
	}
	prefix := "refs/heads/mint-state/" + key + "/"
	target := j.path("/git/matching-refs/heads/mint-state/" + key + "/")
	next := target
	refs := make(map[uint64]string)
	for page := 0; next != ""; page++ {
		if page >= 100 {
			return nil, ErrInvalid
		}
		r, err := j.request(ctx, http.MethodGet, next, nil)
		if err != nil {
			return nil, remoteError(err)
		}
		var list []struct {
			Ref    string `json:"ref"`
			Object struct {
				SHA string `json:"sha"`
			} `json:"object"`
		}
		if decode(r, &list) != nil || len(list) > MaxSequence {
			return nil, ErrInvalid
		}
		for _, ref := range list {
			if !strings.HasPrefix(ref.Ref, prefix) || !shaRE.MatchString(ref.Object.SHA) {
				return nil, ErrInvalid
			}
			part := strings.TrimPrefix(ref.Ref, prefix)
			n, err := strconv.ParseUint(part, 10, 64)
			if err != nil || n == 0 || n > MaxSequence || part != fmt.Sprintf("%020d", n) {
				return nil, ErrInvalid
			}
			if _, found := refs[n]; found {
				return nil, ErrInvalid
			}
			refs[n] = ref.Object.SHA
		}
		if len(refs) > MaxSequence {
			return nil, ErrInvalid
		}
		next = r.Next
		if next != "" {
			u, err := url.Parse(next)
			if err != nil || u.Path != target || u.RawQuery == "" {
				return nil, ErrInvalid
			}
		}
	}
	sequence := uint64(len(refs))
	for i := uint64(1); i <= sequence; i++ {
		if refs[i] == "" {
			return nil, ErrConflict
		}
		if i > 1 {
			commit, err := j.readCommit(ctx, refs[i])
			if err != nil {
				return nil, err
			}
			if len(commit.Parents) != 1 || commit.Parents[0].SHA != refs[i-1] {
				return nil, ErrConflict
			}
		}
	}
	return refs, nil
}

func (j *Journal) comments(ctx context.Context, issue int64, key string) (state.State, int64, bool, error) {
	if issue == 0 {
		return state.State{}, 0, false, nil
	}
	next := j.path("/issues/" + strconv.FormatInt(issue, 10) + "/comments?per_page=100")
	var best state.State
	var bestID int64
	found := false
	for page := 0; next != ""; page++ {
		if page >= 100 {
			return best, 0, false, ErrInvalid
		}
		r, err := j.request(ctx, http.MethodGet, next, nil)
		if err != nil {
			return best, 0, false, remoteError(err)
		}
		var list []struct {
			App *struct {
				ID int64 `json:"id"`
			} `json:"performed_via_github_app"`
			Body string `json:"body"`
			ID   int64  `json:"id"`
			User struct {
				ID int64 `json:"id"`
			} `json:"user"`
		}
		if decode(r, &list) != nil || len(list) > 100 {
			return best, 0, false, ErrInvalid
		}
		for _, c := range list {
			app := int64(0)
			if c.App != nil {
				app = c.App.ID
			}
			s, e := state.Verify(state.Comment{ID: c.ID, Body: c.Body, AuthorID: c.User.ID, AppID: app}, j.author, key, j.key)
			if e != nil {
				continue
			}
			if c.ID <= 0 {
				return best, 0, false, ErrInvalid
			}
			if !found || s.Seq > best.Seq {
				best, bestID, found = s, c.ID, true
			} else if s.Seq == best.Seq && s.Head != best.Head {
				return best, 0, false, ErrConflict
			}
		}
		next = r.Next
		// The client validates origin; restrict pagination to the same issue endpoint too.
		if next != "" {
			u, parseErr := url.Parse(next)
			if parseErr != nil || u.Path != j.path("/issues/"+strconv.FormatInt(issue, 10)+"/comments") || u.RawQuery == "" {
				return best, 0, false, ErrInvalid
			}
		}
	}
	return best, bestID, found, nil
}

// Load verifies the ref, signed manifest, checkpoint, and any signed comment anchor.
func (j *Journal) Load(ctx context.Context, run string, issue int64, configDigest string) (Record, error) {
	if !validRun(run) || issue < 0 || !digestRE.MatchString(configDigest) {
		return Record{}, ErrInvalid
	}
	return j.loadVerified(ctx, normalizeRun(run), issue, configDigest)
}

// List discovers authenticated runs from repository refs, including expired leases.
// It returns no partial results if any validly named claim is damaged or inaccessible.
func (j *Journal) List(ctx context.Context, configDigest string) ([]Record, error) {
	if !digestRE.MatchString(configDigest) {
		return nil, ErrInvalid
	}
	target := j.path("/git/matching-refs/heads/mint/")
	next := target
	keys := make(map[string]bool)
	for page := 0; next != ""; page++ {
		if page >= 100 {
			return nil, ErrInvalid
		}
		r, err := j.request(ctx, http.MethodGet, next, nil)
		if err != nil {
			return nil, remoteError(err)
		}
		var refs []struct {
			Ref    string `json:"ref"`
			Object struct {
				SHA string `json:"sha"`
			} `json:"object"`
		}
		if decode(r, &refs) != nil || len(refs) > MaxRuns {
			return nil, ErrInvalid
		}
		for _, ref := range refs {
			const prefix = "refs/heads/mint/"
			if !strings.HasPrefix(ref.Ref, prefix) {
				return nil, ErrInvalid
			}
			key := strings.TrimPrefix(ref.Ref, prefix)
			if !runRE.MatchString(key) {
				continue
			}
			if keys[key] || !shaRE.MatchString(ref.Object.SHA) {
				return nil, fmt.Errorf("journal: run %s: %w", key, ErrInvalid)
			}
			keys[key] = true
			if len(keys) > MaxRuns {
				return nil, ErrInvalid
			}
		}
		next = r.Next
		if next != "" {
			u, err := url.Parse(next)
			if err != nil || u.Path != target || u.RawQuery == "" {
				return nil, ErrInvalid
			}
		}
	}
	if err := j.checkOrphanAudits(ctx, keys); err != nil {
		return nil, err
	}
	sorted := make([]string, 0, len(keys))
	for key := range keys {
		sorted = append(sorted, key)
	}
	sort.Strings(sorted)
	records := make([]Record, 0, len(sorted))
	total := 0
	for _, key := range sorted {
		refs, err := j.listAudits(ctx, key)
		if err != nil {
			return nil, fmt.Errorf("journal: run %s: %w", key, err)
		}
		if len(refs) == 0 {
			return nil, fmt.Errorf("journal: run %s: %w", key, ErrConflict)
		}
		_, signed, _, err := j.readManifestCommit(ctx, refs[uint64(len(refs))], key)
		if err != nil {
			return nil, fmt.Errorf("journal: run %s: %w", key, err)
		}
		issue, err := strconv.ParseInt(signed.Issue, 10, 64)
		if err != nil || issue < 0 || strconv.FormatInt(issue, 10) != signed.Issue || signed.Run != key {
			return nil, fmt.Errorf("journal: run %s: %w", key, ErrInvalid)
		}
		record, err := j.loadVerified(ctx, key, issue, configDigest)
		if err != nil {
			return nil, fmt.Errorf("journal: run %s: %w", key, err)
		}
		total += len(record.Checkpoint)
		if total > MaxListBytes {
			return nil, ErrInvalid
		}
		records = append(records, record)
	}
	return records, nil
}

func (j *Journal) checkOrphanAudits(ctx context.Context, keys map[string]bool) error {
	target := j.path("/git/matching-refs/heads/mint-state/")
	next, count := target, 0
	for page := 0; next != ""; page++ {
		if page >= 1000 {
			return ErrInvalid
		}
		r, err := j.request(ctx, http.MethodGet, next, nil)
		if err != nil {
			return remoteError(err)
		}
		var refs []struct {
			Ref string `json:"ref"`
		}
		if decode(r, &refs) != nil {
			return ErrInvalid
		}
		count += len(refs)
		if count > MaxListAuditRefs {
			return ErrInvalid
		}
		for _, ref := range refs {
			const prefix = "refs/heads/mint-state/"
			if !strings.HasPrefix(ref.Ref, prefix) {
				return ErrInvalid
			}
			parts := strings.Split(strings.TrimPrefix(ref.Ref, prefix), "/")
			if len(parts) == 0 || !runRE.MatchString(parts[0]) {
				continue
			}
			key := parts[0]
			if len(parts) != 2 {
				return fmt.Errorf("journal: run %s: %w", key, ErrInvalid)
			}
			seq, err := strconv.ParseUint(parts[1], 10, 64)
			if err != nil || seq == 0 || seq > MaxSequence || parts[1] != fmt.Sprintf("%020d", seq) {
				return fmt.Errorf("journal: run %s: %w", key, ErrInvalid)
			}
			if !keys[key] {
				return fmt.Errorf("journal: run %s: %w", key, ErrConflict)
			}
		}
		next = r.Next
		if next != "" {
			u, err := url.Parse(next)
			if err != nil || u.Path != target || u.RawQuery == "" {
				return ErrInvalid
			}
		}
	}
	return nil
}

func (j *Journal) loadVerified(ctx context.Context, key string, issue int64, configDigest string) (Record, error) {
	if !runRE.MatchString(key) {
		return Record{}, ErrInvalid
	}
	refs, err := j.listAudits(ctx, key)
	if err != nil {
		return Record{}, err
	}
	if len(refs) == 0 {
		_, err := j.head(ctx, key)
		if errors.Is(err, ErrNotFound) {
			return Record{}, ErrNotFound
		}
		if err != nil {
			return Record{}, err
		}
		return Record{}, ErrConflict
	}
	if err := j.verifyMergeRefs(ctx, key, refs); err != nil {
		return Record{}, err
	}
	seq := uint64(len(refs))
	journalHead := refs[seq]
	c, s, payload, err := j.readManifestCommit(ctx, journalHead, key)
	if err != nil {
		return Record{}, err
	}
	if s.Run != key || !shaRE.MatchString(s.Base) || s.Config != configDigest || s.Issue != strconv.FormatInt(issue, 10) ||
		(s.ScheduledAt != "" && (issue != 0 || !validScheduledAt(s.ScheduledAt))) ||
		!ownerRE.MatchString(s.Owner) || s.Seq != seq || !shaRE.MatchString(s.Head) || !shaRE.MatchString(payload.PreviousCode) ||
		len(c.Parents) != 1 || payload.Parent != c.Parents[0].SHA ||
		!strings.HasSuffix(c.Message, trailer(s)) || !digestRE.MatchString(s.Checkpoint) || s.LeaseUntil.IsZero() {
		return Record{}, ErrInvalid
	}
	if seq == 1 {
		if payload.Parent != s.Base || payload.PreviousCode != s.Base {
			return Record{}, ErrInvalid
		}
		claim, err := j.readCommit(ctx, s.Head)
		if err != nil {
			return Record{}, err
		}
		base, err := j.readCommit(ctx, s.Base)
		if err != nil {
			return Record{}, err
		}
		signed, err := state.Decode(claim.Message, j.key)
		if err != nil || len(claim.Parents) != 1 || claim.Parents[0].SHA != s.Base ||
			claim.Tree.SHA != base.Tree.SHA ||
			signed.Run != s.Run || signed.Base != s.Base || signed.Head != s.Base || signed.Seq != 1 ||
			signed.Owner != s.Owner || signed.Config != s.Config || signed.Issue != s.Issue || signed.Flow != s.Flow || signed.ScheduledAt != s.ScheduledAt ||
			!signed.LeaseUntil.Equal(s.LeaseUntil) || !strings.HasSuffix(claim.Message, trailer(s)) {
			return Record{}, ErrInvalid
		}
	} else {
		if payload.Parent != refs[seq-1] {
			return Record{}, ErrConflict
		}
		previousCommit, previous, priorPayload, err := j.readManifestCommit(ctx, refs[seq-1], key)
		if err != nil {
			return Record{}, err
		}
		if previous.Seq+1 != seq || previous.Run != key || previous.Base != s.Base ||
			previous.Config != s.Config || previous.Issue != s.Issue || previous.Flow != s.Flow || previous.ScheduledAt != s.ScheduledAt ||
			previous.Head != payload.PreviousCode || len(previousCommit.Parents) != 1 ||
			priorPayload.Parent != previousCommit.Parents[0].SHA ||
			!strings.HasSuffix(previousCommit.Message, trailer(previous)) {
			return Record{}, ErrInvalid
		}
	}
	if s.Head != payload.PreviousCode {
		code, err := j.readCommit(ctx, s.Head)
		if err != nil {
			return Record{}, err
		}
		if len(code.Parents) < 1 || len(code.Parents) > 2 || code.Parents[0].SHA != payload.PreviousCode ||
			(len(code.Parents) == 2 && !shaRE.MatchString(code.Parents[1].SHA)) {
			return Record{}, ErrConflict
		}
	}
	checkpoint, err := j.readCheckpoint(ctx, c.Tree.SHA, key, payload.Chunks, s.Checkpoint)
	if err != nil {
		return Record{}, err
	}
	comment, id, found, err := j.comments(ctx, issue, key)
	if err != nil {
		return Record{}, err
	}
	if found {
		if comment.Config != s.Config || comment.Issue != s.Issue || comment.Seq > s.Seq {
			return Record{}, ErrConflict
		}
		if comment.Seq == s.Seq {
			if !sameState(comment, s) {
				return Record{}, ErrConflict
			}
		} else {
			anchor := refs[comment.Seq]
			if anchor == "" {
				return Record{}, ErrConflict
			}
			oldCommit, oldState, oldPayload, err := j.readManifestCommit(ctx, anchor, key)
			if err != nil {
				return Record{}, err
			}
			if !sameState(comment, oldState) || len(oldCommit.Parents) != 1 || oldPayload.Parent != oldCommit.Parents[0].SHA ||
				!strings.HasSuffix(oldCommit.Message, trailer(oldState)) {
				return Record{}, ErrConflict
			}
		}
	}
	head, err := j.head(ctx, key)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return Record{}, ErrConflict
		}
		return Record{}, err
	}
	recoveredWithError := false
	if head != s.Head {
		if seq == 1 {
			return Record{}, ErrConflict
		}
		if head != payload.PreviousCode || s.Head == payload.PreviousCode {
			return Record{}, ErrConflict
		}
		r, patchErr := j.request(ctx, http.MethodPatch, j.updateRef(key), map[string]any{"sha": s.Head, "force": false})
		current, readErr := j.head(ctx, key)
		if readErr != nil || current != s.Head {
			return Record{}, errors.Join(ErrCommitted, ErrConflict)
		}
		recoveredWithError = patchErr != nil || r == nil || r.Status < 200 || r.Status >= 300
	}
	current, err := j.head(ctx, key)
	if err != nil || current != s.Head {
		return Record{}, ErrConflict
	}
	latest, err := j.listAudits(ctx, key)
	if err != nil {
		return Record{}, err
	}
	if len(latest) != len(refs) || latest[seq] != journalHead {
		return Record{}, ErrConflict
	}
	rec := Record{State: s, Head: s.Head, JournalHead: journalHead, Checkpoint: checkpoint, CommentID: id}
	if recoveredWithError {
		return rec, ErrCommitted
	}
	return rec, nil
}

func (j *Journal) readManifestCommit(ctx context.Context, head, key string) (gitCommit, state.State, manifestPayload, error) {
	c, err := j.readCommit(ctx, head)
	if err != nil {
		return c, state.State{}, manifestPayload{}, err
	}
	data, err := j.file(ctx, c.Tree.SHA, ".mint", "runs", key, "manifest")
	if err != nil {
		return c, state.State{}, manifestPayload{}, err
	}
	s, payload, err := j.verifyManifest(data)
	return c, s, payload, err
}

func (j *Journal) verifyMergeRefs(ctx context.Context, key string, audits map[uint64]string) error {
	prefix := "refs/heads/mint-merge/" + key + "/"
	target := j.path("/git/matching-refs/heads/mint-merge/" + key + "/")
	next, count := target, 0
	for page := 0; next != ""; page++ {
		if page >= 100 {
			return ErrMergePending
		}
		r, err := j.request(ctx, http.MethodGet, next, nil)
		if err != nil {
			return remoteError(err)
		}
		var refs []struct {
			Ref    string `json:"ref"`
			Object struct {
				SHA string `json:"sha"`
			} `json:"object"`
		}
		if decode(r, &refs) != nil {
			return ErrInvalid
		}
		count += len(refs)
		if count > 1000 {
			return ErrMergePending
		}
		for _, ref := range refs {
			if !strings.HasPrefix(ref.Ref, prefix) {
				return ErrInvalid
			}
			suffix := strings.TrimPrefix(ref.Ref, prefix)
			parts := strings.Split(suffix, "-")
			if len(parts) != 2 || len(parts[0]) != 20 || !runRE.MatchString(parts[1]) || !shaRE.MatchString(ref.Object.SHA) {
				return ErrMergePending
			}
			seq, err := strconv.ParseUint(parts[0], 10, 64)
			if err != nil || seq == 0 || parts[0] != fmt.Sprintf("%020d", seq) || audits[seq] == "" {
				return ErrMergePending
			}
			c, s, payload, err := j.readManifestCommit(ctx, audits[seq], key)
			if err != nil {
				return err
			}
			if s.Run != key || s.Seq != seq || !ownerRE.MatchString(s.Owner) || s.Head != ref.Object.SHA ||
				strings.TrimPrefix(ref.Ref, "refs/heads/") != mergeRefName(key, seq, s.Owner) ||
				len(c.Parents) != 1 || payload.Parent != c.Parents[0].SHA || !strings.HasSuffix(c.Message, trailer(s)) {
				return ErrMergePending
			}
			code, err := j.readCommit(ctx, s.Head)
			if err != nil {
				return err
			}
			if len(code.Parents) != 2 || code.Parents[0].SHA != payload.PreviousCode || !shaRE.MatchString(code.Parents[1].SHA) {
				return ErrMergePending
			}
		}
		next = r.Next
		if next != "" {
			u, err := url.Parse(next)
			if err != nil || u.Path != target || u.RawQuery == "" {
				return ErrInvalid
			}
		}
	}
	return nil
}

func sameState(a, b state.State) bool {
	a.Version, b.Version = 0, 0
	a.KID, b.KID = "", ""
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// Save commits the next state and checkpoint using a non-force ref update.
func (j *Journal) Save(ctx context.Context, record Record, next state.State, checkpoint []byte) (Record, error) {
	return j.save(ctx, record, next, checkpoint, nil, nil, false)
}

// SaveWorkspace commits regular-file workspace changes atomically with the checkpoint.
func (j *Journal) SaveWorkspace(ctx context.Context, record Record, next state.State, checkpoint []byte, changes map[string]File, removed []string) (Record, error) {
	return j.save(ctx, record, next, checkpoint, changes, removed, false)
}

// Renew extends a live lease without changing the checkpoint.
func (j *Journal) Renew(ctx context.Context, record Record) (Record, error) {
	next := record.State
	next.LeaseUntil = j.now().UTC().Add(LeaseDuration).Truncate(time.Second)
	return j.save(ctx, record, next, record.Checkpoint, nil, nil, false)
}

// Takeover explicitly acquires an expired lease through a non-force ref update.
func (j *Journal) Takeover(ctx context.Context, record Record) (Record, error) {
	next := record.State
	next.Owner = j.owner
	next.LeaseUntil = j.now().UTC().Add(LeaseDuration).Truncate(time.Second)
	return j.save(ctx, record, next, record.Checkpoint, nil, nil, true)
}

func (j *Journal) mergeRef(record Record) string {
	return mergeRefName(record.State.Run, record.State.Seq+1, j.owner)
}

func mergeRefName(run string, seq uint64, owner string) string {
	sum := sha256.Sum256([]byte("mint:merge-owner:v1\x00" + owner))
	return fmt.Sprintf("mint-merge/%s/%020d-%s", run, seq, hex.EncodeToString(sum[:16]))
}

// Merge merges an exact approved commit through a temporary owned ref. The bool
// is true only when the code branch is known to have advanced to the merge.
func (j *Journal) Merge(ctx context.Context, record Record, candidateHead string) (result Record, merged bool, returned error) {
	result = record
	if !shaRE.MatchString(candidateHead) {
		return record, false, ErrInvalid
	}
	if record.State.Owner != j.owner || !record.State.LeaseUntil.After(j.now().UTC()) {
		return record, false, ErrLease
	}
	if err := j.validateCurrent(ctx, record); err != nil {
		return record, false, err
	}
	if candidateHead == record.Head {
		return record, false, nil
	}
	name := j.mergeRef(record)
	owned, expected, cleanupFailure := false, record.Head, false
	defer func() {
		if !owned {
			return
		}
		if expected == "" {
			returned = errors.Join(returned, ErrMergePending)
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := j.cleanupMergeRef(cleanupCtx, name, expected); err != nil {
			cleanupFailure = true
		}
		if cleanupFailure {
			returned = errors.Join(returned, ErrCleanup)
			if merged {
				returned = errors.Join(returned, ErrCommitted)
			}
		}
	}()
	r, err := j.request(ctx, http.MethodPost, j.path("/git/refs"), map[string]any{"ref": "refs/heads/" + name, "sha": record.Head})
	if r == nil || r.Status != http.StatusCreated {
		head, headErr := j.refHead(ctx, name)
		if headErr == nil && head != "" {
			return record, false, ErrMergePending
		}
		return record, false, ErrRemote
	}
	owned = true
	cleanupFailure = err != nil
	head, err := j.refHead(ctx, name)
	if err != nil || head != record.Head {
		return record, false, ErrConflict
	}
	head, err = j.head(ctx, record.State.Run)
	if err != nil || head != record.Head {
		return record, false, ErrConflict
	}
	if !record.State.LeaseUntil.After(j.now().UTC()) {
		return record, false, ErrLease
	}
	next := record.State
	next.Seq++
	message := "Mint merge" + trailer(next)
	r, err = j.request(ctx, http.MethodPost, j.path("/merges"), map[string]any{
		"base": name, "head": candidateHead, "commit_message": message,
	})
	if status(err, r, http.StatusConflict) {
		return record, false, ErrMergeConflict
	}
	if r != nil && r.Status == http.StatusNoContent {
		cleanupFailure = cleanupFailure || err != nil
		return record, false, nil
	}
	if r == nil || r.Status != http.StatusCreated {
		expected = ""
		return record, false, errors.Join(ErrCommitted, ErrMergePending)
	}
	cleanupFailure = cleanupFailure || err != nil
	var response struct {
		SHA string `json:"sha"`
	}
	if decode(r, &response) != nil || !shaRE.MatchString(response.SHA) {
		expected = ""
		return record, false, errors.Join(ErrCommitted, ErrInvalid)
	}
	expected = response.SHA
	head, err = j.refHead(ctx, name)
	if err != nil || head != response.SHA {
		return record, false, ErrConflict
	}
	commit, err := j.readCommit(ctx, response.SHA)
	if err != nil {
		return record, false, err
	}
	if len(commit.Parents) != 2 || commit.Parents[0].SHA != record.Head || commit.Parents[1].SHA != candidateHead ||
		!strings.HasSuffix(commit.Message, trailer(next)) {
		return record, false, ErrInvalid
	}
	if !record.State.LeaseUntil.After(j.now().UTC()) {
		return record, false, ErrLease
	}
	candidate := record
	candidate.Head = response.SHA
	prepared, dirty, err := j.prepare(ctx, candidate, next, record.Checkpoint, record.Head)
	if err != nil {
		return record, false, err
	}
	if !record.State.LeaseUntil.After(j.now().UTC()) {
		return record, false, ErrLease
	}
	result, err = j.publish(ctx, record, prepared, dirty || cleanupFailure)
	if err != nil {
		head, readErr := j.head(ctx, record.State.Run)
		return result, readErr == nil && head == prepared.Head, err
	}
	return result, true, nil
}

func (j *Journal) cleanupMergeRef(ctx context.Context, name, expected string) error {
	head, err := j.refHead(ctx, name)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil || head != expected {
		return ErrCleanup
	}
	r, err := j.request(ctx, http.MethodDelete, j.path("/git/refs/heads/"+name), nil)
	if r == nil || r.Status != http.StatusNoContent || err != nil {
		return ErrCleanup
	}
	return nil
}

func (j *Journal) save(ctx context.Context, record Record, next state.State, checkpoint []byte, changes map[string]File, removed []string, takeover bool) (Record, error) {
	if len(checkpoint) > MaxCheckpoint || !runRE.MatchString(record.State.Run) || !shaRE.MatchString(record.Head) || !shaRE.MatchString(record.JournalHead) ||
		record.State.Head != record.Head || next.Run != record.State.Run || next.Config != record.State.Config ||
		next.Issue != record.State.Issue || next.Flow != record.State.Flow || next.Base != record.State.Base || next.ScheduledAt != record.State.ScheduledAt ||
		validateWorkspace(changes, removed) != nil {
		return Record{}, ErrInvalid
	}
	now := j.now().UTC()
	if takeover {
		if record.State.LeaseUntil.After(now) {
			return Record{}, ErrLease
		}
	} else if record.State.Owner != j.owner || !record.State.LeaseUntil.After(now) || next.Owner != j.owner {
		return Record{}, ErrLease
	}
	if !next.LeaseUntil.After(now) || next.LeaseUntil.After(now.Add(LeaseDuration)) {
		return Record{}, ErrLease
	}
	if err := j.validateCurrent(ctx, record); err != nil {
		return Record{}, err
	}
	next.Seq = record.State.Seq + 1
	codeHead, cleanup, err := j.prepareCode(ctx, record, next, changes, removed)
	if err != nil {
		return Record{}, err
	}
	candidate := record
	candidate.Head = codeHead
	prepared, dirty, err := j.prepare(ctx, candidate, next, checkpoint, record.Head)
	if err != nil {
		return Record{}, err
	}
	cleanup = cleanup || dirty
	if !next.LeaseUntil.After(j.now().UTC()) || (!takeover && !record.State.LeaseUntil.After(j.now().UTC())) {
		return Record{}, ErrLease
	}
	return j.publish(ctx, record, prepared, cleanup)
}

func (j *Journal) validateCurrent(ctx context.Context, record Record) error {
	if !runRE.MatchString(record.State.Run) || !shaRE.MatchString(record.Head) || !shaRE.MatchString(record.JournalHead) ||
		record.State.Head != record.Head || record.State.Seq >= MaxSequence {
		return ErrInvalid
	}
	head, err := j.head(ctx, record.State.Run)
	if err != nil {
		return err
	}
	if head != record.Head {
		return ErrConflict
	}
	issue, err := strconv.ParseInt(record.State.Issue, 10, 64)
	if err != nil || issue < 0 {
		return ErrInvalid
	}
	current, err := j.loadKey(ctx, record.State.Run, issue, record.State.Config)
	if err != nil {
		return err
	}
	if current.Head != record.Head || current.JournalHead != record.JournalHead ||
		!sameState(current.State, record.State) || !bytes.Equal(current.Checkpoint, record.Checkpoint) {
		return ErrConflict
	}
	return nil
}

func (j *Journal) publish(ctx context.Context, record, prepared Record, cleanup bool) (Record, error) {
	head, err := j.head(ctx, prepared.State.Run)
	if err != nil {
		return Record{}, err
	}
	if head != record.Head {
		return Record{}, ErrConflict
	}
	dirty, err := j.reserveAudit(ctx, prepared)
	if err != nil {
		return prepared, err
	}
	cleanup = cleanup || dirty
	var r *githubapi.Response
	var patchErr error
	if prepared.Head != record.Head {
		head, err = j.head(ctx, prepared.State.Run)
		if err != nil {
			return prepared, ErrCommitted
		}
		if head != record.Head && head != prepared.Head {
			return prepared, errors.Join(ErrCommitted, ErrConflict)
		}
		if head == record.Head {
			r, patchErr = j.request(ctx, http.MethodPatch, j.updateRef(prepared.State.Run), map[string]any{"sha": prepared.Head, "force": false})
		}
	}
	head, headErr := j.head(ctx, prepared.State.Run)
	if headErr != nil {
		return prepared, ErrCommitted
	}
	if head != prepared.Head {
		if status(patchErr, r, http.StatusConflict) || status(patchErr, r, http.StatusUnprocessableEntity) || head != record.Head {
			return prepared, errors.Join(ErrCommitted, ErrConflict)
		}
		return prepared, ErrCommitted
	}
	return j.postComment(ctx, prepared, cleanup || patchErr != nil)
}

func validateWorkspace(changes map[string]File, removed []string) error {
	if len(changes)+len(removed) > 10000 {
		return ErrInvalid
	}
	paths := make([]string, 0, len(changes)+len(removed))
	total := 0
	for name, file := range changes {
		if !safeWorkspacePath(name) || (file.Mode != "100644" && file.Mode != "100755") || len(file.Data) > MaxWorkspaceFile {
			return ErrInvalid
		}
		total += len(file.Data)
		if total > MaxCheckpoint {
			return ErrInvalid
		}
		paths = append(paths, strings.ToLower(name))
	}
	for _, name := range removed {
		if !safeWorkspacePath(name) {
			return ErrInvalid
		}
		paths = append(paths, strings.ToLower(name))
	}
	sort.Strings(paths)
	for i := 1; i < len(paths); i++ {
		if paths[i] == paths[i-1] || strings.HasPrefix(paths[i], paths[i-1]+"/") {
			return ErrInvalid
		}
	}
	return nil
}

func safeWorkspacePath(name string) bool {
	if name == "" || len(name) > 4096 || strings.ContainsAny(name, "\\:\x00") {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if part == "" || part == "." || part == ".." || strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") {
			return false
		}
		switch strings.ToLower(part) {
		case ".git", ".mint", ".mint-cache":
			return false
		}
		for _, r := range part {
			if r < 32 || r == 127 {
				return false
			}
		}
	}
	return true
}

// loadKey avoids requiring callers to retain a raw run identifier in a record.
func (j *Journal) loadKey(ctx context.Context, key string, issue int64, config string) (Record, error) {
	// Load's run key derivation is deliberately one-way, so verify through the common reader.
	return j.loadVerified(ctx, key, issue, config)
}

func (j *Journal) createObject(ctx context.Context, path string, input any) (string, bool, error) {
	r, err := j.request(ctx, http.MethodPost, j.path(path), input)
	if r == nil || r.Status != http.StatusCreated {
		return "", false, remoteError(err)
	}
	var result struct {
		SHA string `json:"sha"`
	}
	if decode(r, &result) != nil || !shaRE.MatchString(result.SHA) {
		return "", false, ErrInvalid
	}
	return result.SHA, err != nil, nil
}

func (j *Journal) prepare(ctx context.Context, record Record, next state.State, checkpoint []byte, previousCode string) (Record, bool, error) {
	if len(checkpoint) > MaxCheckpoint {
		return Record{}, false, ErrInvalid
	}
	checkpoint = append([]byte(nil), checkpoint...)
	next.Counters = cloneCounters(next.Counters)
	next.Head = record.Head
	sum := sha256.Sum256(checkpoint)
	next.Checkpoint = hex.EncodeToString(sum[:])
	base, err := j.readCommit(ctx, record.JournalHead)
	if err != nil {
		return Record{}, false, err
	}
	cleanup := false
	var chunks []string
	var chunkEntries []treeEntry
	for offset, i := 0, 0; offset < len(checkpoint) || i == 0; i++ {
		end := min(offset+MaxChunk, len(checkpoint))
		chunk := checkpoint[offset:end]
		sum := sha256.Sum256(chunk)
		chunks = append(chunks, hex.EncodeToString(sum[:]))
		sha, dirty, err := j.createObject(ctx, "/git/blobs", map[string]any{"content": base64.StdEncoding.EncodeToString(chunk), "encoding": "base64"})
		if err != nil {
			return Record{}, false, err
		}
		cleanup = cleanup || dirty
		chunkEntries = append(chunkEntries, treeEntry{Path: fmt.Sprintf("%03d", i), Mode: "100644", Type: "blob", SHA: sha})
		offset = end
	}
	manifest, err := j.manifest(next, record.JournalHead, previousCode, chunks)
	if err != nil {
		return Record{}, false, err
	}
	chunkTree, dirty, err := j.createObject(ctx, "/git/trees", map[string]any{"tree": chunkEntries})
	if err != nil {
		return Record{}, false, err
	}
	cleanup = cleanup || dirty
	manifestSHA, dirty, err := j.createObject(ctx, "/git/blobs", map[string]any{"content": base64.StdEncoding.EncodeToString(manifest), "encoding": "base64"})
	if err != nil {
		return Record{}, false, err
	}
	cleanup = cleanup || dirty
	prefix := ".mint/runs/" + next.Run + "/"
	entries := []map[string]any{
		{"path": prefix + "manifest", "mode": "100644", "type": "blob", "sha": manifestSHA},
		{"path": prefix + "chunks", "mode": "040000", "type": "tree", "sha": chunkTree},
	}
	treeSHA, dirty, err := j.createObject(ctx, "/git/trees", map[string]any{"base_tree": base.Tree.SHA, "tree": entries})
	if err != nil {
		return Record{}, false, err
	}
	cleanup = cleanup || dirty
	commitSHA, dirty, err := j.createObject(ctx, "/git/commits", map[string]any{
		"message": "Mint checkpoint" + trailer(next), "tree": treeSHA, "parents": []string{record.JournalHead},
	})
	if err != nil {
		return Record{}, false, err
	}
	cleanup = cleanup || dirty
	return Record{State: next, Head: record.Head, JournalHead: commitSHA, Checkpoint: checkpoint}, cleanup, nil
}

func (j *Journal) prepareCode(ctx context.Context, record Record, next state.State, changes map[string]File, removed []string) (string, bool, error) {
	if len(changes) == 0 && len(removed) == 0 {
		return record.Head, false, nil
	}
	base, err := j.readCommit(ctx, record.Head)
	if err != nil {
		return "", false, err
	}
	cleanup := false
	entries := make([]map[string]any, 0, len(changes)+len(removed))
	names := make([]string, 0, len(changes))
	for name := range changes {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		file := changes[name]
		data := append([]byte(nil), file.Data...)
		sha, dirty, err := j.createObject(ctx, "/git/blobs", map[string]any{"content": base64.StdEncoding.EncodeToString(data), "encoding": "base64"})
		if err != nil {
			return "", false, err
		}
		cleanup = cleanup || dirty
		entries = append(entries, map[string]any{"path": name, "mode": file.Mode, "type": "blob", "sha": sha})
	}
	removed = append([]string(nil), removed...)
	sort.Strings(removed)
	for _, name := range removed {
		entries = append(entries, map[string]any{"path": name, "mode": "100644", "type": "blob", "sha": nil})
	}
	tree, dirty, err := j.createObject(ctx, "/git/trees", map[string]any{"base_tree": base.Tree.SHA, "tree": entries})
	if err != nil {
		return "", false, err
	}
	cleanup = cleanup || dirty
	head, dirty, err := j.createObject(ctx, "/git/commits", map[string]any{"message": "Mint workspace" + trailer(next), "tree": tree, "parents": []string{record.Head}})
	if err != nil {
		return "", false, err
	}
	return head, cleanup || dirty, nil
}

func (j *Journal) postComment(ctx context.Context, result Record, cleanup bool) (Record, error) {
	issue, err := strconv.ParseInt(result.State.Issue, 10, 64)
	if err != nil || issue < 0 {
		return Record{}, ErrCommitted
	}
	if issue == 0 {
		if cleanup {
			return result, ErrCommitted
		}
		return result, nil
	}
	body, err := state.Encode(result.State, j.key, "")
	if err != nil || len(body) > state.MaxPayload {
		return Record{}, ErrCommitted
	}
	comment, commentErr := j.request(ctx, http.MethodPost, j.path("/issues/"+strconv.FormatInt(issue, 10)+"/comments"), map[string]any{"body": body})
	if comment == nil || comment.Status != http.StatusCreated {
		return result, ErrCommitted
	}
	var posted struct {
		ID int64 `json:"id"`
	}
	if decode(comment, &posted) != nil || posted.ID <= 0 {
		return result, ErrCommitted
	}
	result.CommentID = posted.ID
	if cleanup || commentErr != nil {
		return result, ErrCommitted
	}
	return result, nil
}

func cloneCounters(in map[string]int64) map[string]int64 {
	if in == nil {
		return nil
	}
	out := make(map[string]int64, len(in))
	maps.Copy(out, in)
	return out
}
