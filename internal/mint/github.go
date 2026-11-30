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

// projectGitHub is the authenticated GitHub access for one project: a scoped API client, and the App sessions behind it.
type projectGitHub struct {
	client githubapi.API
	app    *identity.App
	read   *identity.Session
}

func newProjectGitHub(cfg *daemonconfig.Config, project string, key, cacheKey core.Secret, directory string) (*projectGitHub, error) {
	binding := &projectGitHub{}
	selected := cfg.Projects[project]
	repo := strings.TrimPrefix(selected.Repo, "github.com/")
	cache := filepath.Join(directory, "github-cache")
	if cfg.GitHubApp == nil || selected.RepositoryID <= 0 {
		return nil, errors.New("the daemon requires a configured GitHub App and repository identifiers")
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
		// Reads and issue/pull-request writes use the orchestrator role; only writes to Git data use the push role.
		if method == http.MethodGet || (!strings.HasPrefix(target.Path, prefix+"/git/") &&
			!strings.HasPrefix(target.Path, prefix+"/contents/")) {
			return read.Acquire(ctx)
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

func (g *projectGitHub) Close(ctx context.Context) error {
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

func (g *projectGitHub) Fetch(ctx context.Context, address string) (broker.FetchResult, error) {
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
