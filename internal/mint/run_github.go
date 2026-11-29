package mint

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/JanDeDobbeleer/mint/internal/broker"
	daemonconfig "github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/githubapi"
	"github.com/JanDeDobbeleer/mint/internal/identity"
)

type runGitHub struct {
	client githubapi.API
	app    *identity.App
	read   *identity.Session
}

func newRunGitHub(cfg *daemonconfig.Config, project string, token, key, cacheKey core.Secret, directory string, appMode bool) (*runGitHub, error) {
	binding := &runGitHub{}
	selected := cfg.Projects[project]
	repo := strings.TrimPrefix(selected.Repo, "github.com/")
	cache := filepath.Join(directory, "github-cache")
	if !appMode {
		if !strings.HasPrefix(token.Reveal(), "github_pat_") {
			return nil, errors.New("local GitHub reads and publication require a repository-restricted fine-grained PAT")
		}
		client, err := githubapi.New(repo, token, 1, cache, cacheKey)
		binding.client = client
		return binding, err
	}
	if cfg.GitHubApp == nil || selected.RepositoryID <= 0 {
		return nil, errors.New("app mode requires configured App and repository identifiers")
	}
	app, err := identity.NewApp(cfg.GitHubApp.Issuer, cfg.GitHubApp.InstallationID, key)
	if err != nil {
		return nil, err
	}
	binding.app = app
	read, err := identity.NewSession(app, selected.RepositoryID, identity.Orchestrator)
	if err != nil {
		_ = app.Close(context.Background())
		return nil, err
	}
	binding.read = read
	client, err := githubapi.NewWithSource(repo, func(ctx context.Context, method, address string) (githubapi.Credential, error) {
		target, err := url.Parse(address)
		if err != nil {
			return nil, errors.New("invalid scoped GitHub endpoint")
		}
		prefix := "/repos/" + repo
		if method == http.MethodGet || (!strings.HasPrefix(target.Path, prefix+"/git/") &&
			!strings.HasPrefix(target.Path, prefix+"/contents/") &&
			target.Path != prefix+"/merges" && !strings.HasSuffix(target.Path, "/merge")) {
			return read.Acquire(ctx)
		}
		if target.Path == prefix+"/merges" || strings.HasSuffix(target.Path, "/merge") {
			return app.Acquire(ctx, selected.RepositoryID, identity.Merge)
		}
		return app.Acquire(ctx, selected.RepositoryID, identity.Push)
	}, cache, cacheKey)
	if err != nil {
		_ = binding.Close(context.Background())
		return nil, err
	}
	binding.client = client
	return binding, nil
}

func (g *runGitHub) Close(ctx context.Context) error {
	var result error
	if client, ok := g.client.(interface{ Close() error }); ok {
		result = errors.Join(result, client.Close())
	}
	if g.read != nil {
		result = errors.Join(result, g.read.Close(ctx))
	}
	if g.app != nil {
		result = errors.Join(result, g.app.Close(ctx))
	}
	return result
}

func (g *runGitHub) Fetch(ctx context.Context, address string) (broker.FetchResult, error) {
	response, err := g.client.Request(ctx, http.MethodGet, address, nil)
	if err != nil {
		return broker.FetchResult{}, err
	}
	data := []byte(response.Body)
	media := "application/json"
	target, err := url.Parse(address)
	if err != nil {
		return broker.FetchResult{}, errors.New("invalid GitHub read URL")
	}
	if strings.Contains(target.Path, "/contents/") {
		var content struct {
			Content  string `json:"content"`
			Encoding string `json:"encoding"`
			Type     string `json:"type"`
		}
		if json.Unmarshal(data, &content) != nil || content.Type != "file" || content.Encoding != "base64" {
			return broker.FetchResult{}, errors.New("GitHub contents read requires a bounded file")
		}
		data, err = base64.StdEncoding.DecodeString(strings.ReplaceAll(content.Content, "\n", ""))
		if err != nil {
			return broker.FetchResult{}, errors.New("GitHub file content is malformed")
		}
		media = "text/plain"
	}
	if len(data) > 1<<20 || !utf8.Valid(data) {
		return broker.FetchResult{}, errors.New("GitHub read exceeds its inert text budget")
	}
	digest := sha256.Sum256(data)
	sum := hex.EncodeToString(digest[:])
	return broker.FetchResult{SourceID: "source-" + sum, URL: address, Digest: sum,
		Text: string(data), MediaType: media, RetrievedAt: time.Now().UTC()}, nil
}
