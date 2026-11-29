package source

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/githubapi"
)

const maxPages = 100
const maxEvents = 10_000

var repositoryPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*$`)
var digestPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

type GitHub struct {
	since         time.Time
	api           githubapi.API
	seen          map[string]time.Time
	repository    string
	defaultBranch string
	repositoryID  int64
	mu            sync.Mutex
}

func NewGitHub(api githubapi.API, repository string, repositoryID int64) (*GitHub, error) {
	repository = strings.TrimPrefix(repository, "github.com/")
	if api == nil || !repositoryPattern.MatchString(repository) || repositoryID <= 0 {
		return nil, errors.New("GitHub source requires a scoped client and numeric repository identity")
	}
	return &GitHub{api: api, repository: repository, repositoryID: repositoryID, seen: make(map[string]time.Time)}, nil
}

func (g *GitHub) prefix() string { return "/repos/" + g.repository }

func (g *GitHub) metadata(ctx context.Context) error {
	response, err := g.api.Request(ctx, http.MethodGet, g.prefix(), nil)
	if err != nil {
		return err
	}
	var metadata struct {
		Name   string `json:"full_name"`
		Branch string `json:"default_branch"`
		ID     int64  `json:"id"`
	}
	if response == nil || json.Unmarshal(response.Body, &metadata) != nil ||
		metadata.ID != g.repositoryID || !strings.EqualFold(metadata.Name, g.repository) ||
		metadata.Branch == "" || strings.ContainsAny(metadata.Branch, "%\\\x00\r\n") {
		return errors.New("GitHub repository identity does not match the configured project")
	}
	g.defaultBranch = metadata.Branch
	return nil
}

func (g *GitHub) pages(ctx context.Context, target string) ([]json.RawMessage, time.Duration, error) {
	var objects []json.RawMessage
	visited := make(map[string]bool)
	var after time.Duration
	for page := 0; target != ""; page++ {
		if page >= maxPages || visited[target] {
			return nil, 0, errors.New("GitHub discovery pagination exceeds its budget or repeats")
		}
		visited[target] = true
		response, err := g.api.Request(ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil, 0, err
		}
		var batch []json.RawMessage
		if response == nil || json.Unmarshal(response.Body, &batch) != nil || batch == nil || len(objects)+len(batch) > maxEvents {
			return nil, 0, errors.New("GitHub discovery returned invalid or oversized records")
		}
		objects = append(objects, batch...)
		after = max(after, response.PollAfter)
		target = response.Next
	}
	return objects, after, nil
}

type user struct {
	Login string `json:"login"`
	ID    int64  `json:"id"`
}

type issue struct {
	Updated time.Time `json:"updated_at"`
	Title   string    `json:"title"`
	Body    string    `json:"body"`
	State   string    `json:"state"`
	User    user      `json:"user"`
	Labels  []struct {
		Name string `json:"name"`
	} `json:"labels"`
	Pull   json.RawMessage `json:"pull_request"`
	ID     int64           `json:"id"`
	Number int             `json:"number"`
}

func (g *GitHub) event(kind string, id int64, number int, sender user, subject, body string, attrs map[string]string) (core.Event, error) {
	if id <= 0 || number <= 0 || sender.ID <= 0 || sender.Login == "" ||
		len(subject) > 1024 || len(body) > 1<<20 || !utf8.ValidString(body) || !utf8.ValidString(subject) {
		return core.Event{}, errors.New("GitHub discovery returned an invalid event identity or text")
	}
	attrs["repository_id"] = strconv.FormatInt(g.repositoryID, 10)
	attrs["repository"] = g.repository
	attrs["number"] = strconv.Itoa(number)
	attrs["sender_id"] = strconv.FormatInt(sender.ID, 10)
	key := fmt.Sprintf("github:%d:%s:%d", g.repositoryID, kind, id)
	return core.Event{ID: key, Source: "github", Kind: kind, Subject: subject, Body: body,
		Sender: core.Identity{Scheme: "github", ID: sender.Login, Display: sender.Login},
		Thread: core.ThreadRef{Source: "github", Key: strconv.Itoa(number)}, Attrs: attrs, Verified: true}, nil
}

func (g *GitHub) Poll(ctx context.Context) (Batch, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.metadata(ctx); err != nil {
		return Batch{}, err
	}
	started := time.Now().UTC()
	since := ""
	issueState := "open"
	commentSince := "&since=" + url.QueryEscape(started.Add(-24*time.Hour).Format(time.RFC3339))
	if !g.since.IsZero() {
		since = "&since=" + url.QueryEscape(g.since.Add(-2*time.Second).Format(time.RFC3339))
		issueState = "all"
		commentSince = since
	}
	var result Batch
	var records []struct {
		at  time.Time
		key string
	}
	for _, endpoint := range []string{
		"/issues?state=" + issueState + "&sort=updated&direction=asc&per_page=100" + since,
		"/issues/comments?sort=updated&direction=asc&per_page=100" + commentSince,
		"/pulls?state=open&sort=updated&direction=asc&per_page=100",
		"/labels?per_page=100",
	} {
		objects, after, err := g.pages(ctx, g.prefix()+endpoint)
		if err != nil {
			return Batch{}, err
		}
		result.PollAfter = max(result.PollAfter, after)
		for _, object := range objects {
			var event core.Event
			switch {
			case strings.HasPrefix(endpoint, "/labels"):
				continue
			case strings.HasPrefix(endpoint, "/issues/comments"):
				var comment struct {
					Updated  time.Time `json:"updated_at"`
					IssueURL string    `json:"issue_url"`
					Body     string    `json:"body"`
					User     user      `json:"user"`
					ID       int64     `json:"id"`
				}
				if json.Unmarshal(object, &comment) != nil {
					return Batch{}, errors.New("GitHub comment is malformed")
				}
				prefix := "https://api.github.com" + g.prefix() + "/issues/"
				number, parseErr := strconv.Atoi(strings.TrimPrefix(comment.IssueURL, prefix))
				if parseErr != nil || !strings.HasPrefix(comment.IssueURL, prefix) {
					return Batch{}, errors.New("GitHub comment is outside its repository")
				}
				event, err = g.event("pr_comment", comment.ID, number, comment.User, "", comment.Body,
					map[string]string{"updated_at": comment.Updated.Format(time.RFC3339Nano), "comment_id": strconv.FormatInt(comment.ID, 10)})
			default:
				var item issue
				if json.Unmarshal(object, &item) != nil {
					return Batch{}, errors.New("GitHub issue or pull request is malformed")
				}
				kind := "issue"
				if strings.HasPrefix(endpoint, "/pulls") {
					kind = "pr"
				} else if len(item.Pull) != 0 {
					if item.State != "closed" {
						continue
					}
					kind = "pr"
				}
				labels := make([]string, 0, len(item.Labels))
				for _, label := range item.Labels {
					labels = append(labels, label.Name)
				}
				encoded, _ := json.Marshal(labels)
				event, err = g.event(kind, item.ID, item.Number, item.User, item.Title, item.Body,
					map[string]string{"labels": string(encoded), "state": item.State, "updated_at": item.Updated.Format(time.RFC3339Nano)})
			}
			if err != nil {
				return Batch{}, err
			}
			encoded, _ := json.Marshal(event)
			digest := sha256.Sum256(encoded)
			dedupe := event.ID + ":" + hex.EncodeToString(digest[:])
			if _, exists := g.seen[dedupe]; exists {
				continue
			}
			result.Events = append(result.Events, event)
			records = append(records, struct {
				at  time.Time
				key string
			}{key: dedupe, at: started})
			if len(result.Events) > maxEvents {
				return Batch{}, errors.New("GitHub event batch exceeds its budget")
			}
		}
	}
	for _, record := range records {
		g.seen[record.key] = record.at
	}
	for key, at := range g.seen {
		if started.Sub(at) > 24*time.Hour {
			delete(g.seen, key)
		}
	}
	if len(g.seen) > 50_000 {
		g.seen = make(map[string]time.Time)
	}
	g.since = started
	return result, nil
}

func (g *GitHub) Reply(ctx context.Context, thread core.ThreadRef, message core.Message) error {
	number, err := strconv.Atoi(thread.Key)
	if thread.Source != "github" || err != nil || number <= 0 || len(message.Text) > 64<<10 || !utf8.ValidString(message.Text) {
		return errors.New("invalid GitHub reply thread or text")
	}
	_, err = g.api.Request(ctx, http.MethodPost, g.prefix()+fmt.Sprintf("/issues/%d/comments", number),
		map[string]string{"body": message.Text})
	return err
}

type File struct {
	Mode string
	Data []byte
}

type Snapshot struct {
	Files         map[string]File
	Head          string
	DefaultBranch string
}

func (g *GitHub) DefaultBranch(ctx context.Context) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.metadata(ctx); err != nil {
		return "", err
	}
	return g.defaultBranch, nil
}

func (g *GitHub) Thread(ctx context.Context, number int) (core.Event, error) {
	if number <= 0 {
		return core.Event{}, errors.New("source thread number must be positive")
	}
	var item issue
	if err := g.read(ctx, fmt.Sprintf("/issues/%d", number), &item); err != nil {
		return core.Event{}, err
	}
	if item.Number != number {
		return core.Event{}, errors.New("source thread identity does not match the requested number")
	}
	labels := make([]string, 0, len(item.Labels))
	for _, label := range item.Labels {
		labels = append(labels, label.Name)
	}
	encoded, _ := json.Marshal(labels)
	return g.event("issue", item.ID, item.Number, item.User, item.Title, item.Body,
		map[string]string{"labels": string(encoded), "state": item.State})
}

// DefaultSnapshot pins all repository input, including .mint guidance, to the default branch.
func (g *GitHub) DefaultSnapshot(ctx context.Context) (*Snapshot, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.metadata(ctx); err != nil {
		return nil, err
	}
	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := g.read(ctx, "/git/ref/heads/"+url.PathEscape(g.defaultBranch), &ref); err != nil {
		return nil, err
	}
	files, err := g.files(ctx, ref.Object.SHA)
	if err != nil {
		return nil, err
	}
	return &Snapshot{Files: files, Head: ref.Object.SHA, DefaultBranch: g.defaultBranch}, nil
}

// Files reads an exact previously verified commit, never a caller-selected moving ref.
func (g *GitHub) Files(ctx context.Context, commit string) (map[string]File, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.files(ctx, commit)
}

func (g *GitHub) read(ctx context.Context, target string, output any) error {
	response, err := g.api.Request(ctx, http.MethodGet, g.prefix()+target, nil)
	if err != nil {
		return err
	}
	if response == nil || json.Unmarshal(response.Body, output) != nil {
		return errors.New("GitHub snapshot response is malformed")
	}
	return nil
}

func (g *GitHub) files(ctx context.Context, commit string) (map[string]File, error) {
	if !digestPattern.MatchString(commit) {
		return nil, errors.New("GitHub snapshot requires an exact commit SHA")
	}
	var metadata struct {
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if err := g.read(ctx, "/git/commits/"+commit, &metadata); err != nil {
		return nil, err
	}
	if !digestPattern.MatchString(metadata.Tree.SHA) {
		return nil, errors.New("GitHub snapshot has an invalid tree")
	}
	var tree struct {
		Entries []struct {
			Path string `json:"path"`
			Mode string `json:"mode"`
			Type string `json:"type"`
			SHA  string `json:"sha"`
		} `json:"tree"`
		Truncated bool `json:"truncated"`
	}
	if err := g.read(ctx, "/git/trees/"+metadata.Tree.SHA+"?recursive=1", &tree); err != nil {
		return nil, err
	}
	if tree.Truncated || len(tree.Entries) > 8192 {
		return nil, errors.New("GitHub snapshot tree exceeds its budget")
	}
	files := make(map[string]File)
	total := 0
	for _, entry := range tree.Entries {
		if entry.Type == "tree" {
			continue
		}
		if entry.Path == "" || path.Clean(entry.Path) != entry.Path || !filepath.IsLocal(filepath.FromSlash(entry.Path)) ||
			strings.ContainsAny(entry.Path, "\\\x00\r\n:") || strings.HasPrefix(entry.Path, ".git/") ||
			!slices.Contains([]string{"100644", "100755"}, entry.Mode) || entry.Type != "blob" ||
			!digestPattern.MatchString(entry.SHA) {
			return nil, errors.New("GitHub snapshot contains an unsafe or unsupported file")
		}
		if strings.HasPrefix(entry.Path, ".mint/runs/") || strings.HasPrefix(entry.Path, ".mint-cache/") {
			continue
		}
		if _, duplicate := files[entry.Path]; duplicate {
			return nil, errors.New("GitHub snapshot contains duplicate paths")
		}
		var blob struct {
			Content  string `json:"content"`
			Encoding string `json:"encoding"`
			SHA      string `json:"sha"`
		}
		if err := g.read(ctx, "/git/blobs/"+entry.SHA, &blob); err != nil {
			return nil, err
		}
		data, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(blob.Content, "\n", ""))
		total += len(data)
		if err != nil || len(data) > 1<<20 || total > 32<<20 || blob.Encoding != "base64" || blob.SHA != entry.SHA {
			return nil, errors.New("GitHub snapshot blob exceeds its budget or encoding")
		}
		hash := sha1.New()
		_, _ = fmt.Fprintf(hash, "blob %d\x00", len(data))
		_, _ = hash.Write(data)
		if hex.EncodeToString(hash.Sum(nil)) != entry.SHA {
			return nil, errors.New("GitHub snapshot blob digest does not verify")
		}
		files[entry.Path] = File{Data: data, Mode: entry.Mode}
	}
	return files, nil
}
