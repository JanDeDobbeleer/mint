package mint

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	daemonconfig "github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/githubapi"
	"github.com/JanDeDobbeleer/mint/internal/integration"
	"github.com/JanDeDobbeleer/mint/internal/journal"
	"github.com/JanDeDobbeleer/mint/internal/state"
	"github.com/JanDeDobbeleer/mint/internal/vault"
)

// This opt-in test creates a dedicated base branch and PR only in the approved scratch repository.
func TestLiveScratchCertification(t *testing.T) {
	if os.Getenv("MINT_LIVE_SCRATCH_CERTIFY") != "yes" {
		t.Skip("live scratch certification requires explicit opt-in")
	}
	report := os.Getenv("MINT_LIVE_SCRATCH_REPORT")
	require.True(t, filepath.IsAbs(report), "an absolute report path is required")
	directory, err := configDirectory()
	require.NoError(t, err)
	data, err := readRunFile(daemonconfig.DefaultPath(directory), 1<<20)
	require.NoError(t, err)
	cfg, err := daemonconfig.Parse(data, "mint.yaml", daemonconfig.Options{Daemon: true})
	require.NoError(t, err)
	require.NotNil(t, cfg.GitHubApp)
	project, found := cfg.Projects["scratch"]
	require.True(t, found)
	require.Equal(t, "github.com/JanDeDobbeleer/test", project.Repo)
	require.EqualValues(t, 1476668638, project.RepositoryID)
	require.Equal(t, "merge", project.Integration.Strategy)
	require.Equal(t, []string{"github-id:2492783"}, project.Integration.Approvers)
	require.True(t, project.Integration.Where.ChecksGreen)
	user, err := exec.Command("gh", "api", "user", "--jq", ".id").Output()
	require.NoError(t, err, "GitHub CLI must be authenticated as the configured approver")
	require.Equal(t, "2492783", strings.TrimSpace(string(user)))

	store, err := vault.Unlock(directory, passwordPrompter{terminalPrompter{stdin: os.Stdin, stderr: os.Stderr}})
	require.NoError(t, err)
	defer store.Close()
	key, err := store.Get(vault.GitHubAppPrivateKey)
	require.NoError(t, err)
	defer key.Destroy()
	signing, err := store.StateSigningKey()
	require.NoError(t, err)
	defer signing.Destroy()
	cacheKey, err := store.DeriveKey(githubapi.CacheKeyInfo, 32)
	require.NoError(t, err)
	defer cacheKey.Destroy()
	client, err := newRunGitHub(cfg, "scratch", core.Secret{}, key, cacheKey, directory, true)
	require.NoError(t, err)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := client.Close(ctx); err != nil {
			t.Errorf("credential cleanup failed: %v", err)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	principal, err := client.app.Principal(ctx)
	require.NoError(t, err)
	digest := sha256.Sum256(data)
	configDigest := hex.EncodeToString(digest[:])
	var nonce [16]byte
	_, err = rand.Read(nonce[:])
	require.NoError(t, err)
	run := hex.EncodeToString(nonce[:])
	owner := "live-cert-" + run
	log, err := journal.New(client.client, "JanDeDobbeleer/test",
		state.Author{UserID: principal.UserID, AppID: principal.AppID}, signing, owner)
	require.NoError(t, err)
	defer log.Close()
	prefix := "/repos/JanDeDobbeleer/test"
	var metadata struct {
		Default string `json:"default_branch"`
		ID      int64  `json:"id"`
	}
	response, err := client.client.Request(ctx, "GET", prefix, nil)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(response.Body, &metadata))
	require.EqualValues(t, 1476668638, metadata.ID)
	require.Equal(t, "main", metadata.Default)
	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	response, err = client.client.Request(ctx, "GET", prefix+"/git/ref/heads/main", nil)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(response.Body, &ref))
	require.Len(t, ref.Object.SHA, 40)
	base := "mint-cert-" + run + "-base"
	results := map[string]any{"repository": "JanDeDobbeleer/test", "run": run, "base": base,
		"code_branch": "mint/" + run, "phase": "starting"}
	writeReport := func(phase string) {
		results["phase"] = phase
		encoded, encodeErr := json.MarshalIndent(results, "", "  ")
		require.NoError(t, encodeErr)
		require.NoError(t, os.WriteFile(report, encoded, 0o600))
	}
	writeReport("creating_base")
	_, err = client.client.Request(ctx, "POST", prefix+"/git/refs",
		map[string]string{"ref": "refs/heads/" + base, "sha": ref.Object.SHA})
	require.NoError(t, err)
	writeReport("claiming_run")
	record, err := log.Claim(ctx, run, ref.Object.SHA, 0, "live-certification", configDigest)
	require.NoError(t, err)
	next := record.State
	next.Stage = "certified"
	next.LeaseUntil = time.Now().UTC().Add(journal.LeaseDuration)
	filename := "mint-certification/" + run + ".txt"
	record, err = log.SaveWorkspace(ctx, record, next, []byte("live scratch certification"),
		map[string]journal.File{filename: {Mode: "100644", Data: []byte("Mint live scratch certification.\n")}}, nil)
	require.NoError(t, err)
	head := record.Head
	record, err = log.Renew(ctx, record)
	require.NoError(t, err)
	require.Equal(t, head, record.Head, "journal renewal must not change the PR head")
	loaded, err := log.Load(ctx, run, 0, configDigest)
	require.NoError(t, err)
	require.Equal(t, head, loaded.Head)
	results["head"] = head
	writeReport("creating_pull_request")
	response, err = client.client.Request(ctx, "POST", prefix+"/pulls", map[string]any{
		"title": "Mint isolated certification " + run, "head": "mint/" + run, "base": base,
		"body": "Isolated Mint App certification. This pull request targets a temporary branch, not main.", "draft": false,
	})
	require.NoError(t, err)
	var pull struct {
		URL    string `json:"html_url"`
		Number int    `json:"number"`
	}
	require.NoError(t, json.Unmarshal(response.Body, &pull))
	require.Positive(t, pull.Number)
	require.Equal(t, fmt.Sprintf("https://github.com/JanDeDobbeleer/test/pull/%d", pull.Number), pull.URL)
	results["pull_request"], results["url"] = pull.Number, pull.URL
	writeReport("posting_check_and_approval")
	command := exec.CommandContext(ctx, "gh", "api", "--method", "POST",
		"repos/JanDeDobbeleer/test/statuses/"+head, "-f", "state=success", "-f", "context=mint-certification",
		"-f", "description=Mint isolated certification")
	output, err := command.CombinedOutput()
	require.NoError(t, err, "creating native test status failed: %s", output)
	command = exec.CommandContext(ctx, "gh", "api", "--method", "POST",
		"repos/JanDeDobbeleer/test/pulls/"+strconv.Itoa(pull.Number)+"/reviews", "-f", "event=APPROVE")
	output, err = command.CombinedOutput()
	require.NoError(t, err, "creating human approval failed: %s", output)
	project.Integration.Where.Base = base
	gate, err := integration.New(client.client, project, []int64{2492783})
	require.NoError(t, err)
	writeReport("checking_exact_head")
	_, err = gate.Eligible(ctx, pull.Number, strings.Repeat("0", 40))
	require.ErrorIs(t, err, integration.ErrNotReady)
	eligible, err := gate.Eligible(ctx, pull.Number, head)
	require.NoError(t, err)
	require.Equal(t, head, eligible.Head)
	writeReport("merging_temporary_base")
	merged, err := gate.Merge(ctx, pull.Number, head)
	require.NoError(t, err)
	require.Len(t, merged, 40)
	results["merge_commit"] = merged
	writeReport("done")
	t.Logf("Certified temporary pull request %s", pull.URL)
}
