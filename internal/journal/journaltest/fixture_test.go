package journaltest_test

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/githubapi"
	"github.com/JanDeDobbeleer/mint/internal/journal"
	"github.com/JanDeDobbeleer/mint/internal/journal/journaltest"
	"github.com/JanDeDobbeleer/mint/internal/source"
	"github.com/JanDeDobbeleer/mint/internal/state"
)

const config = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestSourceJournalAndMerge(t *testing.T) {
	ctx := context.Background()
	f := journaltest.New(t)
	if err := f.SetRepository("example/repo", 73, "trunk"); err != nil {
		t.Fatal(err)
	}
	if err := f.SetAuthor(901, 909); err != nil {
		t.Fatal(err)
	}
	if err := f.SetPageSize(1); err != nil {
		t.Fatal(err)
	}
	data := []byte("base")
	base, err := f.SetDefaultFiles(map[string]journaltest.File{
		"src/base.txt": {Mode: "100644", Data: data},
		".mint/rules":  {Mode: "100644", Data: []byte("guidance")},
	})
	if err != nil {
		t.Fatal(err)
	}
	data[0] = 'X'
	src, err := source.NewGitHub(f, "example/repo", 73)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := src.DefaultSnapshot(ctx)
	if err != nil || snapshot.Head != base || snapshot.DefaultBranch != "trunk" || string(snapshot.Files["src/base.txt"].Data) != "base" {
		t.Fatalf("snapshot: %v", err)
	}
	key := core.NewSecretString("fixture-only-key")
	defer key.Destroy()
	j, err := journal.New(f, "example/repo", state.Author{UserID: 901, AppID: 909}, key, "worker-a")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	run := journal.RunKey("example/repo:review:42")
	rec, err := j.Claim(ctx, run, base, 42, "review", config)
	if err != nil {
		t.Fatal(err)
	}
	previousHead := rec.Head
	next := rec.State
	next.Stage = "build"
	rec, err = j.SaveWorkspace(ctx, rec, next, []byte("checkpoint"), map[string]journal.File{
		"src/generated.txt": {Mode: "100644", Data: []byte("generated")},
	}, nil)
	if err != nil || rec.Head == previousHead {
		t.Fatalf("save workspace: %v", err)
	}
	candidate, err := f.CommitFiles(base, map[string]journaltest.File{
		"src/candidate.txt": {Mode: "100644", Data: []byte("candidate")},
	}, nil, "candidate")
	if err != nil {
		t.Fatal(err)
	}
	merged, changed, err := j.Merge(ctx, rec, candidate)
	if err != nil || !changed {
		t.Fatalf("merge: %v", err)
	}
	commit, ok := f.Commit(merged.Head)
	if !ok || len(commit.Parents) != 2 || commit.Parents[0] != rec.Head || commit.Parents[1] != candidate {
		t.Fatal("merge parents do not match")
	}
	files, err := src.Files(ctx, merged.Head)
	if err != nil || string(files["src/candidate.txt"].Data) != "candidate" || string(files["src/generated.txt"].Data) != "generated" {
		t.Fatalf("merged files: %v", err)
	}
	loaded, err := j.Load(ctx, run, 42, config)
	if err != nil || loaded.Head != merged.Head || string(loaded.Checkpoint) != "checkpoint" {
		t.Fatalf("load: %v", err)
	}
	renewed, err := j.Renew(ctx, loaded)
	if err != nil || renewed.Head != loaded.Head || renewed.JournalHead == loaded.JournalHead {
		t.Fatalf("renew: %v", err)
	}
	records, err := j.List(ctx, config)
	if err != nil || len(records) != 1 || records[0].Head != merged.Head {
		t.Fatalf("list: %v", err)
	}
	if len(f.Requests()) == 0 || len(f.Refs()) == 0 {
		t.Fatal("fixture did not record requests or refs")
	}
}

func TestHookAndMergeConflicts(t *testing.T) {
	ctx := context.Background()
	f := journaltest.New(t)
	base, ok := f.Ref("main")
	if !ok {
		t.Fatal("missing default branch")
	}
	f.SetHook(func(_ context.Context, method, target string, _ any) (*githubapi.Response, error, bool) {
		u, err := url.Parse(target)
		if err != nil {
			return nil, err, true
		}
		if method == http.MethodGet && u.Path == "/repos/acme/mint/issues" {
			if _, ok := f.Ref("main"); !ok {
				t.Error("hook could not read fixture")
			}
			return journaltest.JSON(200, []any{map[string]any{
				"id": 12, "number": 7, "title": "Issue", "body": "Hello", "state": "open",
				"updated_at": time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), "user": map[string]any{"id": 13, "login": "contributor"},
				"labels": []any{map[string]string{"name": "mint"}},
			}}), nil, true
		}
		return nil, nil, false
	})
	src, err := source.NewGitHub(f, "acme/mint", 1)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := src.Poll(ctx)
	if err != nil || len(batch.Events) != 1 || batch.Events[0].Thread.Key != "7" {
		t.Fatalf("poll: %v", err)
	}
	f.SetHook(nil)
	key := core.NewSecretString("fixture-only-key")
	defer key.Destroy()
	j, err := journal.New(f, "acme/mint", state.Author{UserID: 42, AppID: 99}, key, "worker")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	rec, err := j.Claim(ctx, "run", base, 0, "review", config)
	if err != nil {
		t.Fatal(err)
	}
	rec, err = j.SaveWorkspace(ctx, rec, rec.State, nil, map[string]journal.File{"a": {Mode: "100644", Data: []byte("left")}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := f.CommitFiles(base, map[string]journaltest.File{"a": {Mode: "100644", Data: []byte("right")}}, nil, "conflict")
	if err != nil {
		t.Fatal(err)
	}
	if _, changed, err := j.Merge(ctx, rec, candidate); changed || !errors.Is(err, journal.ErrMergeConflict) {
		t.Fatalf("conflict: %v", err)
	}
	head, ok := f.Ref("mint/" + rec.State.Run)
	if !ok || head != rec.Head {
		t.Fatal("conflict advanced work branch")
	}
	for _, request := range f.Requests() {
		if strings.Contains(request.Path, "/merges") && request.Method == http.MethodPost {
			return
		}
	}
	t.Fatal("merge request not recorded")
}

func TestHookAndRecordedRequestCopies(t *testing.T) {
	ctx := context.Background()
	f := journaltest.New(t)
	want := "/repos/acme/mint/pulls/7/reviews?per_page=100"
	f.SetHook(func(_ context.Context, method, target string, _ any) (*githubapi.Response, error, bool) {
		if method == http.MethodGet && target == want {
			return journaltest.JSON(200, []any{map[string]any{"id": 27, "state": "APPROVED"}}), nil, true
		}
		return nil, nil, false
	})
	response, err := f.Request(ctx, http.MethodGet, want, nil)
	if err != nil || response.Status != 200 || !strings.Contains(string(response.Body), "APPROVED") {
		t.Fatalf("hook: %v", err)
	}
	request := map[string]any{"value": "original"}
	if _, err := f.Request(ctx, http.MethodPost, "/repos/acme/mint/unhandled", request); err == nil {
		t.Fatal("expected 404")
	}
	request["value"] = "modified"
	log := f.Requests()
	if len(log) != 2 || !strings.Contains(string(log[1].Body), "original") {
		t.Fatal("request body was not copied")
	}
	log[1].Body[0] = 'X'
	if f.Requests()[1].Body[0] == 'X' {
		t.Fatal("request log was not copied")
	}
}

func TestAmbiguousMergeRetainsEvidence(t *testing.T) {
	ctx := context.Background()
	f := journaltest.New(t)
	base, _ := f.Ref("main")
	key := core.NewSecretString("fixture-only-key")
	defer key.Destroy()
	j, err := journal.New(f, "acme/mint", state.Author{UserID: 42, AppID: 99}, key, "worker")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	rec, err := j.Claim(ctx, "run", base, 0, "review", config)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := f.CommitFiles(base, map[string]journaltest.File{"candidate": {Mode: "100644", Data: []byte("change")}}, nil, "candidate")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetMergeMode("ambiguous"); err != nil {
		t.Fatal(err)
	}
	if _, changed, err := j.Merge(ctx, rec, candidate); changed || !errors.Is(err, journal.ErrMergePending) {
		t.Fatalf("merge: %v", err)
	}
	if _, err := j.Load(ctx, "run", 0, config); !errors.Is(err, journal.ErrMergePending) {
		t.Fatalf("pending merge: %v", err)
	}
	head, ok := f.Ref("mint/" + rec.State.Run)
	if !ok || head != rec.Head {
		t.Fatal("ambiguous merge advanced the code branch")
	}
}
