package journal

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/githubapi"
	"github.com/JanDeDobbeleer/mint/internal/state"
)

type fakeAPI struct {
	refs           map[string]string
	commits        map[string]gitCommit
	trees          map[string]map[string]treeEntry
	blobs          map[string][]byte
	raceSHA        string
	mergeMode      string
	moveTempTo     string
	comments       []fakeComment
	pageSize       int
	issueCalls     int
	refStatus      int
	serial         int
	mergeCalls     int
	deleteCalls    int
	tempReads      int
	mu             sync.Mutex
	empty422       bool
	failComment    bool
	commentCleanup bool
	racePatch      bool
	patchLost      bool
	patchBefore    bool
	cachedRead     bool
	auditLost      bool
	deleteFail     bool
	mergedTemp     bool
}

type fakeComment struct {
	App *struct {
		ID int64 `json:"id"`
	} `json:"performed_via_github_app,omitempty"`
	Body string `json:"body"`
	ID   int64  `json:"id"`
	User struct {
		ID int64 `json:"id"`
	} `json:"user"`
}

func newFake() (*fakeAPI, string) {
	f := &fakeAPI{refs: map[string]string{}, commits: map[string]gitCommit{}, trees: map[string]map[string]treeEntry{}, blobs: map[string][]byte{}}
	tree := f.id()
	f.trees[tree] = map[string]treeEntry{}
	base := f.id()
	c := gitCommit{SHA: base}
	c.Tree.SHA = tree
	f.commits[base] = c
	return f, base
}

func (f *fakeAPI) id() string { f.serial++; return fmt.Sprintf("%040x", f.serial) }
func response(code int, v any) *githubapi.Response {
	b, _ := json.Marshal(v)
	return &githubapi.Response{Status: code, Body: b}
}
func failed(code int) (*githubapi.Response, error) { return nil, githubapi.APIError{Status: code} }

func (f *fakeAPI) putTree(base string, parts []string, entry treeEntry) string {
	tree := make(map[string]treeEntry)
	maps.Copy(tree, f.trees[base])
	if len(parts) == 1 {
		if entry.SHA == "" {
			delete(tree, parts[0])
		} else {
			entry.Path = parts[0]
			tree[parts[0]] = entry
		}
	} else {
		child := tree[parts[0]]
		childSHA := f.putTree(child.SHA, parts[1:], entry)
		tree[parts[0]] = treeEntry{Path: parts[0], Mode: "040000", Type: "tree", SHA: childSHA}
	}
	id := f.id()
	f.trees[id] = tree
	return id
}

func (f *fakeAPI) Request(_ context.Context, method, path string, input any) (*githubapi.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	const prefix = "/repos/acme/mint"
	if strings.HasPrefix(path, "https://") {
		u, err := url.Parse(path)
		if err != nil {
			return nil, err
		}
		path = u.RequestURI()
	}
	path = strings.TrimPrefix(path, prefix)
	switch {
	case method == http.MethodPost && path == "/git/refs":
		body := input.(map[string]any)
		key := strings.TrimPrefix(body["ref"].(string), "refs/heads/")
		if strings.HasPrefix(key, "mint/") && f.raceSHA != "" {
			f.refs[key] = f.raceSHA
			f.raceSHA = ""
			return failed(422)
		}
		if f.empty422 || f.refs[key] != "" {
			return failed(422)
		}
		f.refs[key] = body["sha"].(string)
		if strings.HasPrefix(key, "mint-state/") && f.auditLost {
			f.auditLost = false
			return nil, errors.New("lost audit response")
		}
		return response(201, map[string]any{}), nil
	case method == http.MethodGet && strings.HasPrefix(path, "/git/ref/heads/"):
		if f.refStatus != 0 {
			return failed(f.refStatus)
		}
		key := strings.TrimPrefix(path, "/git/ref/heads/")
		if strings.HasPrefix(key, "mint-merge/") && f.mergedTemp {
			f.tempReads++
			if f.tempReads == 2 && f.moveTempTo != "" {
				f.refs[key] = f.moveTempTo
			}
		}
		if f.refs[key] == "" {
			return failed(404)
		}
		r := response(200, map[string]any{"object": map[string]string{"sha": f.refs[key]}})
		if f.cachedRead {
			r.Status, r.NotModified = http.StatusNotModified, true
		}
		return r, nil
	case method == http.MethodGet && strings.HasPrefix(path, "/git/matching-refs/heads/"):
		u, _ := url.Parse(path)
		prefix := strings.TrimPrefix(u.Path, "/git/matching-refs/heads/")
		refs := make([]map[string]any, 0)
		names := make([]string, 0)
		for name := range f.refs {
			if strings.HasPrefix(name, prefix) {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		offset := 0
		if u.Query().Get("page") != "" {
			offset, _ = strconv.Atoi(u.Query().Get("page"))
		}
		end := len(names)
		if prefix == "mint/" && f.pageSize > 0 {
			end = min(offset+f.pageSize, end)
		}
		for _, name := range names[offset:end] {
			refs = append(refs, map[string]any{"ref": "refs/heads/" + name, "object": map[string]string{"sha": f.refs[name]}})
		}
		r := response(200, refs)
		if end < len(names) {
			r.Next = "https://api.github.com/repos/acme/mint" + u.Path + "?page=" + strconv.Itoa(end)
		}
		return r, nil
	case method == http.MethodPatch && strings.HasPrefix(path, "/git/refs/heads/"):
		key := strings.TrimPrefix(path, "/git/refs/heads/")
		target := input.(map[string]any)["sha"].(string)
		if f.patchBefore {
			f.patchBefore = false
			return nil, errors.New("patch not sent")
		}
		if f.racePatch {
			f.racePatch = false
			f.refs[key] = f.id()
			return failed(422)
		}
		c := f.commits[target]
		if len(c.Parents) < 1 || c.Parents[0].SHA != f.refs[key] {
			return failed(422)
		}
		f.refs[key] = target
		if f.patchLost {
			f.patchLost = false
			return nil, errors.New("lost response")
		}
		return response(200, map[string]any{}), nil
	case method == http.MethodDelete && strings.HasPrefix(path, "/git/refs/heads/"):
		f.deleteCalls++
		if f.deleteFail {
			return failed(500)
		}
		key := strings.TrimPrefix(path, "/git/refs/heads/")
		if f.refs[key] == "" {
			return failed(404)
		}
		delete(f.refs, key)
		return response(204, nil), nil
	case method == http.MethodPost && path == "/merges":
		f.mergeCalls++
		if f.mergeMode == "conflict" {
			return failed(409)
		}
		if f.mergeMode == "noop" {
			return response(204, nil), nil
		}
		body := input.(map[string]any)
		name := body["base"].(string)
		parent := f.refs[name]
		if parent == "" {
			return failed(404)
		}
		target := body["head"].(string)
		id := f.id()
		c := gitCommit{SHA: id, Message: body["commit_message"].(string)}
		c.Tree.SHA = f.commits[parent].Tree.SHA
		c.Parents = append(c.Parents, struct {
			SHA string `json:"sha"`
		}{SHA: parent})
		if f.mergeMode == "bad-parent" {
			target = f.id()
		}
		c.Parents = append(c.Parents, struct {
			SHA string `json:"sha"`
		}{SHA: target})
		f.commits[id] = c
		f.refs[name] = id
		f.mergedTemp = true
		f.tempReads = 0
		if f.mergeMode == "ambiguous" {
			return nil, errors.New("merge response lost")
		}
		return response(201, map[string]string{"sha": id}), nil
	case method == http.MethodPost && path == "/git/blobs":
		body := input.(map[string]any)
		data, _ := base64.StdEncoding.DecodeString(body["content"].(string))
		id := f.id()
		f.blobs[id] = data
		return response(201, map[string]string{"sha": id}), nil
	case method == http.MethodGet && strings.HasPrefix(path, "/git/blobs/"):
		id := strings.TrimPrefix(path, "/git/blobs/")
		data, ok := f.blobs[id]
		if !ok {
			return failed(404)
		}
		return response(200, map[string]any{"sha": id, "encoding": "base64", "size": len(data), "content": base64.StdEncoding.EncodeToString(data)}), nil
	case method == http.MethodPost && path == "/git/trees":
		body := input.(map[string]any)
		tree, _ := body["base_tree"].(string)
		switch entries := body["tree"].(type) {
		case []treeEntry:
			for _, entry := range entries {
				tree = f.putTree(tree, strings.Split(entry.Path, "/"), entry)
			}
		case []map[string]any:
			for _, item := range entries {
				sha, _ := item["sha"].(string)
				entry := treeEntry{Path: item["path"].(string), Mode: item["mode"].(string), Type: item["type"].(string), SHA: sha}
				tree = f.putTree(tree, strings.Split(entry.Path, "/"), entry)
			}
		}
		return response(201, map[string]string{"sha": tree}), nil
	case method == http.MethodGet && strings.HasPrefix(path, "/git/trees/"):
		id := strings.TrimPrefix(path, "/git/trees/")
		tree, ok := f.trees[id]
		if !ok {
			return failed(404)
		}
		list := make([]treeEntry, 0, len(tree))
		for _, e := range tree {
			list = append(list, e)
		}
		return response(200, map[string]any{"tree": list, "truncated": false}), nil
	case method == http.MethodPost && path == "/git/commits":
		body := input.(map[string]any)
		id := f.id()
		c := gitCommit{SHA: id, Message: body["message"].(string)}
		c.Tree.SHA = body["tree"].(string)
		c.Parents = append(c.Parents, struct {
			SHA string `json:"sha"`
		}{SHA: body["parents"].([]string)[0]})
		f.commits[id] = c
		return response(201, map[string]string{"sha": id}), nil
	case method == http.MethodGet && strings.HasPrefix(path, "/git/commits/"):
		c, ok := f.commits[strings.TrimPrefix(path, "/git/commits/")]
		if !ok {
			return failed(404)
		}
		return response(200, c), nil
	case method == http.MethodGet && strings.HasPrefix(path, "/issues/"):
		f.issueCalls++
		return response(200, f.comments), nil
	case method == http.MethodPost && strings.HasPrefix(path, "/issues/"):
		f.issueCalls++
		if f.failComment {
			f.failComment = false
			return nil, errors.New("secret transport error")
		}
		c := fakeComment{ID: int64(len(f.comments) + 1), Body: input.(map[string]any)["body"].(string)}
		c.User.ID = 42
		c.App = &struct {
			ID int64 `json:"id"`
		}{ID: 99}
		f.comments = append(f.comments, c)
		if f.commentCleanup {
			f.commentCleanup = false
			return response(201, c), errors.New("cleanup failed")
		}
		return response(201, c), nil
	}
	return failed(404)
}

const config = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func setup(t *testing.T) (*fakeAPI, *Journal, string) {
	t.Helper()
	f, base := newFake()
	j, err := New(f, "acme/mint", state.Author{UserID: 42, AppID: 99}, core.NewSecretString("private-signing-key"), "worker-a")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(j.Close)
	return f, j, base
}

func claim(t *testing.T, j *Journal, base string) Record {
	t.Helper()
	r, err := j.Claim(context.Background(), "issue-1", base, 1, "review", config)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestClaimRaceAndMissingRef(t *testing.T) {
	f, a, base := setup(t)
	b, err := New(f, "acme/mint", state.Author{UserID: 42, AppID: 99}, core.NewSecretString("private-signing-key"), "worker-b")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	var wg sync.WaitGroup
	wg.Add(2)
	results := make(chan error, 2)
	for _, j := range []*Journal{a, b} {
		go func() {
			defer wg.Done()
			_, e := j.Claim(context.Background(), "race", base, 1, "review", config)
			results <- e
		}()
	}
	wg.Wait()
	close(results)
	wins, losses := 0, 0
	for err := range results {
		if err == nil {
			wins++
		} else if errors.Is(err, ErrClaimed) {
			losses++
		} else {
			t.Fatal(err)
		}
	}
	if wins != 1 || losses != 1 {
		t.Fatalf("wins %d losses %d", wins, losses)
	}
	f.empty422 = true
	if _, err := a.Claim(context.Background(), "missing", base, 1, "review", config); !errors.Is(err, ErrRemote) {
		t.Fatalf("missing ref: %v", err)
	}
}

func TestSaveRecoverAndTampering(t *testing.T) {
	f, j, base := setup(t)
	r := claim(t, j, base)
	next := r.State
	next.Stage = "execute"
	next.Counters = map[string]int64{"calls": 1}
	payload := []byte("opaque checkpoint")
	saved, err := j.Save(context.Background(), r, next, payload)
	if err != nil {
		t.Fatal(err)
	}
	payload[0] = 'X'
	next.Counters["calls"] = 10
	loaded, err := j.Load(context.Background(), "issue-1", 1, config)
	if err != nil || string(loaded.Checkpoint) != "opaque checkpoint" || loaded.State.Counters["calls"] != 1 || loaded.Head != saved.Head {
		t.Fatalf("load: %+v %v", loaded, err)
	}
	if _, err := j.Save(context.Background(), r, r.State, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale: %v", err)
	}
	if _, err := j.Load(context.Background(), "issue-1", 1, strings.Repeat("b", 64)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("config: %v", err)
	}
	f.comments = nil
	if _, err := j.Load(context.Background(), "issue-1", 1, config); err != nil {
		t.Fatalf("deleted comments: %v", err)
	}
	c := f.commits[saved.JournalHead]
	dir := f.trees[c.Tree.SHA][".mint"].SHA
	dir = f.trees[dir]["runs"].SHA
	dir = f.trees[dir][RunKey("issue-1")].SHA
	dir = f.trees[dir]["chunks"].SHA
	blob := f.trees[dir]["000"].SHA
	f.blobs[blob] = []byte("tampered")
	if _, err := j.Load(context.Background(), "issue-1", 1, config); !errors.Is(err, ErrInvalid) {
		t.Fatalf("tamper: %v", err)
	}
}

func TestForgedCommentsAndStaleAnchor(t *testing.T) {
	f, j, base := setup(t)
	r := claim(t, j, base)
	forged := f.comments[0]
	forged.ID = 2
	forged.User.ID = 101
	forged.Body = strings.Replace(forged.Body, ".", ".x", 1)
	f.comments = append(f.comments, forged)
	badSignature := forged
	badSignature.User.ID = 42
	badSignature.ID = 4
	f.comments = append(f.comments, badSignature)
	badApp := f.comments[0]
	badApp.ID = 5
	badApp.App = &struct {
		ID int64 `json:"id"`
	}{ID: 100}
	f.comments = append(f.comments, badApp)
	if _, err := j.Load(context.Background(), "issue-1", 1, config); err != nil {
		t.Fatal(err)
	}
	// A valid signed later state on the same issue prevents replay of the current ref.
	later := r.State
	later.Seq += 3
	body, _ := state.Encode(later, j.key, "")
	forged.User.ID = 42
	forged.ID = 3
	forged.Body = body
	f.comments = append(f.comments, forged)
	if _, err := j.Load(context.Background(), "issue-1", 1, config); !errors.Is(err, ErrConflict) {
		t.Fatalf("replay: %v", err)
	}
}

func TestCASAndCommentFailures(t *testing.T) {
	f, j, base := setup(t)
	r := claim(t, j, base)
	f.failComment = true
	if _, err := j.Save(context.Background(), r, r.State, []byte("saved")); !errors.Is(err, ErrCommitted) {
		t.Fatalf("failed comment: %v", err)
	}
	r, err := j.Load(context.Background(), "issue-1", 1, config)
	if err != nil || string(r.Checkpoint) != "saved" {
		t.Fatalf("recover: %v", err)
	}
	f.commentCleanup = true
	if _, err := j.Save(context.Background(), r, r.State, []byte("new")); !errors.Is(err, ErrCommitted) {
		t.Fatalf("cleanup: %v", err)
	}
	r, err = j.Load(context.Background(), "issue-1", 1, config)
	if err != nil {
		t.Fatal(err)
	}
	f.patchLost = true
	if _, err := j.SaveWorkspace(context.Background(), r, r.State, []byte("lost response"), map[string]File{"x": {Mode: "100644"}}, nil); !errors.Is(err, ErrCommitted) {
		t.Fatalf("ambiguous patch: %v", err)
	}
	f.cachedRead = true
	r, err = j.Load(context.Background(), "issue-1", 1, config)
	if err != nil || string(r.Checkpoint) != "lost response" {
		t.Fatalf("cached recovery: %v", err)
	}
	f.racePatch = true
	if _, err := j.SaveWorkspace(context.Background(), r, r.State, nil, map[string]File{"y": {Mode: "100644"}}, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("cas: %v", err)
	}
}

func TestLeaseTakeover(t *testing.T) {
	f, a, base := setup(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	r := claim(t, a, base)
	waiting := r.State
	waiting.Stage = "input_required"
	var err error
	r, err = a.Save(context.Background(), r, waiting, []byte("checkpoint"))
	if err != nil {
		t.Fatal(err)
	}
	if r.State.Owner != a.Owner() {
		t.Fatal("claim owner differs from journal owner")
	}
	if _, err := a.Takeover(context.Background(), r); !errors.Is(err, ErrLease) {
		t.Fatalf("own live lease takeover: %v", err)
	}
	r, err = a.Renew(context.Background(), r)
	if err != nil {
		t.Fatalf("own live lease renewal: %v", err)
	}
	b, _ := New(f, "acme/mint", state.Author{UserID: 42, AppID: 99}, core.NewSecretString("private-signing-key"), "worker-b")
	defer b.Close()
	b.now = func() time.Time { return now }
	if _, err := b.Takeover(context.Background(), r); !errors.Is(err, ErrLease) {
		t.Fatalf("live lease: %v", err)
	}

	now = now.Add(LeaseDuration)
	r, err = b.Load(context.Background(), "issue-1", 1, config)
	if err != nil || r.State.Stage != "input_required" {
		t.Fatalf("load expired waiting run: %v", err)
	}
	taken, err := b.Takeover(context.Background(), r)
	if err != nil || taken.State.Owner != "worker-b" {
		t.Fatalf("takeover: %v", err)
	}
	if string(taken.Checkpoint) != "checkpoint" || taken.State.Stage != "input_required" || taken.Head != r.Head || taken.JournalHead == r.JournalHead {
		t.Fatal("takeover changed checkpoint or stage")
	}

	if _, err := a.Save(context.Background(), r, r.State, nil); !errors.Is(err, ErrLease) {
		t.Fatalf("old lease: %v", err)
	}

}

func TestBaselineBinding(t *testing.T) {
	f, j, base := setup(t)
	record := claim(t, j, base)
	if record.State.Base != base {
		t.Fatal("claim omitted baseline")
	}
	loaded, err := j.Load(context.Background(), "issue-1", 1, config)
	if err != nil || loaded.State.Base != base {
		t.Fatalf("load baseline: %v", err)
	}
	next := loaded.State
	next.Base = strings.Repeat("a", 40)
	if _, err := j.SaveWorkspace(context.Background(), loaded, next, nil, nil, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("modified workspace baseline: %v", err)
	}
	if _, err := j.Save(context.Background(), loaded, next, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("modified checkpoint baseline: %v", err)
	}
	c := f.commits[record.JournalHead]
	dir := f.trees[c.Tree.SHA][".mint"].SHA
	dir = f.trees[dir]["runs"].SHA
	dir = f.trees[dir][record.State.Run].SHA
	blob := f.trees[dir]["manifest"].SHA
	var envelope manifestEnvelope
	if err := json.Unmarshal(f.blobs[blob], &envelope); err != nil {
		t.Fatal(err)
	}
	s, err := state.Decode(envelope.Payload.State, j.key)
	if err != nil {
		t.Fatal(err)
	}
	s.Base = "not-a-sha"
	f.blobs[blob], err = j.manifest(s, envelope.Payload.Parent, envelope.Payload.PreviousCode, envelope.Payload.Chunks)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := j.Load(context.Background(), "issue-1", 1, config); !errors.Is(err, ErrInvalid) {
		t.Fatalf("malformed signed baseline: %v", err)
	}
}

func TestScheduledRunWithoutIssue(t *testing.T) {
	f, j, base := setup(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	j.now = func() time.Time { return now }
	f.failComment = true
	rec, err := j.Claim(context.Background(), "schedule", base, 0, "review", config)
	if err != nil || rec.State.Issue != "0" || rec.State.Base != base || rec.CommentID != 0 {
		t.Fatalf("scheduled claim: %v", err)
	}
	next := rec.State
	next.Stage = "execute"
	rec, err = j.SaveWorkspace(context.Background(), rec, next, []byte("scheduled"), map[string]File{"work": {Data: []byte("delta"), Mode: "100644"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	rec, err = j.Load(context.Background(), "schedule", 0, config)
	if err != nil || rec.State.Stage != "execute" || rec.State.Base != base || string(rec.Checkpoint) != "scheduled" {
		t.Fatalf("scheduled load: %v", err)
	}
	rec, err = j.Renew(context.Background(), rec)
	if err != nil {
		t.Fatalf("scheduled renew: %v", err)
	}
	now = now.Add(LeaseDuration)
	rec, err = j.Load(context.Background(), "schedule", 0, config)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := j.Takeover(context.Background(), rec); err != nil {
		t.Fatalf("scheduled takeover: %v", err)
	}
	if f.issueCalls != 0 {
		t.Fatalf("scheduled run made %d issue requests", f.issueCalls)
	}
	if _, err := j.Load(context.Background(), "schedule", -1, config); !errors.Is(err, ErrInvalid) {
		t.Fatalf("negative issue: %v", err)
	}
}

func TestScheduledClaimPersistsImmutableTrigger(t *testing.T) {
	_, j, base := setup(t)
	for _, invalid := range []string{"", "2026-01-01", "2026-01-01T00:00:00.1Z", "2026-01-01T00:00:00+00:00"} {
		_, err := j.ClaimScheduled(t.Context(), "invalid", base, "review", config, invalid)
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid trigger %q: %v", invalid, err)
		}
	}
	const trigger = "2026-01-01T01:00:00+01:00"
	rec, err := j.ClaimScheduled(t.Context(), "scheduled", base, "review", config, trigger)
	if err != nil {
		t.Fatal(err)
	}
	rec, err = j.Load(t.Context(), "scheduled", 0, config)
	if err != nil || rec.State.ScheduledAt != trigger {
		t.Fatalf("load scheduled trigger: %q, %v", rec.State.ScheduledAt, err)
	}
	next := rec.State
	next.ScheduledAt = "2026-01-02T01:00:00+01:00"
	if _, err := j.SaveWorkspace(t.Context(), rec, next, nil, nil, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("modified trigger: %v", err)
	}
	rec, err = j.Renew(t.Context(), rec)
	if err != nil || rec.State.ScheduledAt != trigger {
		t.Fatalf("renew scheduled trigger: %q, %v", rec.State.ScheduledAt, err)
	}
}

func TestScheduledTriggerCannotChangeInSignedHistory(t *testing.T) {
	for _, renew := range []bool{false, true} {
		t.Run(strconv.FormatBool(renew), func(t *testing.T) {
			f, j, base := setup(t)
			rec, err := j.ClaimScheduled(t.Context(), "scheduled", base, "review", config, "2026-01-01T00:00:00Z")
			if err != nil {
				t.Fatal(err)
			}
			if renew {
				rec, err = j.Renew(t.Context(), rec)
				if err != nil {
					t.Fatal(err)
				}
			}
			c := f.commits[rec.JournalHead]
			dir := f.trees[c.Tree.SHA][".mint"].SHA
			dir = f.trees[dir]["runs"].SHA
			dir = f.trees[dir][rec.State.Run].SHA
			blob := f.trees[dir]["manifest"].SHA
			var envelope manifestEnvelope
			if err := json.Unmarshal(f.blobs[blob], &envelope); err != nil {
				t.Fatal(err)
			}
			s, err := state.Decode(envelope.Payload.State, j.key)
			if err != nil {
				t.Fatal(err)
			}
			s.ScheduledAt = "2026-01-02T00:00:00Z"
			f.blobs[blob], err = j.manifest(s, envelope.Payload.Parent, envelope.Payload.PreviousCode, envelope.Payload.Chunks)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := j.Load(t.Context(), "scheduled", 0, config); !errors.Is(err, ErrInvalid) {
				t.Fatalf("changed signed trigger: %v", err)
			}
		})
	}
}

func TestNormalizedRunKey(t *testing.T) {
	f, j, base := setup(t)
	key := RunKey("acme/mint:review:1")
	if len(key) != 32 || !runRE.MatchString(key) {
		t.Fatalf("run key %q", key)
	}
	rec, err := j.Claim(context.Background(), key, base, 1, "review", config)
	if err != nil || rec.State.Run != key || f.refs["mint/"+key] != rec.Head || f.refs[auditName(key, 1)] != rec.JournalHead {
		t.Fatalf("claim normalized key: %v", err)
	}
	rec, err = j.Load(context.Background(), key, 1, config)
	if err != nil || rec.State.Run != key {
		t.Fatalf("load normalized key: %v", err)
	}
	rec, err = j.Save(context.Background(), rec, rec.State, []byte("checkpoint"))
	if err != nil || rec.State.Run != key || f.refs[auditName(key, 2)] != rec.JournalHead {
		t.Fatalf("save normalized key: %v", err)
	}
	loaded, err := j.Load(context.Background(), "acme/mint:review:1", 1, config)
	if err != nil || loaded.State.Run != key || loaded.Head != rec.Head {
		t.Fatalf("load original identifier: %v", err)
	}
}

func TestClaimDoesNotStealRacingRef(t *testing.T) {
	f, j, base := setup(t)
	f.raceSHA = base
	_, err := j.Claim(context.Background(), "race-existing", base, 1, "review", config)
	if !errors.Is(err, ErrCommitted) || !errors.Is(err, ErrConflict) {
		t.Fatalf("racing branch: %v", err)
	}
	if _, err := j.Load(context.Background(), "race-existing", 1, config); !errors.Is(err, ErrConflict) {
		t.Fatalf("racing branch load: %v", err)
	}
	if f.refs["mint/"+RunKey("race-existing")] != base {
		t.Fatal("claim stole the racing ref")
	}
}

func makeCandidate(f *fakeAPI, base string) string {
	id := f.id()
	c := gitCommit{SHA: id}
	c.Tree.SHA = f.commits[base].Tree.SHA
	f.commits[id] = c
	return id
}

func TestMergeTwoParentsAndRenew(t *testing.T) {
	f, j, base := setup(t)
	rec := claim(t, j, base)
	candidate := makeCandidate(f, base)
	merged, changed, err := j.Merge(context.Background(), rec, candidate)
	if err != nil || !changed || merged.Head == rec.Head || merged.JournalHead == rec.JournalHead {
		t.Fatalf("merge: %v", err)
	}
	c := f.commits[merged.Head]
	if len(c.Parents) != 2 || c.Parents[0].SHA != rec.Head || c.Parents[1].SHA != candidate ||
		f.refs["mint/"+rec.State.Run] != merged.Head || f.refs[auditName(rec.State.Run, 2)] != merged.JournalHead {
		t.Fatal("merge commit not anchored")
	}
	if f.refs[j.mergeRef(rec)] != "" || f.deleteCalls != 1 {
		t.Fatal("temporary ref not removed")
	}
	loaded, err := j.Load(context.Background(), "issue-1", 1, config)
	if err != nil || loaded.Head != merged.Head {
		t.Fatalf("load merge: %v", err)
	}
	renewed, err := j.Renew(context.Background(), loaded)
	if err != nil || renewed.Head != merged.Head || renewed.JournalHead == merged.JournalHead {
		t.Fatalf("renew: %v", err)
	}
}

func TestMergeConflictNoopAndBadParent(t *testing.T) {
	for _, mode := range []string{"conflict", "noop", "bad-parent"} {
		t.Run(mode, func(t *testing.T) {
			f, j, base := setup(t)
			rec := claim(t, j, base)
			f.mergeMode = mode
			got, changed, err := j.Merge(context.Background(), rec, makeCandidate(f, base))
			switch mode {
			case "conflict":
				if !errors.Is(err, ErrMergeConflict) {
					t.Fatalf("conflict: %v", err)
				}
			case "noop":
				if err != nil {
					t.Fatalf("noop: %v", err)
				}
			case "bad-parent":
				if !errors.Is(err, ErrInvalid) {
					t.Fatalf("parents: %v", err)
				}
			}
			if changed || got.Head != rec.Head || f.refs["mint/"+rec.State.Run] != rec.Head ||
				f.refs[j.mergeRef(rec)] != "" || f.refs[auditName(rec.State.Run, 2)] != "" {
				t.Fatal("unexpected branch mutation")
			}
		})
	}
}

func TestMergeTemporaryOwnershipAndCleanup(t *testing.T) {
	t.Run("foreign ref", func(t *testing.T) {
		f, j, base := setup(t)
		rec := claim(t, j, base)
		name := j.mergeRef(rec)
		foreign := f.id()
		f.refs[name] = foreign
		if _, _, err := j.Merge(context.Background(), rec, makeCandidate(f, base)); !errors.Is(err, ErrMergePending) {
			t.Fatalf("collision: %v", err)
		}
		if f.deleteCalls != 0 || f.refs[name] != foreign || f.mergeCalls != 0 {
			t.Fatal("foreign ref mutated")
		}
	})
	t.Run("moved ref", func(t *testing.T) {
		f, j, base := setup(t)
		rec := claim(t, j, base)
		moved := f.id()
		f.moveTempTo = moved
		updated, changed, err := j.Merge(context.Background(), rec, makeCandidate(f, base))
		if !changed || !errors.Is(err, ErrCleanup) || !errors.Is(err, ErrCommitted) {
			t.Fatalf("cleanup: %v", err)
		}
		if f.refs[j.mergeRef(rec)] != moved || f.deleteCalls != 0 || f.refs["mint/"+rec.State.Run] != updated.Head {
			t.Fatal("moved temporary ref deleted or code lost")
		}
		if _, err := j.Load(context.Background(), "issue-1", 1, config); !errors.Is(err, ErrMergePending) {
			t.Fatalf("moved ref must block: %v", err)
		}
	})
}

func TestMergeAmbiguousAndAnchoredRecovery(t *testing.T) {
	t.Run("ambiguous temporary merge", func(t *testing.T) {
		f, j, base := setup(t)
		rec := claim(t, j, base)
		candidate := makeCandidate(f, base)
		f.mergeMode = "ambiguous"
		_, changed, err := j.Merge(context.Background(), rec, candidate)
		if changed || !errors.Is(err, ErrCommitted) || !errors.Is(err, ErrMergePending) {
			t.Fatalf("ambiguous: %v", err)
		}
		if f.refs["mint/"+rec.State.Run] != rec.Head || f.refs[j.mergeRef(rec)] == "" || f.deleteCalls != 0 {
			t.Fatal("ambiguous merge changed code or removed evidence")
		}
		if _, err := j.Load(context.Background(), "issue-1", 1, config); !errors.Is(err, ErrMergePending) {
			t.Fatalf("load pending: %v", err)
		}
		if _, _, err := j.Merge(context.Background(), rec, candidate); !errors.Is(err, ErrMergePending) || f.mergeCalls != 1 {
			t.Fatalf("retry: %v", err)
		}
	})
	t.Run("anchored merge recovery", func(t *testing.T) {
		f, j, base := setup(t)
		rec := claim(t, j, base)
		candidate := makeCandidate(f, base)
		f.patchBefore = true
		f.deleteFail = true
		staged, changed, err := j.Merge(context.Background(), rec, candidate)
		if changed || !errors.Is(err, ErrCommitted) || !errors.Is(err, ErrCleanup) || f.refs["mint/"+rec.State.Run] != rec.Head {
			t.Fatalf("partial update: %v", err)
		}
		recovered, err := j.Load(context.Background(), "issue-1", 1, config)
		if err != nil || recovered.Head != staged.Head || recovered.JournalHead != staged.JournalHead || f.mergeCalls != 1 {
			t.Fatalf("recovery: %v", err)
		}
	})
}

func TestListDiscoversAndRejectsDamage(t *testing.T) {
	f, j, base := setup(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	j.now = func() time.Time { return now }
	one, err := j.Claim(context.Background(), "one", base, 1, "review", config)
	if err != nil {
		t.Fatal(err)
	}
	two, err := j.Claim(context.Background(), "two", base, 0, "scheduled", config)
	if err != nil {
		t.Fatal(err)
	}
	f.comments = nil
	f.refs["mint/unrelated-name"] = base
	f.pageSize = 1
	now = now.Add(LeaseDuration)
	records, err := j.List(context.Background(), config)
	if err != nil || len(records) != 2 {
		t.Fatalf("list: %v, count %d", err, len(records))
	}
	found := map[string]Record{}
	for _, record := range records {
		found[record.State.Run] = record
	}
	if found[one.State.Run].JournalHead != one.JournalHead || found[two.State.Run].State.Issue != "0" ||
		found[one.State.Run].State.LeaseUntil.After(now) {
		t.Fatal("missing or incorrect discovered record")
	}
	delete(f.refs, auditName(two.State.Run, 1))
	if _, err := j.List(context.Background(), config); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), two.State.Run) {
		t.Fatalf("damaged claim: %v", err)
	}
	f.refs[auditName(two.State.Run, 1)] = two.JournalHead
	delete(f.refs, "mint/"+one.State.Run)
	if _, err := j.List(context.Background(), config); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), one.State.Run) {
		t.Fatalf("orphaned audit: %v", err)
	}
}

func TestRepeatedCommentFailuresRecover(t *testing.T) {
	f, j, base := setup(t)
	rec := claim(t, j, base)
	f.failComment = true
	if _, err := j.Save(context.Background(), rec, rec.State, []byte("first")); !errors.Is(err, ErrCommitted) {
		t.Fatal(err)
	}
	rec, err := j.Load(context.Background(), "issue-1", 1, config)
	if err != nil {
		t.Fatal(err)
	}
	f.failComment = true
	if _, err := j.Save(context.Background(), rec, rec.State, []byte("second")); !errors.Is(err, ErrCommitted) {
		t.Fatal(err)
	}
	rec, err = j.Load(context.Background(), "issue-1", 1, config)
	if err != nil || string(rec.Checkpoint) != "second" {
		t.Fatalf("recover: %v", err)
	}
}

func TestLoadMissingRef(t *testing.T) {
	f, j, _ := setup(t)
	if _, err := j.Load(context.Background(), "missing", 1, config); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing ref: %v", err)
	}
	f.refStatus = http.StatusForbidden
	if _, err := j.Load(context.Background(), "missing", 1, config); !errors.Is(err, ErrRemote) {
		t.Fatalf("remote failure: %v", err)
	}
}

func TestBoundsAndTrailers(t *testing.T) {
	f, j, base := setup(t)
	r := claim(t, j, base)
	if _, err := j.Save(context.Background(), r, r.State, make([]byte, MaxCheckpoint+1)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("oversized checkpoint: %v", err)
	}
	c := f.commits[r.JournalHead]
	c.Message += "\nMint-Owner: attacker"
	f.commits[r.JournalHead] = c
	if _, err := j.Load(context.Background(), "issue-1", 1, config); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid trailer: %v", err)
	}
}

func TestInitialCommentFailureRecovers(t *testing.T) {
	f, j, base := setup(t)
	f.failComment = true
	r, err := j.Claim(context.Background(), "issue-1", base, 1, "review", config)
	if !errors.Is(err, ErrCommitted) || r.Head == "" {
		t.Fatalf("claim: %v", err)
	}
	loaded, err := j.Load(context.Background(), "issue-1", 1, config)
	if err != nil || loaded.Head != r.Head || loaded.State.Seq != 1 {
		t.Fatalf("load: %v", err)
	}
}

func TestLargeCheckpointAndChunkIntegrity(t *testing.T) {
	f, j, base := setup(t)
	r := claim(t, j, base)
	data := make([]byte, MaxCheckpoint)
	for i := range data {
		data[i] = byte(i*31 + i/MaxChunk)
	}
	saved, err := j.Save(context.Background(), r, r.State, data)
	if err != nil {
		t.Fatal(err)
	}
	got, err := j.Load(context.Background(), "issue-1", 1, config)
	if err != nil || !bytes.Equal(data, got.Checkpoint) {
		t.Fatalf("large checkpoint: %v", err)
	}
	c := f.commits[saved.JournalHead]
	dir := f.trees[c.Tree.SHA][".mint"].SHA
	dir = f.trees[dir]["runs"].SHA
	dir = f.trees[dir][RunKey("issue-1")].SHA
	dir = f.trees[dir]["chunks"].SHA
	blob := f.trees[dir]["063"].SHA
	f.blobs[blob][0] ^= 1
	if _, err := j.Load(context.Background(), "issue-1", 1, config); !errors.Is(err, ErrInvalid) {
		t.Fatalf("tamper: %v", err)
	}
}

func TestWorkspaceAtomicityAndPaths(t *testing.T) {
	f, j, base := setup(t)
	r := claim(t, j, base)
	changes := map[string]File{"src/main.go": {Data: []byte("one"), Mode: "100644"}, "script": {Data: []byte("run"), Mode: "100755"}}
	saved, err := j.SaveWorkspace(context.Background(), r, r.State, []byte("cp1"), changes, nil)
	if err != nil {
		t.Fatal(err)
	}
	changes["src/main.go"].Data[0] = 'X'
	root := f.trees[f.commits[saved.Head].Tree.SHA]
	src := f.trees[root["src"].SHA]
	if string(f.blobs[src["main.go"].SHA]) != "one" || root["script"].Mode != "100755" {
		t.Fatal("workspace not committed")
	}
	next, err := j.SaveWorkspace(context.Background(), saved, saved.State, []byte("cp2"), map[string]File{"src/main.go": {Data: []byte("two"), Mode: "100644"}}, []string{"script"})
	if err != nil {
		t.Fatal(err)
	}
	root = f.trees[f.commits[next.Head].Tree.SHA]
	if _, ok := root["script"]; ok {
		t.Fatal("file not removed")
	}
	if string(f.blobs[f.trees[root["src"].SHA]["main.go"].SHA]) != "two" || string(next.Checkpoint) != "cp2" {
		t.Fatal("workspace and checkpoint diverged")
	}
	for _, path := range []string{".git/config", "x/.MINT/y", ".mint-cache/x", "../bad", "a\\b", "foo/../x", "x//y"} {
		if _, err := j.SaveWorkspace(context.Background(), next, next.State, nil, map[string]File{path: {Mode: "100644"}}, nil); !errors.Is(err, ErrInvalid) {
			t.Fatalf("path %q: %v", path, err)
		}
	}
	if _, err := j.SaveWorkspace(context.Background(), next, next.State, nil, map[string]File{"x": {Mode: "120000"}}, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := j.SaveWorkspace(context.Background(), next, next.State, nil, map[string]File{"X": {Mode: "100644"}}, []string{"x"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("duplicate: %v", err)
	}
}

func TestAuditRejectsRollbackAndGaps(t *testing.T) {
	f, j, base := setup(t)
	first := claim(t, j, base)
	second, err := j.SaveWorkspace(context.Background(), first, first.State, nil, map[string]File{"one": {Mode: "100644"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	third, err := j.SaveWorkspace(context.Background(), second, second.State, nil, map[string]File{"two": {Mode: "100644"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.comments = nil
	key := RunKey("issue-1")
	f.refs["mint/"+key] = first.Head
	if _, err := j.Load(context.Background(), "issue-1", 1, config); !errors.Is(err, ErrConflict) {
		t.Fatalf("rollback: %v", err)
	}
	f.refs["mint/"+key] = third.Head
	delete(f.refs, auditName(key, 1))
	if _, err := j.Load(context.Background(), "issue-1", 1, config); !errors.Is(err, ErrConflict) {
		t.Fatalf("audit gap: %v", err)
	}
}

func TestAmbiguousAuditFailsClosed(t *testing.T) {
	f, j, base := setup(t)
	r := claim(t, j, base)
	f.auditLost = true
	if _, err := j.Save(context.Background(), r, r.State, []byte("executed")); !errors.Is(err, ErrCommitted) {
		t.Fatalf("lost audit response: %v", err)
	}
	loaded, err := j.Load(context.Background(), "issue-1", 1, config)
	if err != nil || string(loaded.Checkpoint) != "executed" || loaded.Head != r.Head || loaded.JournalHead == r.JournalHead {
		t.Fatalf("anchored state recovery: %v", err)
	}
}

func TestMetadataOnlyPreservesCodeHead(t *testing.T) {
	f, j, base := setup(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	j.now = func() time.Time { return now }
	rec := claim(t, j, base)
	code := rec.Head
	previousJournal := rec.JournalHead
	next := rec.State
	next.Stage = "input_required"
	var err error
	rec, err = j.Save(context.Background(), rec, next, []byte("parked"))
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		now = now.Add(time.Minute)
		rec, err = j.Renew(context.Background(), rec)
		if err != nil {
			t.Fatal(err)
		}
		if rec.Head != code || rec.JournalHead == previousJournal || f.refs["mint/"+rec.State.Run] != code ||
			f.refs[auditName(rec.State.Run, rec.State.Seq)] != rec.JournalHead || string(rec.Checkpoint) != "parked" {
			t.Fatal("metadata update changed code or lost journal")
		}
		previousJournal = rec.JournalHead
	}
	loaded, err := j.Load(context.Background(), "issue-1", 1, config)
	if err != nil || loaded.Head != code || loaded.JournalHead != rec.JournalHead || loaded.State.Seq != rec.State.Seq {
		t.Fatalf("load parked state: %v", err)
	}
	tampered := rec
	tampered.Checkpoint = []byte("different")
	if _, err := j.Renew(context.Background(), tampered); !errors.Is(err, ErrConflict) {
		t.Fatalf("renew modified checkpoint: %v", err)
	}
}

func TestRecoverAnchoredCodeUpdate(t *testing.T) {
	f, j, base := setup(t)
	rec := claim(t, j, base)
	old := rec.Head
	f.patchBefore = true
	staged, err := j.SaveWorkspace(context.Background(), rec, rec.State, []byte("finished"), map[string]File{"answer": {Data: []byte("result"), Mode: "100644"}}, nil)
	if !errors.Is(err, ErrCommitted) || staged.Head == old || f.refs["mint/"+rec.State.Run] != old {
		t.Fatalf("expected partial update: %v", err)
	}
	recovered, err := j.Load(context.Background(), "issue-1", 1, config)
	if err != nil || recovered.Head != staged.Head || recovered.JournalHead != staged.JournalHead ||
		string(recovered.Checkpoint) != "finished" || f.refs["mint/"+rec.State.Run] != staged.Head {
		t.Fatalf("recovery: %v", err)
	}
	root := f.trees[f.commits[recovered.Head].Tree.SHA]
	if string(f.blobs[root["answer"].SHA]) != "result" {
		t.Fatal("workspace not recovered")
	}
}
