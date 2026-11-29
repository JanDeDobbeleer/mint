package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/githubapi"
	"github.com/JanDeDobbeleer/mint/internal/journal"
	"github.com/JanDeDobbeleer/mint/internal/journal/journaltest"
	"github.com/JanDeDobbeleer/mint/internal/state"
)

type nextPull struct {
	head, ref, state string
	merged, draft    bool
}

const nextConfig = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

type nextFixture struct {
	now          time.Time
	git          *journaltest.Fixture
	gate         *GitHub
	log          *journal.Journal
	pulls        map[int]*nextPull
	mergeCalls   int
	createCalls  int
	reviewReads  int
	denyReviewAt int
	ready        bool
	failSave     bool
	loseCreate   bool
}

func newNextFixture(t *testing.T) *nextFixture {
	t.Helper()
	git := journaltest.New(t)
	base, err := git.SetDefaultFiles(map[string]journaltest.File{"source.txt": {Mode: "100644", Data: []byte("base")}})
	require.NoError(t, err)
	head, err := git.CommitFiles(base, map[string]journaltest.File{"feature.txt": {Mode: "100644", Data: []byte("feature")}}, nil, "feature")
	require.NoError(t, err)
	require.NoError(t, git.SetRef("refs/heads/feature", head))
	key := core.NewSecretString("next-test-key")
	t.Cleanup(key.Destroy)
	log, err := journal.New(git, "acme/mint", state.Author{UserID: 42, AppID: 99}, key, "worker")
	require.NoError(t, err)
	t.Cleanup(log.Close)
	gate, err := New(git, config.Project{Repo: "github.com/acme/mint", RepositoryID: 1,
		Integration: config.Integration{Strategy: "next-branch", Schedule: "0 2 * * *", TZ: "UTC",
			Where: config.Where{Base: "main", ChecksGreen: true}}}, []int64{7})
	require.NoError(t, err)
	f := &nextFixture{git: git, gate: gate, log: log,
		pulls: map[int]*nextPull{3: {head: head, ref: "feature", state: "open"}},
		now:   time.Date(2026, 11, 29, 2, 5, 0, 0, time.UTC)}
	git.SetHook(f.request)
	return f
}

func (f *nextFixture) request(_ context.Context, method, target string, input any) (*githubapi.Response, error, bool) {
	u, _ := url.Parse(target)
	path := strings.TrimPrefix(u.Path, "/repos/acme/mint")
	if f.failSave && f.mergeCalls > 0 && method == "POST" && path == "/git/blobs" {
		f.failSave = false
		return nil, errors.New("injected journal failure after successful remote merge"), true
	}
	switch {
	case method == "GET" && path == "/pulls":
		pulls := []any{}
		for number, pull := range f.pulls {
			if u.Query().Get("state") == "open" && pull.state != "open" {
				continue
			}
			if head := u.Query().Get("head"); head != "" && head != "acme:"+pull.ref {
				continue
			}
			pulls = append(pulls, map[string]int{"number": number})
		}
		return journaltest.JSON(200, pulls), nil, true
	case method == "POST" && path == "/pulls":
		body := input.(map[string]any)
		ref := body["head"].(string)
		head, exists := f.git.Ref("refs/heads/" + ref)
		if !exists {
			return nil, errors.New("integration branch was not persisted"), true
		}
		f.createCalls++
		f.pulls[100+f.createCalls] = &nextPull{head: head, ref: ref, state: "open"}
		if f.loseCreate {
			f.loseCreate = false
			return nil, errors.New("lost creation response"), true
		}
		return journaltest.JSON(201, map[string]int{"number": 100 + f.createCalls}), nil, true
	case strings.Contains(path, "/check-runs"):
		return journaltest.JSON(200, map[string]any{"check_runs": []any{map[string]any{
			"id": 8, "app": map[string]int{"id": 1}, "name": "test", "status": "completed", "conclusion": "success",
		}}}), nil, true
	case strings.HasSuffix(path, "/status"):
		return journaltest.JSON(200, map[string]any{"state": "success", "statuses": []any{}}), nil, true
	case strings.HasPrefix(path, "/pulls/"):
		var number int
		_, _ = fmt.Sscanf(path, "/pulls/%d", &number)
		pull := f.pulls[number]
		if pull == nil {
			return nil, errors.New("unknown fixture pull"), true
		}
		if strings.HasSuffix(path, "/reviews") {
			reviews := []any{}
			if number >= 100 {
				f.reviewReads++
			}
			if number < 100 || (f.ready && (f.denyReviewAt == 0 || f.reviewReads < f.denyReviewAt)) {
				reviews = append(reviews, map[string]any{"id": 12, "user": map[string]int{"id": 7},
					"commit_id": pull.head, "state": "APPROVED"})
			}
			return journaltest.JSON(200, reviews), nil, true
		}
		if method == "PATCH" {
			pull.state = input.(map[string]string)["state"]
		}
		if method == "PUT" && strings.HasSuffix(path, "/merge") {
			if input.(map[string]string)["sha"] != pull.head {
				return nil, errors.New("merge did not pin its exact head"), true
			}
			f.mergeCalls++
			pull.state, pull.merged = "closed", true
			return journaltest.JSON(200, map[string]any{"merged": true, "sha": pull.head}), nil, true
		}
		return journaltest.JSON(200, map[string]any{"number": number, "state": pull.state,
			"draft": pull.draft, "mergeable_state": "clean", "merged": pull.merged, "merge_commit_sha": pull.head,
			"head": map[string]any{"sha": pull.head, "ref": pull.ref, "repo": map[string]int{"id": 1}},
			"base": map[string]any{"ref": "main", "repo": map[string]int{"id": 1}}}), nil, true
	}
	return nil, nil, false
}

func TestNextCatchesMissedMinuteAndResumesPreviousDayWithoutChangingPRHead(t *testing.T) {
	f := newNextFixture(t)
	first, err := f.gate.Next(t.Context(), f.log, nextConfig, f.now)
	require.NoError(t, err)
	require.Equal(t, "waiting", first.State)
	require.Equal(t, 1, f.createCalls)
	f.ready = true
	second, err := f.gate.Next(t.Context(), f.log, nextConfig, f.now.AddDate(0, 0, 1))
	require.NoError(t, err)
	require.Equal(t, "done", second.State)
	require.Equal(t, first.Date, second.Date)
	require.Equal(t, first.Head, second.Head)
	require.Equal(t, 1, f.mergeCalls)
}

func TestNextRechecksIntegrationApprovalBeforeFinalMerge(t *testing.T) {
	f := newNextFixture(t)
	f.ready = true
	f.denyReviewAt = 2
	result, err := f.gate.Next(t.Context(), f.log, nextConfig, f.now)
	require.NoError(t, err)
	require.Equal(t, "waiting", result.State)
	require.Equal(t, 0, f.mergeCalls)
}

func TestNextRecoversFinalMergeAfterJournalFailure(t *testing.T) {
	f := newNextFixture(t)
	_, err := f.gate.Next(t.Context(), f.log, nextConfig, f.now)
	require.NoError(t, err)
	f.ready, f.failSave = true, true
	_, err = f.gate.Next(t.Context(), f.log, nextConfig, f.now)
	require.Error(t, err)
	require.Equal(t, 1, f.mergeCalls)
	f.pulls[3].state = "closed"
	result, err := f.gate.Next(t.Context(), f.log, nextConfig, f.now.Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, "done", result.State)
	require.Equal(t, 1, f.mergeCalls)
	require.Equal(t, 1, f.createCalls)
}

func TestNextRecoversLostPullCreationResponse(t *testing.T) {
	f := newNextFixture(t)
	f.loseCreate = true
	_, err := f.gate.Next(t.Context(), f.log, nextConfig, f.now)
	require.Error(t, err)
	result, err := f.gate.Next(t.Context(), f.log, nextConfig, f.now)
	require.NoError(t, err)
	require.Equal(t, "waiting", result.State)
	require.Equal(t, 1, f.createCalls)
}

func TestNextRebuildsStaleCandidateFromCleanBaseAndBoundsGeneration(t *testing.T) {
	f := newNextFixture(t)
	first, err := f.gate.Next(t.Context(), f.log, nextConfig, f.now)
	require.NoError(t, err)
	f.ready = true
	base, _ := f.git.Ref("refs/heads/main")
	head, err := f.git.CommitFiles(base, map[string]journaltest.File{"replacement.txt": {Mode: "100644", Data: []byte("new")}}, nil, "new feature")
	require.NoError(t, err)
	f.pulls[3].head = head
	rebuild, err := f.gate.Next(t.Context(), f.log, nextConfig, f.now)
	require.NoError(t, err)
	require.Equal(t, "rebuilding", rebuild.State)
	require.Equal(t, 0, f.mergeCalls)
	require.Equal(t, "closed", f.pulls[first.PR].state)
	second, err := f.gate.Next(t.Context(), f.log, nextConfig, f.now)
	require.NoError(t, err)
	require.Equal(t, "done", second.State)
	files, err := f.git.Files(second.Head)
	require.NoError(t, err)
	require.Contains(t, files, "replacement.txt")
	require.NotContains(t, files, "feature.txt")

	dayKey := journal.RunKey("mint:next-day:v1:acme/mint:" + first.Date)
	day, err := f.log.Load(t.Context(), dayKey, 0, nextConfig)
	require.NoError(t, err)
	progress, err := nextPayload(day)
	require.NoError(t, err)
	progress.Generation = 16
	batch, err := f.log.Load(t.Context(), progress.Active, 0, nextConfig)
	require.NoError(t, err)
	exhausted, err := f.gate.rebuildNext(t.Context(), f.log, day, batch, progress, first.Date)
	require.Error(t, err)
	require.Equal(t, "exhausted", exhausted.State)
}

func TestNextExcludesIntegrationBranchesFromCandidates(t *testing.T) {
	f := newNextFixture(t)
	base, _ := f.git.Ref("refs/heads/main")
	record, err := f.log.Claim(t.Context(), journal.RunKey("another integration"), base, 0, "integration", nextConfig)
	require.NoError(t, err)
	f.pulls[4] = &nextPull{head: base, ref: "mint/" + record.State.Run, state: "open"}
	result, err := f.gate.Next(t.Context(), f.log, nextConfig, f.now)
	require.NoError(t, err)
	records, err := f.log.List(t.Context(), nextConfig)
	require.NoError(t, err)
	for _, record := range records {
		if record.Head == result.Head {
			var progress nextState
			require.NoError(t, json.Unmarshal(record.Checkpoint, &progress))
			require.Len(t, progress.Roster, 1)
			require.Equal(t, 3, progress.Roster[0].Number)
			return
		}
	}
	t.Fatal("integration batch was not durably saved")
}
