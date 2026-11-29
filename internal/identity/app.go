package identity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/strictjson"
)

type Role string

const (
	Orchestrator Role = "orchestrator"
	Push         Role = "push"
	Merge        Role = "merge"
)

func permissions(role Role) (map[string]string, error) {
	switch role {
	case Orchestrator:
		return map[string]string{"issues": "write", "pull_requests": "write", "contents": "read", "checks": "read", "statuses": "read"}, nil
	case Push, Merge:
		return map[string]string{"contents": "write", "pull_requests": "write"}, nil
	default:
		return nil, errors.New("unknown GitHub App token role")
	}
}

type scope struct {
	role Role
	repo int64
}

type grant struct {
	token      core.Secret
	leases     map[*Lease]struct{}
	expires    time.Time
	scope      scope
	generation uint64
	usable     bool
}

// App owns its own copy of a vault-loaded key. Close revokes all outstanding grants.
type App struct {
	principal    *Principal
	client       *http.Client
	now          func() time.Time
	current      map[scope]*grant
	owned        map[*grant]struct{}
	privateKey   core.Secret
	issuer       string
	baseURL      string
	installation int64
	generation   uint64
	mu           sync.Mutex
	closed       bool
}

// Lease is one trusted operation's token. Release destroys its local secret even if revocation fails.
// Leases are not worker credentials; retain failed revocations in App until Close can retry.
type Lease struct {
	app   *App
	grant *grant
	token core.Secret
}

func NewApp(issuer string, installation int64, privateKey core.Secret) (*App, error) {
	if !issuerPattern.MatchString(issuer) || installation <= 0 {
		return nil, errors.New("GitHub App issuer and installation ID must be explicitly configured")
	}
	if _, err := parseKey(privateKey); err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &App{
		issuer: issuer, installation: installation, privateKey: core.NewSecretString(privateKey.Reveal()),
		current: map[scope]*grant{}, owned: map[*grant]struct{}{}, now: time.Now, baseURL: "https://api.github.com",
		client: &http.Client{Timeout: 30 * time.Second, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}, nil
}

// Token returns a borrowed secret which is destroyed on Release or App.Close.
func (l *Lease) Token() core.Secret { return l.token }

// Generation changes whenever a token is minted, including expiry rotation.
// Conditional HTTP caches must include it in their key, not infer identity from token shape.
func (l *Lease) Generation() uint64 { return l.grant.generation }

func (a *App) Acquire(ctx context.Context, repositoryID int64, role Role) (*Lease, error) {
	requested, err := permissions(role)
	if err != nil || repositoryID <= 0 {
		return nil, errors.New("GitHub App token requires one repository ID and a known role")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil, errors.New("GitHub App identity is closed")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := scope{repo: repositoryID, role: role}
	entry := a.current[key]
	if entry == nil || !entry.usable || entry.token.IsZero() || !a.now().Add(2*time.Minute).Before(entry.expires) {
		entry, err = a.mint(ctx, key, requested)
		if err != nil {
			return nil, err
		}
		a.current[key] = entry
	}
	lease := &Lease{app: a, grant: entry, token: core.NewSecretString(entry.token.Reveal())}
	entry.leases[lease] = struct{}{}
	return lease, nil
}

func (a *App) mint(ctx context.Context, key scope, requested map[string]string) (*grant, error) {
	jwt, err := signJWT(a.issuer, a.privateKey, a.now())
	if err != nil {
		return nil, err
	}
	defer jwt.Destroy()
	data, _ := json.Marshal(struct {
		Permissions   map[string]string `json:"permissions"`
		RepositoryIDs []int64           `json:"repository_ids"`
	}{requested, []int64{key.repo}})
	path := "/app/installations/" + strconv.FormatInt(a.installation, 10) + "/access_tokens"
	body, err := a.request(ctx, http.MethodPost, path, jwt, data, http.StatusCreated)
	if err != nil {
		return nil, err
	}
	defer clear(body)
	// GitHub adds response fields over time. Validate ambiguity first, then decode only the grant fields.
	var fields map[string]json.RawMessage
	if strictjson.Decode(body, 1<<20, &fields) != nil {
		return nil, errors.New("GitHub returned an ambiguous installation token response")
	}
	var token string
	if json.Unmarshal(fields["token"], &token) != nil || !validToken(token) {
		return nil, errors.New("GitHub returned an invalid installation token")
	}
	for owned := range a.owned {
		if owned.token.Reveal() == token {
			return nil, errors.New("GitHub reused an outstanding installation token")
		}
	}
	entry := &grant{token: core.NewSecretString(token), scope: key, leases: map[*Lease]struct{}{}}
	a.owned[entry] = struct{}{}
	var expires time.Time
	var granted map[string]string
	var repositories []struct {
		ID int64 `json:"id"`
	}
	expected := maps.Clone(requested)
	expected["metadata"] = "read"
	if json.Unmarshal(fields["expires_at"], &expires) != nil ||
		json.Unmarshal(fields["permissions"], &granted) != nil ||
		json.Unmarshal(fields["repositories"], &repositories) != nil ||
		len(repositories) != 1 || repositories[0].ID != key.repo ||
		!expires.After(a.now().Add(2*time.Minute)) || expires.After(a.now().Add(time.Hour+time.Minute)) ||
		!samePermissions(granted, expected) {
		cleanup := a.revoke(ctx, entry)
		return nil, errors.Join(errors.New("GitHub installation token does not match its repository, permissions or expiry"), cleanup)
	}
	a.generation++
	entry.generation, entry.expires, entry.usable = a.generation, expires, true
	return entry, nil
}

func samePermissions(granted, expected map[string]string) bool {
	// Metadata read is implicit and may be omitted from the response.
	if granted == nil {
		return false
	}
	if metadata, exists := granted["metadata"]; exists && metadata != "read" {
		return false
	}
	copy := maps.Clone(granted)
	copy["metadata"] = "read"
	return maps.Equal(copy, expected)
}

func validToken(token string) bool {
	if len(token) == 0 || len(token) > 16<<10 {
		return false
	}
	for _, char := range token {
		if char < 33 || char > 126 {
			return false
		}
	}
	return true
}

func (a *App) request(ctx context.Context, method, path string, token core.Secret, body []byte, status int) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, a.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("cannot construct GitHub identity request")
	}
	if !token.IsZero() {
		req.Header.Set("Authorization", "Bearer "+token.Reveal())
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Api-Version", "2026-03-10")
	req.Header.Set("User-Agent", "mint")
	response, err := a.client.Do(req)
	if err != nil {
		return nil, errors.New("GitHub identity request failed")
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != status {
		if response.StatusCode == http.StatusTooManyRequests || response.StatusCode == http.StatusForbidden {
			if delay, ok := retryAfter(response.Header.Get("Retry-After"), a.now()); ok {
				return nil, core.ErrRateLimited{RetryAfter: delay}
			}
		}
		return nil, fmt.Errorf("GitHub identity returned HTTP %d", response.StatusCode)
	}
	if status == http.StatusNoContent {
		return nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
	if err != nil || len(data) > 1<<20 {
		clear(data)
		return nil, errors.New("GitHub identity response exceeds its byte budget")
	}
	return data, nil
}

func retryAfter(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds >= 0 && seconds <= 24*60*60 {
		return time.Duration(seconds) * time.Second, true
	}
	if deadline, err := http.ParseTime(value); err == nil {
		delay := deadline.Sub(now)
		if delay >= 0 && delay <= 24*time.Hour {
			return delay, true
		}
	}
	return 0, false
}

func (l *Lease) Release(ctx context.Context) error {
	a := l.app
	a.mu.Lock()
	defer a.mu.Unlock()
	l.token.Destroy()
	delete(l.grant.leases, l)
	if len(l.grant.leases) == 0 {
		return a.revoke(ctx, l.grant)
	}
	return nil
}

func (a *App) revoke(ctx context.Context, entry *grant) error {
	if _, exists := a.owned[entry]; !exists {
		return nil
	}
	entry.usable = false
	if a.current[entry.scope] == entry {
		delete(a.current, entry.scope)
	}
	if entry.expires.IsZero() || a.now().Before(entry.expires) {
		_, err := a.request(ctx, http.MethodDelete, "/installation/token", entry.token, nil, http.StatusNoContent)
		if err != nil {
			return err
		}
	}
	entry.token.Destroy()
	delete(a.owned, entry)
	return nil
}

// Close prevents new leases and revokes all grants, including failed Release attempts.
// A failed Close can be retried with a fresh bounded cleanup context.
func (a *App) Close(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closed = true
	a.privateKey.Destroy()
	var result error
	for entry := range a.owned {
		for lease := range entry.leases {
			lease.token.Destroy()
			delete(entry.leases, lease)
		}
		result = errors.Join(result, a.revoke(ctx, entry))
	}
	return result
}
