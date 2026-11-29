// Package github implements trusted publication without host Git, hooks, or credential helpers.
package github

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/flow"
	"github.com/JanDeDobbeleer/mint/internal/secretfilter"
	"github.com/JanDeDobbeleer/mint/internal/state"
)

var runPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
var shaPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
var repoPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*$`)

type Publisher struct {
	client      *http.Client
	token       core.Secret
	signing     core.Secret
	pending     *publication
	modes       map[string]string
	tree        string
	base        string
	defaultBase string
	head        string
	repo        string
	baseURL     string
	secrets     []core.Secret
	prepared    bool
}

type publication struct {
	Run          string
	Digest       string
	Head         string
	Data         []byte
	Number       int
	Checkpointed bool
}

func New(token, signing core.Secret, secrets ...core.Secret) *Publisher {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &Publisher{
		token: token, signing: signing, secrets: append(slices.Clone(secrets), token, signing), baseURL: "https://api.github.com",
		client: &http.Client{Timeout: 30 * time.Second, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}
}

type apiError struct{ status int }

func (e apiError) Error() string { return fmt.Sprintf("GitHub publication returned HTTP %d", e.status) }

func (p *Publisher) request(ctx context.Context, method, path string, input, output any) error {
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil || len(data) > 2<<20 {
			return errors.New("GitHub request exceeds its serialization budget")
		}
		body = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, p.baseURL+path, body)
	if err != nil {
		return errors.New("cannot construct scoped GitHub request")
	}
	request.Header.Set("Authorization", "Bearer "+p.token.Reveal())
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", "mint")
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	response, err := p.client.Do(request)
	if err != nil {
		return errors.New("scoped GitHub request failed")
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return apiError{status: response.StatusCode}
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 16<<20+1))
	if err != nil || len(data) > 16<<20 {
		return errors.New("GitHub response exceeds its byte budget")
	}
	if output != nil && json.Unmarshal(data, output) != nil {
		return errors.New("GitHub returned an invalid structured response")
	}
	return nil
}

func (p *Publisher) prefix() string { return "/repos/" + p.repo }

func (p *Publisher) Preflight(ctx context.Context, request flow.ActionRequest) error {
	if request.Stage.Action != "github.open-pr" {
		return errors.New("trusted GitHub handler only supports draft pull request publication")
	}
	if p.token.IsZero() || p.signing.IsZero() || !strings.HasPrefix(p.token.Reveal(), "github_pat_") {
		return errors.New("GitHub publication requires a named repository-restricted fine-grained PAT")
	}
	for key, value := range request.Stage.With {
		if key != "base" && key != "title" {
			return errors.New("GitHub publication has an unsupported action parameter")
		}
		if secretfilter.Redact(value, p.secrets) != value {
			return errors.New("publication parameters contain a protected credential")
		}
		if len(value) > 256 || strings.ContainsAny(value, "\r\n\x00") {
			return errors.New("publication parameters exceed the text budget")
		}
	}
	repo := strings.TrimPrefix(request.Project.Repo, "github.com/")
	if !repoPattern.MatchString(repo) {
		return errors.New("invalid configured repository")
	}
	if p.prepared {
		if p.repo != repo {
			return errors.New("publisher cannot be shared across repositories")
		}
		base := request.Stage.With["base"]
		if base == "" {
			base = p.defaultBase
		}
		if base != p.base {
			return errors.New("publisher cannot mix independently checked base branches")
		}
		return nil
	}
	p.repo = repo
	var metadata struct {
		FullName      string `json:"full_name"`
		DefaultBranch string `json:"default_branch"`
	}
	if err := p.request(ctx, http.MethodGet, p.prefix(), nil, &metadata); err != nil {
		return err
	}
	if !strings.EqualFold(metadata.FullName, repo) || metadata.DefaultBranch == "" {
		return errors.New("GitHub repository identity does not match the configured project")
	}
	p.base = request.Stage.With["base"]
	p.defaultBase = metadata.DefaultBranch
	if p.base == "" {
		p.base = metadata.DefaultBranch
	}
	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := p.request(ctx, http.MethodGet, p.prefix()+"/git/ref/heads/"+url.PathEscape(p.base), nil, &ref); err != nil {
		return err
	}
	p.head = ref.Object.SHA
	if !shaPattern.MatchString(p.head) {
		return errors.New("GitHub returned an invalid base commit")
	}
	var commit struct {
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if err := p.request(ctx, http.MethodGet, p.prefix()+"/git/commits/"+p.head, nil, &commit); err != nil {
		return err
	}
	p.tree = commit.Tree.SHA
	if !shaPattern.MatchString(p.tree) {
		return errors.New("GitHub returned an invalid base tree")
	}
	var tree struct {
		Tree []struct {
			Path string `json:"path"`
			Type string `json:"type"`
			Mode string `json:"mode"`
			SHA  string `json:"sha"`
		} `json:"tree"`
		Truncated bool `json:"truncated"`
	}
	if err := p.request(ctx, http.MethodGet, p.prefix()+"/git/trees/"+p.tree+"?recursive=1", nil, &tree); err != nil {
		return err
	}
	if tree.Truncated {
		return errors.New("GitHub base tree is truncated; publication cannot validate the staged source")
	}
	p.modes = make(map[string]string)
	for _, entry := range tree.Tree {
		if entry.Type == "tree" {
			continue
		}
		if entry.Type != "blob" || (entry.Mode != "100644" && entry.Mode != "100755") {
			return errors.New("publication requires pre-staged regular files, not submodules or symlinks")
		}
		file, exists := request.Baseline[entry.Path]
		if !exists || blobSHA(file.Data) != entry.SHA {
			return errors.New("staged source does not match the pinned GitHub base commit")
		}
		p.modes[entry.Path] = entry.Mode
	}
	p.prepared = true
	return nil
}

func blobSHA(data []byte) string {
	hash := sha1.New()
	_, _ = fmt.Fprintf(hash, "blob %d\x00", len(data))
	_, _ = hash.Write(data)
	return hex.EncodeToString(hash.Sum(nil))
}

type treeEntry struct {
	SHA  *string `json:"sha"`
	Path string  `json:"path"`
	Mode string  `json:"mode"`
	Type string  `json:"type"`
}

func (p *Publisher) Run(ctx context.Context, request flow.ActionRequest) (flow.ActionResult, error) {
	if !p.prepared || request.Stage.Action != "github.open-pr" || !runPattern.MatchString(request.Run) {
		return flow.ActionResult{}, errors.New("GitHub publication was not preflighted for this run")
	}
	digest, err := flow.WorkspaceDigest(request.Workspace)
	if err != nil {
		return flow.ActionResult{}, err
	}
	if p.pending != nil {
		if p.pending.Run != request.Run || p.pending.Digest != digest {
			return flow.ActionResult{}, errors.New("publisher cannot reuse a publication for a changed run or workspace")
		}
		if !p.pending.Checkpointed {
			if err := p.writeCheckpoint(ctx, request); err != nil {
				return flow.ActionResult{}, err
			}
		}
		return flow.ActionResult{Summary: "Mint created a draft pull request for review.", Data: p.pending.Data}, nil
	}
	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := p.request(ctx, http.MethodGet, p.prefix()+"/git/ref/heads/"+url.PathEscape(p.base), nil, &ref); err != nil {
		return flow.ActionResult{}, err
	}
	if ref.Object.SHA != p.head {
		return flow.ActionResult{}, errors.New("GitHub base moved; rerun analysis and offline checks on fresh staged source")
	}
	current, err := flow.Snapshot(request.Workspace)
	if err != nil {
		return flow.ActionResult{}, err
	}
	if request.CheckedDigest != "" && flow.SnapshotDigest(current) != request.CheckedDigest {
		return flow.ActionResult{}, errors.New("publication snapshot differs from the workspace verified by offline checks")
	}
	digest = flow.SnapshotDigest(current)
	output := request.Config.Output
	if request.Project.Output != nil {
		output = *request.Project.Output
	}
	maxBytes := output.MaxPatchBytes
	if maxBytes == 0 {
		maxBytes = 1 << 20
	}
	paths := make([]string, 0, len(current)+len(request.Baseline))
	seen := make(map[string]bool)
	for name := range current {
		paths = append(paths, name)
		seen[name] = true
	}
	for name := range request.Baseline {
		if !seen[name] {
			paths = append(paths, name)
		}
	}
	slices.Sort(paths)
	changed := []string{}
	total := 0
	for _, name := range paths {
		before, had := request.Baseline[name]
		after, has := current[name]
		if had == has && bytes.Equal(before.Data, after.Data) {
			continue
		}
		if had && p.modes[name] == "" {
			return flow.ActionResult{}, errors.New("publication cannot modify pre-existing untracked staging files")
		}
		for _, protected := range append([]string{".git", ".mint-cache"}, output.ProtectedPaths...) {
			path, prefix := strings.ToLower(name), strings.ToLower(strings.TrimSuffix(protected, "/"))
			if path == prefix || strings.HasPrefix(path, prefix+"/") {
				return flow.ActionResult{}, errors.New("workspace changed a protected publication path")
			}
		}
		if !utf8.Valid(after.Data) || !utf8.Valid(before.Data) || bytes.ContainsRune(after.Data, 0) || bytes.ContainsRune(before.Data, 0) {
			return flow.ActionResult{}, errors.New("publication only accepts bounded text changes; put build outputs in .mint-cache")
		}
		if secretfilter.Redact(string(after.Data), p.secrets) != string(after.Data) {
			return flow.ActionResult{}, errors.New("workspace change contains a protected credential")
		}
		total += len(before.Data) + len(after.Data)
		if total > maxBytes {
			return flow.ActionResult{}, errors.New("workspace changes exceed the configured patch budget")
		}
		changed = append(changed, name)
	}
	if len(changed) == 0 {
		return flow.ActionResult{}, errors.New("offline flow produced no publishable change")
	}
	entries := make([]treeEntry, 0, len(changed))
	for _, name := range changed {
		mode := p.modes[name]
		if mode == "" {
			mode = "100644"
		}
		entry := treeEntry{Path: name, Mode: mode, Type: "blob"}
		if file, exists := current[name]; exists {
			var blob struct {
				SHA string `json:"sha"`
			}
			if err := p.request(ctx, http.MethodPost, p.prefix()+"/git/blobs", map[string]string{
				"encoding": "base64", "content": base64.StdEncoding.EncodeToString(file.Data),
			}, &blob); err != nil {
				return flow.ActionResult{}, err
			}
			if !shaPattern.MatchString(blob.SHA) {
				return flow.ActionResult{}, errors.New("GitHub returned an invalid blob identity")
			}
			entry.SHA = &blob.SHA
		}
		entries = append(entries, entry)
	}
	var tree struct {
		SHA string `json:"sha"`
	}
	if err := p.request(ctx, http.MethodPost, p.prefix()+"/git/trees", map[string]any{
		"base_tree": p.tree, "tree": entries,
	}, &tree); err != nil {
		return flow.ActionResult{}, err
	}
	if !shaPattern.MatchString(tree.SHA) {
		return flow.ActionResult{}, errors.New("GitHub returned an invalid changed tree")
	}
	var commit struct {
		SHA string `json:"sha"`
	}
	if err := p.request(ctx, http.MethodPost, p.prefix()+"/git/commits", map[string]any{
		"message": "feat: implement Mint run " + request.Run + "\n\nCo-authored-by: Copilot <223556219+Copilot@users.noreply.github.com>",
		"tree":    tree.SHA, "parents": []string{p.head},
	}, &commit); err != nil {
		return flow.ActionResult{}, err
	}
	if !shaPattern.MatchString(commit.SHA) {
		return flow.ActionResult{}, errors.New("GitHub returned an invalid published commit")
	}
	branch := "mint/" + request.Run
	if err := p.request(ctx, http.MethodPost, p.prefix()+"/git/refs", map[string]string{
		"ref": "refs/heads/" + branch, "sha": commit.SHA,
	}, nil); err != nil {
		var existing struct {
			Object struct {
				SHA string `json:"sha"`
			} `json:"object"`
		}
		if p.request(ctx, http.MethodGet, p.prefix()+"/git/ref/heads/"+url.PathEscape(branch), nil, &existing) != nil {
			return flow.ActionResult{}, err
		}
		var previous struct {
			Tree struct {
				SHA string `json:"sha"`
			} `json:"tree"`
			Parents []struct {
				SHA string `json:"sha"`
			} `json:"parents"`
		}
		if p.request(ctx, http.MethodGet, p.prefix()+"/git/commits/"+existing.Object.SHA, nil, &previous) != nil ||
			previous.Tree.SHA != tree.SHA || len(previous.Parents) != 1 || previous.Parents[0].SHA != p.head {
			return flow.ActionResult{}, errors.New("run branch already exists with unrelated changes")
		}
		commit.SHA = existing.Object.SHA
	}
	title := request.Stage.With["title"]
	if title == "" {
		title = "Mint run " + request.Run
	}
	type pullResult struct {
		URL  string `json:"html_url"`
		Head struct {
			SHA string `json:"sha"`
		} `json:"head"`
		Number int  `json:"number"`
		Draft  bool `json:"draft"`
	}
	var pull pullResult
	var existing []pullResult
	query := "?state=open&head=" + url.QueryEscape(strings.Split(p.repo, "/")[0]+":"+branch) + "&base=" + url.QueryEscape(p.base)
	if err := p.request(ctx, http.MethodGet, p.prefix()+"/pulls"+query, nil, &existing); err != nil {
		return flow.ActionResult{}, err
	}
	if len(existing) > 1 {
		return flow.ActionResult{}, errors.New("run branch has ambiguous existing pull requests")
	}
	if len(existing) == 1 {
		pull = existing[0]
		if !pull.Draft || pull.Head.SHA != commit.SHA {
			return flow.ActionResult{}, errors.New("existing run pull request no longer matches the checked draft")
		}
	} else if err := p.request(ctx, http.MethodPost, p.prefix()+"/pulls", map[string]any{
		"title": title, "head": branch, "base": p.base, "draft": true,
		"body": "Mint applied scoped workspace changes after configured offline checks. Review is required.",
	}, &pull); err != nil {
		return flow.ActionResult{}, err
	}
	if pull.Number <= 0 || pull.URL != "https://github.com/"+p.repo+fmt.Sprintf("/pull/%d", pull.Number) {
		return flow.ActionResult{}, errors.New("GitHub returned an invalid pull request identity")
	}
	data, _ := json.Marshal(map[string]any{"number": pull.Number, "url": pull.URL, "head": commit.SHA, "branch": branch})
	p.pending = &publication{Run: request.Run, Digest: digest, Head: commit.SHA, Number: pull.Number, Data: data}
	if err := p.writeCheckpoint(ctx, request); err != nil {
		return flow.ActionResult{}, err
	}
	return flow.ActionResult{Summary: "Mint created a draft pull request for review.", Data: data}, nil
}

func (p *Publisher) writeCheckpoint(ctx context.Context, request flow.ActionRequest) error {
	stage := request.Stage.Next
	if stage == "" {
		stage = "done"
	}
	body, err := state.Encode(state.State{
		Flow: request.Flow, Stage: stage, Run: request.Run, Head: p.pending.Head,
		Attempt: request.Binding.Attempt, Seq: request.Binding.Sequence,
	}, p.signing, "Mint completed configured offline checks and opened this draft pull request. Review is required.")
	if err != nil {
		return err
	}
	if err := p.request(ctx, http.MethodPost, p.prefix()+fmt.Sprintf("/issues/%d/comments", p.pending.Number),
		map[string]string{"body": body}, nil); err != nil {
		return errors.New("draft pull request exists, but its signed run checkpoint could not be persisted")
	}
	p.pending.Checkpointed = true
	return nil
}
