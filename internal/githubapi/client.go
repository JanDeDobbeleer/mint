// Package githubapi provides repository-scoped authenticated JSON requests for trusted Mint code.
package githubapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/secretfilter"
	"github.com/JanDeDobbeleer/mint/internal/strictjson"
)

const maxResponse = 16 << 20

// CacheKeyInfo is the independent vault HKDF context for encrypted HTTP caches.
const CacheKeyInfo = "mint:github-http-cache:v1"

var repoPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*$`)
var nextPattern = regexp.MustCompile(`<([^<>]+)>\s*;\s*rel="next"`)
var etagPattern = regexp.MustCompile(`^(W/)?"[\x21\x23-\x7e]*"$`)

type Client struct {
	http       *http.Client
	now        func() time.Time
	root       *os.Root
	gate       chan struct{}
	source     CredentialSource
	token      core.Secret
	cacheKey   core.Secret
	repository string
	baseURL    string
	nextWrite  time.Time
	notBefore  time.Time
	metrics    Metrics
	generation uint64
	mu         sync.Mutex
	closed     bool
}

// Credential is a scoped lease owned by trusted host code, never an agent tool argument.
type Credential interface {
	Token() core.Secret
	Generation() uint64
	Release(context.Context) error
}

type CredentialSource func(context.Context, string, string) (Credential, error)

type API interface {
	Request(context.Context, string, string, any) (*Response, error)
}

type CredentialCleanupError struct{}

func (CredentialCleanupError) Error() string { return "scoped GitHub credential cleanup failed" }
func (CredentialCleanupError) NonRetryable() {}

func NewWithSource(repository string, source CredentialSource, directory string, key core.Secret) (*Client, error) {
	if source == nil {
		return nil, errors.New("GitHub client requires a scoped credential source")
	}
	placeholder := core.NewSecretString("unused-source-credential")
	defer placeholder.Destroy()
	client, err := New(repository, placeholder, 1, directory, key)
	if err != nil {
		return nil, err
	}
	client.token.Destroy()
	client.source = source
	return client, nil
}

type Response struct {
	Next        string
	Body        json.RawMessage
	PollAfter   time.Duration
	Status      int
	NotModified bool
}

// Metrics belongs to one token generation and contains no credentials or response bodies.
type Metrics struct {
	Reset       time.Time
	Limit       int64
	Remaining   int64
	Used        int64
	Requests    uint64
	NotModified uint64
	Generation  uint64
	RateKnown   bool
}

type APIError struct{ Status int }

func (e APIError) Error() string { return fmt.Sprintf("GitHub API returned HTTP %d", e.Status) }

func (e APIError) RetryDelay() (time.Duration, bool) {
	return 0, e.Status == http.StatusRequestTimeout || e.Status >= 500 && e.Status <= 599
}

type RequestError struct{}

func (RequestError) Error() string                     { return "authenticated GitHub request failed" }
func (RequestError) RetryDelay() (time.Duration, bool) { return 0, true }

// New copies the token and optional 32-byte vault-derived cache key.
// The cache directory is operator-owned storage outside all workload/controller grants.
// Passing an empty directory disables caching; it never permits unauthenticated requests.
func New(repository string, token core.Secret, generation uint64, cacheDirectory string, cacheKey core.Secret) (*Client, error) {
	if !repoPattern.MatchString(repository) || generation == 0 || !validToken(token.Reveal()) {
		return nil, errors.New("GitHub client requires a repository, token and token generation")
	}
	var root *os.Root
	if cacheDirectory != "" {
		if !filepath.IsAbs(cacheDirectory) || len(cacheKey.Reveal()) != 32 {
			return nil, errors.New("GitHub cache requires absolute operator storage and a 32-byte derived key")
		}
		if err := os.MkdirAll(cacheDirectory, 0o700); err != nil {
			return nil, errors.New("cannot initialize GitHub cache storage")
		}
		var err error
		root, err = os.OpenRoot(cacheDirectory)
		if err != nil {
			return nil, errors.New("cannot open GitHub cache storage")
		}
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &Client{
		http: &http.Client{Timeout: 30 * time.Second, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
		now: time.Now, root: root, gate: make(chan struct{}, 1),
		token: core.NewSecretString(token.Reveal()), cacheKey: core.NewSecretString(cacheKey.Reveal()),
		repository: repository, generation: generation, baseURL: "https://api.github.com",
		metrics: Metrics{Generation: generation},
	}, nil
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

func (c *Client) scopedURL(target string) (string, error) {
	u, err := url.Parse(target)
	if err != nil {
		return "", errors.New("GitHub request URL is not canonical")
	}
	prefix := "/repos/" + c.repository
	refPath := strings.HasPrefix(u.Path, prefix+"/git/ref/heads/") || strings.HasPrefix(u.Path, prefix+"/git/refs/heads/")
	if u.RawPath != "" && refPath && strings.ReplaceAll(strings.ToLower(u.RawPath), "%2f", "/") != strings.ToLower(u.Path) {
		return "", errors.New("GitHub ref path contains unsupported encoding")
	}
	if u.User != nil || u.Opaque != "" || u.Fragment != "" || (u.RawPath != "" && !refPath) ||
		strings.ContainsAny(target, "\\\r\n\x00") || strings.ContainsAny(u.Path, "%\\\r\n\x00") ||
		path.Clean(u.Path) != strings.TrimSuffix(u.Path, "/") {
		return "", errors.New("GitHub request URL is not canonical")
	}
	origin, _ := url.Parse(c.baseURL)
	if u.IsAbs() {
		if u.Scheme != origin.Scheme || u.Host != origin.Host {
			return "", errors.New("GitHub request URL is outside its authenticated origin")
		}
	} else {
		if u.Host != "" || !strings.HasPrefix(u.Path, "/") {
			return "", errors.New("GitHub request requires an absolute repository path")
		}
		u.Scheme, u.Host = origin.Scheme, origin.Host
	}
	if u.Path != prefix && !strings.HasPrefix(u.Path, prefix+"/") {
		return "", errors.New("GitHub request URL is outside its repository")
	}
	return u.String(), nil
}

// Request serializes requests and spaces writes by at least one second.
// Mutations are never retried automatically. The caller owns bounded retry policy.
func (c *Client) Request(ctx context.Context, method, target string, input any) (result *Response, returned error) {
	if method != http.MethodGet && method != http.MethodPost && method != http.MethodPatch &&
		method != http.MethodPut && method != http.MethodDelete {
		return nil, errors.New("unsupported GitHub request method")
	}
	if method == http.MethodGet && input != nil {
		return nil, errors.New("conditional GitHub reads cannot carry a request body")
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case c.gate <- struct{}{}:
	}
	defer func() { <-c.gate }()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, errors.New("GitHub client is closed")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	address, err := c.scopedURL(target)
	if err != nil {
		return nil, err
	}
	if delay := c.notBefore.Sub(c.now()); delay > 0 {
		return nil, core.ErrRateLimited{RetryAfter: delay}
	}
	write := method != http.MethodGet
	if write {
		if err := wait(ctx, c.nextWrite.Sub(c.now())); err != nil {
			return nil, err
		}
	}
	var body []byte
	if input != nil {
		body, err = json.Marshal(input)
		if err != nil || !validJSON(body) {
			return nil, errors.New("GitHub request exceeds its JSON budget")
		}
		defer clear(body)
	}
	if c.source != nil {
		lease, err := c.source(ctx, method, address)
		if err != nil {
			return nil, err
		}
		if lease == nil {
			return nil, errors.New("GitHub credential source returned no lease")
		}
		defer func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := lease.Release(cleanup); err != nil {
				c.closed = true
				returned = errors.Join(returned, CredentialCleanupError{})
			}
			c.token = core.Secret{}
		}()
		if !validToken(lease.Token().Reveal()) || lease.Generation() == 0 {
			return nil, errors.New("GitHub credential source returned an invalid lease")
		}
		c.token, c.generation = lease.Token(), lease.Generation()
		if c.metrics.Generation != c.generation {
			c.metrics = Metrics{Generation: c.generation}
		}
	}
	var cached *cacheEntry
	if !write {
		cached = c.loadCache(address)
	}
	req, err := http.NewRequestWithContext(ctx, method, address, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("cannot construct GitHub request")
	}
	req.Header.Set("Authorization", "Bearer "+c.token.Reveal())
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Api-Version", "2026-03-10")
	req.Header.Set("User-Agent", "mint")
	if cached != nil {
		req.Header.Set("If-None-Match", cached.ETag)
		defer clear(cached.Body)
	}
	c.metrics.Requests++
	response, err := c.http.Do(req)
	if write {
		c.nextWrite = c.now().Add(time.Second)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, RequestError{}
	}
	defer func() { _ = response.Body.Close() }()
	c.recordRate(response.Header)
	if response.StatusCode == http.StatusTooManyRequests ||
		(response.StatusCode == http.StatusForbidden &&
			(response.Header.Get("Retry-After") != "" || (c.metrics.RateKnown && c.metrics.Remaining == 0))) {
		delay := c.rateDelay(response.Header)
		c.notBefore = c.now().Add(delay)
		return nil, core.ErrRateLimited{RetryAfter: delay}
	}
	if response.StatusCode == http.StatusNotModified {
		if write || cached == nil {
			return nil, errors.New("GitHub returned 304 without an authenticated cached representation")
		}
		c.metrics.NotModified++
		cached.PollAfter = max(cached.PollAfter, seconds(response.Header.Get("X-Poll-Interval")))
		if response.Header.Get("Link") != "" {
			if cached.Next, err = c.nextURL(response.Header.Get("Link")); err != nil {
				return nil, err
			}
		}
		if noStore(response.Header.Get("Cache-Control")) {
			if err := c.evictCache(address); err != nil {
				return nil, err
			}
		} else {
			if tag := response.Header.Get("ETag"); validETag(tag) {
				cached.ETag = tag
			}
			cached.Saved = c.now()
			if err := c.saveCache(address, *cached); err != nil {
				return nil, err
			}
		}
		return &Response{Body: append(json.RawMessage(nil), cached.Body...), Next: cached.Next,
			PollAfter: cached.PollAfter, Status: http.StatusNotModified, NotModified: true}, nil
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		if response.StatusCode == http.StatusForbidden && secondaryLimit(response.Body) {
			c.notBefore = c.now().Add(time.Minute)
			return nil, core.ErrRateLimited{RetryAfter: time.Minute}
		}
		return nil, APIError{Status: response.StatusCode}
	}
	result = &Response{Status: response.StatusCode}
	if response.StatusCode == http.StatusNoContent {
		return result, nil
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxResponse+1))
	if err != nil || !validJSON(data) {
		clear(data)
		return nil, errors.New("GitHub response is malformed or exceeds its JSON budget")
	}
	if containsCredential(data, c.token) {
		clear(data)
		return nil, errors.New("GitHub response contains a protected credential")
	}
	result.Body = data
	if result.Next, err = c.nextURL(response.Header.Get("Link")); err != nil {
		clear(data)
		return nil, err
	}
	result.PollAfter = seconds(response.Header.Get("X-Poll-Interval"))
	if !write {
		if response.StatusCode == http.StatusOK && validETag(response.Header.Get("ETag")) && !noStore(response.Header.Get("Cache-Control")) {
			err = c.saveCache(address, cacheEntry{
				ETag: response.Header.Get("ETag"), Body: data, Next: result.Next, PollAfter: result.PollAfter, Saved: c.now(),
			})
		} else {
			err = c.evictCache(address)
		}
		if err != nil {
			clear(data)
			return nil, err
		}
	}
	return result, nil
}

func validJSON(data []byte) bool {
	var value any
	return strictjson.Decode(data, maxResponse, &value) == nil
}

func containsCredential(data []byte, token core.Secret) bool {
	var value any
	if json.Unmarshal(data, &value) != nil {
		return true
	}
	secrets := []core.Secret{token}
	check := func(text string) bool {
		if secretfilter.Redact(text, secrets) != text {
			return true
		}
		for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
			decoded, err := encoding.DecodeString(strings.ReplaceAll(text, "\n", ""))
			if err == nil && secretfilter.Redact(string(decoded), secrets) != string(decoded) {
				clear(decoded)
				return true
			}
			clear(decoded)
		}
		return false
	}
	var walk func(any) bool
	walk = func(value any) bool {
		switch v := value.(type) {
		case string:
			return check(v)
		case []any:
			return slices.ContainsFunc(v, walk)
		case map[string]any:
			for key, item := range v {
				if check(key) || walk(item) {
					return true
				}
			}
		}
		return false
	}
	return walk(value)
}

func validETag(value string) bool { return len(value) <= 1024 && etagPattern.MatchString(value) }

func secondaryLimit(body io.Reader) bool {
	data, err := io.ReadAll(io.LimitReader(body, (64<<10)+1))
	defer clear(data)
	if err != nil || len(data) > 64<<10 {
		return false
	}
	var response struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(data, &response) != nil {
		return false
	}
	message := strings.ToLower(response.Message)
	return strings.Contains(message, "secondary rate limit") || strings.Contains(message, "api rate limit exceeded")
}

func noStore(value string) bool {
	for directive := range strings.SplitSeq(value, ",") {
		if strings.EqualFold(strings.TrimSpace(directive), "no-store") {
			return true
		}
	}
	return false
}

func (c *Client) nextURL(link string) (string, error) {
	if len(link) > 8192 {
		return "", errors.New("GitHub pagination header exceeds its budget")
	}
	matches := nextPattern.FindAllStringSubmatch(link, -1)
	if len(matches) > 1 {
		return "", errors.New("GitHub pagination is ambiguous")
	}
	if len(matches) == 0 {
		return "", nil
	}
	return c.scopedURL(matches[0][1])
}

func seconds(value string) time.Duration {
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n < 0 || n > 24*60*60 {
		return 0
	}
	return time.Duration(n) * time.Second
}

func (c *Client) recordRate(header http.Header) {
	limit, e1 := strconv.ParseInt(header.Get("X-RateLimit-Limit"), 10, 64)
	remaining, e2 := strconv.ParseInt(header.Get("X-RateLimit-Remaining"), 10, 64)
	reset, e3 := strconv.ParseInt(header.Get("X-RateLimit-Reset"), 10, 64)
	used, _ := strconv.ParseInt(header.Get("X-RateLimit-Used"), 10, 64)
	c.metrics.RateKnown = e1 == nil && e2 == nil && e3 == nil && limit >= 0 && remaining >= 0 &&
		remaining <= limit && used >= 0 && reset >= 0 && reset <= 253402300799
	if c.metrics.RateKnown {
		c.metrics.Limit, c.metrics.Remaining, c.metrics.Used, c.metrics.Reset = limit, remaining, used, time.Unix(reset, 0)
	}
}

func (c *Client) rateDelay(header http.Header) time.Duration {
	delay := seconds(header.Get("Retry-After"))
	if deadline, err := http.ParseTime(header.Get("Retry-After")); err == nil {
		delay = max(delay, deadline.Sub(c.now()))
	}
	if c.metrics.RateKnown && c.metrics.Remaining == 0 {
		delay = max(delay, c.metrics.Reset.Sub(c.now()))
	}
	if delay <= 0 {
		delay = time.Minute
	}
	return min(delay, 24*time.Hour)
}

func wait(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (c *Client) Metrics() Metrics {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.metrics
}

func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.token.Destroy()
	c.cacheKey.Destroy()
	if c.root != nil {
		err := c.root.Close()
		c.root = nil
		return err
	}
	return nil
}
