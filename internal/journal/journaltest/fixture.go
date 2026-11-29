// Package journaltest provides an in-memory GitHub API fixture for tests.
package journaltest

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JanDeDobbeleer/mint/internal/githubapi"
)

// File is a repository file; Mode is a Git mode such as "100644" or "100755".
type File struct {
	Mode string
	Data []byte
}

// Commit is a snapshot of a simulated Git commit.
type Commit struct {
	SHA     string
	Tree    string
	Message string
	Parents []string
}

// Request is a recorded API call. Body is a JSON copy of the input.
type Request struct {
	Method string
	Path   string
	Body   json.RawMessage
}

// Hook can intercept any request. Return handled=false to use the built-in API.
// Hooks run without the fixture mutex and can call fixture methods.
type Hook func(context.Context, string, string, any) (response *githubapi.Response, err error, handled bool)

type entry struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	Type string `json:"type"`
	SHA  string `json:"sha"`
}

type comment struct {
	Updated time.Time `json:"updated_at"`
	App     *struct {
		ID int64 `json:"id"`
	} `json:"performed_via_github_app,omitempty"`
	Body     string `json:"body"`
	IssueURL string `json:"issue_url"`
	User     struct {
		Login string `json:"login"`
		ID    int64  `json:"id"`
	} `json:"user"`
	ID int64 `json:"id"`
}

// Fixture is a concurrent-safe, repository-scoped GitHub API simulator.
type Fixture struct {
	hook          Hook
	refs          map[string]string
	commits       map[string]Commit
	trees         map[string]map[string]entry
	blobs         map[string][]byte
	comments      map[int64][]comment
	defaultBranch string
	repository    string
	mergeMode     string
	requests      []Request
	repositoryID  int64
	userID        int64
	appID         int64
	serial        uint64
	commentID     int64
	pageSize      int
	mu            sync.Mutex
}

var _ githubapi.API = (*Fixture)(nil)

// New creates repository acme/mint (ID 1), main, and bot user 42 / app 99.
func New(t *testing.T) *Fixture {
	t.Helper()
	f := &Fixture{repository: "acme/mint", repositoryID: 1, defaultBranch: "main", userID: 42, appID: 99,
		refs: map[string]string{}, commits: map[string]Commit{}, trees: map[string]map[string]entry{},
		blobs: map[string][]byte{}, comments: map[int64][]comment{}}
	tree := f.newTree(nil)
	base := f.newCommit(tree, nil, "initial")
	f.refs["main"] = base
	return f
}

// SetRepository changes the repository identity and carries the current default head to branch.
func (f *Fixture) SetRepository(repository string, repositoryID int64, branch string) error {
	if repositoryID <= 0 || !validRepository(repository) || !validRef(branch) {
		return errors.New("invalid fixture repository")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	head := f.refs[f.defaultBranch]
	if _, ok := f.refs[branch]; !ok {
		f.refs[branch] = head
	}
	f.repository, f.repositoryID, f.defaultBranch = repository, repositoryID, branch
	return nil
}

// SetAuthor sets the numeric comment author and optional GitHub App ID.
func (f *Fixture) SetAuthor(userID, appID int64) error {
	if userID <= 0 || appID < 0 {
		return errors.New("invalid fixture author")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.userID, f.appID = userID, appID
	return nil
}

// SetHook installs or removes a request interceptor.
func (f *Fixture) SetHook(hook Hook) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hook = hook
}

// SetPageSize controls matching-ref and comment pagination; zero disables it.
func (f *Fixture) SetPageSize(size int) error {
	if size < 0 || size > 10000 {
		return errors.New("invalid fixture page size")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pageSize = size
	return nil
}

// SetMergeMode selects normal, conflict, noop or ambiguous merge responses.
// Ambiguous updates the temporary branch but returns an error without a response.
func (f *Fixture) SetMergeMode(mode string) error {
	if mode != "" && mode != "normal" && mode != "conflict" && mode != "noop" && mode != "ambiguous" {
		return errors.New("invalid fixture merge mode")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mergeMode = mode
	return nil
}

// SetRef creates or replaces a branch ref for test setup.
func (f *Fixture) SetRef(name, sha string) error {
	name = strings.TrimPrefix(name, "refs/heads/")
	if !validRef(name) {
		return errors.New("invalid fixture ref")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.commits[sha]; !ok {
		return errors.New("unknown fixture commit")
	}
	f.refs[name] = sha
	return nil
}

// DeleteRef removes a branch ref for test setup.
func (f *Fixture) DeleteRef(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.refs, strings.TrimPrefix(name, "refs/heads/"))
}

// Ref returns a branch head. The name may include refs/heads/.
func (f *Fixture) Ref(name string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sha, ok := f.refs[strings.TrimPrefix(name, "refs/heads/")]
	return sha, ok
}

// Refs returns a snapshot keyed by branch name without refs/heads/.
func (f *Fixture) Refs() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]string, len(f.refs))
	maps.Copy(out, f.refs)
	return out
}

// Commit returns an immutable copy of a simulated commit.
func (f *Fixture) Commit(sha string) (Commit, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	commit, ok := f.commits[sha]
	commit.Parents = append([]string(nil), commit.Parents...)
	return commit, ok
}

// Commits returns a snapshot of all simulated commits.
func (f *Fixture) Commits() map[string]Commit {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]Commit, len(f.commits))
	for sha, commit := range f.commits {
		commit.Parents = append([]string(nil), commit.Parents...)
		out[sha] = commit
	}
	return out
}

// Requests returns independent copies of all recorded calls.
func (f *Fixture) Requests() []Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Request, len(f.requests))
	for i, r := range f.requests {
		out[i] = r
		out[i].Body = append(json.RawMessage(nil), r.Body...)
	}
	return out
}

// PutBlob stores bytes and returns their real Git blob SHA-1.
func (f *Fixture) PutBlob(data []byte) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.putBlob(data)
}

// Blob returns a copy of the stored bytes.
func (f *Fixture) Blob(sha string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	data, ok := f.blobs[sha]
	return append([]byte(nil), data...), ok
}

// CommitFiles creates an unreferenced child commit with the requested file deltas.
func (f *Fixture) CommitFiles(parent string, changes map[string]File, removed []string, message string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.commitFiles(parent, changes, removed, message)
}

// SetDefaultFiles replaces files on the default branch and returns its new head.
func (f *Fixture) SetDefaultFiles(files map[string]File) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	parent := f.refs[f.defaultBranch]
	old, err := f.files(f.commits[parent].Tree)
	if err != nil {
		return "", err
	}
	removed := make([]string, 0)
	for name := range old {
		if _, ok := files[name]; !ok {
			removed = append(removed, name)
		}
	}
	head, err := f.commitFiles(parent, files, removed, "fixture default files")
	if err == nil {
		f.refs[f.defaultBranch] = head
	}
	return head, err
}

// Files returns a copy of every file in a commit.
func (f *Fixture) Files(commit string) (map[string]File, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.commits[commit]
	if !ok {
		return nil, errors.New("unknown fixture commit")
	}
	entries, err := f.files(c.Tree)
	if err != nil {
		return nil, err
	}
	out := make(map[string]File, len(entries))
	for name, e := range entries {
		out[name] = File{Mode: e.Mode, Data: append([]byte(nil), f.blobs[e.SHA]...)}
	}
	return out, nil
}

// JSON constructs a response for a Hook. Invalid JSON input panics in the test.
func JSON(status int, value any) *githubapi.Response {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return &githubapi.Response{Status: status, Body: data}
}

func failure(status int) (*githubapi.Response, error) { return nil, githubapi.APIError{Status: status} }

func validRepository(value string) bool {
	parts := strings.Split(value, "/")
	return len(parts) == 2 && validRef(parts[0]) && validRef(parts[1])
}

func validRef(value string) bool {
	return value != "" && !strings.ContainsAny(value, " \t\r\n\\%?#\x00") &&
		!strings.Contains(value, "..") && !strings.Contains(value, "//") &&
		!strings.HasPrefix(value, "/") && !strings.HasSuffix(value, "/")
}

func validFile(value string) bool {
	return value != "" && path.Clean(value) == value && !strings.HasPrefix(value, "/") &&
		value != ".." && !strings.HasPrefix(value, "../") && !strings.ContainsAny(value, "\\\x00\r\n:")
}

func (f *Fixture) id() string {
	f.serial++
	return fmt.Sprintf("%040x", f.serial)
}

func (f *Fixture) putBlob(data []byte) string {
	h := sha1.New()
	_, _ = fmt.Fprintf(h, "blob %d\x00", len(data))
	_, _ = h.Write(data)
	sha := hex.EncodeToString(h.Sum(nil))
	f.blobs[sha] = append([]byte(nil), data...)
	return sha
}

func (f *Fixture) newTree(items map[string]entry) string {
	copy := make(map[string]entry, len(items))
	maps.Copy(copy, items)
	sha := f.id()
	f.trees[sha] = copy
	return sha
}

func (f *Fixture) newCommit(tree string, parents []string, message string) string {
	sha := f.id()
	f.commits[sha] = Commit{SHA: sha, Tree: tree, Message: message, Parents: append([]string(nil), parents...)}
	return sha
}

func (f *Fixture) putTree(base string, parts []string, value *entry) (string, error) {
	current := f.trees[base]
	if current == nil {
		return "", errors.New("unknown fixture tree")
	}
	copy := make(map[string]entry, len(current))
	maps.Copy(copy, current)
	name := parts[0]
	if len(parts) == 1 {
		if value == nil {
			delete(copy, name)
		} else {
			e := *value
			e.Path = name
			copy[name] = e
		}
	} else {
		child := copy[name]
		if child.SHA == "" {
			child = entry{Path: name, Type: "tree", Mode: "040000", SHA: f.newTree(nil)}
		}
		if child.Type != "tree" {
			return "", errors.New("fixture path crosses a file")
		}
		sha, err := f.putTree(child.SHA, parts[1:], value)
		if err != nil {
			return "", err
		}
		child.SHA = sha
		copy[name] = child
	}
	return f.newTree(copy), nil
}

func (f *Fixture) files(tree string) (map[string]entry, error) {
	out := map[string]entry{}
	var visit func(string, string) error
	visit = func(sha, prefix string) error {
		items, ok := f.trees[sha]
		if !ok {
			return errors.New("unknown fixture tree")
		}
		for name, e := range items {
			full := prefix + name
			if e.Type == "tree" {
				if err := visit(e.SHA, full+"/"); err != nil {
					return err
				}
			} else {
				e.Path = full
				out[full] = e
			}
		}
		return nil
	}
	return out, visit(tree, "")
}

func (f *Fixture) commitFiles(parent string, changes map[string]File, removed []string, message string) (string, error) {
	c, ok := f.commits[parent]
	if !ok {
		return "", errors.New("unknown fixture parent")
	}
	tree := c.Tree
	names := make([]string, 0, len(changes))
	for name := range changes {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		file := changes[name]
		if !validFile(name) || (file.Mode != "100644" && file.Mode != "100755" && file.Mode != "120000") {
			return "", errors.New("invalid fixture file")
		}
		e := entry{Type: "blob", Mode: file.Mode, SHA: f.putBlob(file.Data)}
		var err error
		tree, err = f.putTree(tree, strings.Split(name, "/"), &e)
		if err != nil {
			return "", err
		}
	}
	for _, name := range removed {
		if !validFile(name) {
			return "", errors.New("invalid fixture file")
		}
		var err error
		tree, err = f.putTree(tree, strings.Split(name, "/"), nil)
		if err != nil {
			return "", err
		}
	}
	return f.newCommit(tree, []string{parent}, message), nil
}

func bind(input, output any) bool {
	data, err := json.Marshal(input)
	return err == nil && json.Unmarshal(data, output) == nil
}

// Request implements githubapi.API. Unhandled paths return a GitHub-style 404.
func (f *Fixture) Request(ctx context.Context, method, target string, input any) (*githubapi.Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var body []byte
	if input != nil {
		var err error
		body, err = json.Marshal(input)
		if err != nil {
			return nil, errors.New("invalid fixture request")
		}
	}
	f.mu.Lock()
	f.requests = append(f.requests, Request{Method: method, Path: target, Body: append(json.RawMessage(nil), body...)})
	hook := f.hook
	f.mu.Unlock()
	if hook != nil {
		response, err, handled := hook(ctx, method, target, input)
		if handled {
			return response, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	u, err := url.Parse(target)
	if err != nil || (u.IsAbs() && (u.Scheme != "https" || u.Host != "api.github.com")) {
		return failure(http.StatusNotFound)
	}
	prefix := "/repos/" + f.repository
	if u.Path != prefix && !strings.HasPrefix(u.Path, prefix+"/") {
		return failure(http.StatusNotFound)
	}
	relative := strings.TrimPrefix(u.Path, prefix)
	if method == http.MethodGet && relative == "" {
		return JSON(200, map[string]any{"full_name": f.repository, "id": f.repositoryID, "default_branch": f.defaultBranch}), nil
	}
	switch {
	case method == http.MethodPost && relative == "/git/refs":
		var in struct {
			Ref string `json:"ref"`
			SHA string `json:"sha"`
		}
		if !bind(input, &in) || !strings.HasPrefix(in.Ref, "refs/heads/") {
			return failure(422)
		}
		name := strings.TrimPrefix(in.Ref, "refs/heads/")
		_, commitExists := f.commits[in.SHA]
		if !validRef(name) || !commitExists || f.refs[name] != "" {
			return failure(422)
		}
		f.refs[name] = in.SHA
		return JSON(201, map[string]any{"ref": in.Ref, "object": map[string]string{"sha": in.SHA, "type": "commit"}}), nil
	case method == http.MethodGet && strings.HasPrefix(relative, "/git/ref/heads/"):
		name := strings.TrimPrefix(relative, "/git/ref/heads/")
		sha := f.refs[name]
		if sha == "" {
			return failure(404)
		}
		return JSON(200, map[string]any{"ref": "refs/heads/" + name, "object": map[string]string{"sha": sha, "type": "commit"}}), nil
	case method == http.MethodGet && strings.HasPrefix(relative, "/git/matching-refs/heads/"):
		prefix := strings.TrimPrefix(relative, "/git/matching-refs/heads/")
		names := make([]string, 0)
		for name := range f.refs {
			if strings.HasPrefix(name, prefix) {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		list := make([]any, 0, len(names))
		for _, name := range names {
			list = append(list, map[string]any{"ref": "refs/heads/" + name, "object": map[string]string{"sha": f.refs[name], "type": "commit"}})
		}
		return f.page(u, list)
	case method == http.MethodPatch && strings.HasPrefix(relative, "/git/refs/heads/"):
		name := strings.TrimPrefix(relative, "/git/refs/heads/")
		var in struct {
			SHA   string `json:"sha"`
			Force bool   `json:"force"`
		}
		if !bind(input, &in) || f.refs[name] == "" || f.commits[in.SHA].SHA == "" {
			return failure(422)
		}
		if !in.Force && !f.isAncestor(f.refs[name], in.SHA) {
			return failure(422)
		}
		f.refs[name] = in.SHA
		return JSON(200, map[string]any{"ref": "refs/heads/" + name, "object": map[string]string{"sha": in.SHA}}), nil
	case method == http.MethodDelete && strings.HasPrefix(relative, "/git/refs/heads/"):
		name := strings.TrimPrefix(relative, "/git/refs/heads/")
		if f.refs[name] == "" {
			return failure(404)
		}
		delete(f.refs, name)
		return &githubapi.Response{Status: 204}, nil
	case method == http.MethodPost && relative == "/git/blobs":
		var in struct {
			Content  string `json:"content"`
			Encoding string `json:"encoding"`
		}
		if !bind(input, &in) {
			return failure(422)
		}
		data := []byte(in.Content)
		if in.Encoding == "base64" {
			var err error
			data, err = base64.StdEncoding.DecodeString(in.Content)
			if err != nil {
				return failure(422)
			}
		} else if in.Encoding != "utf-8" {
			return failure(422)
		}
		return JSON(201, map[string]string{"sha": f.putBlob(data)}), nil
	case method == http.MethodGet && strings.HasPrefix(relative, "/git/blobs/"):
		sha := strings.TrimPrefix(relative, "/git/blobs/")
		data, ok := f.blobs[sha]
		if !ok {
			return failure(404)
		}
		return JSON(200, map[string]any{"sha": sha, "size": len(data), "encoding": "base64", "content": base64.StdEncoding.EncodeToString(data)}), nil
	case method == http.MethodPost && relative == "/git/trees":
		var in struct {
			BaseTree string `json:"base_tree"`
			Tree     []struct {
				SHA  *string `json:"sha"`
				Path string  `json:"path"`
				Mode string  `json:"mode"`
				Type string  `json:"type"`
			} `json:"tree"`
		}
		if !bind(input, &in) {
			return failure(422)
		}
		tree := in.BaseTree
		if tree == "" {
			tree = f.newTree(nil)
		}
		if _, ok := f.trees[tree]; !ok {
			return failure(422)
		}
		for _, item := range in.Tree {
			if !validFile(item.Path) {
				return failure(422)
			}
			var e *entry
			if item.SHA != nil {
				_, blobExists := f.blobs[*item.SHA]
				_, treeExists := f.trees[*item.SHA]
				if (item.Type == "blob" && !blobExists) || (item.Type == "tree" && !treeExists) ||
					(item.Type != "blob" && item.Type != "tree") {
					return failure(422)
				}
				e = &entry{Mode: item.Mode, Type: item.Type, SHA: *item.SHA}
			}
			tree, err = f.putTree(tree, strings.Split(item.Path, "/"), e)
			if err != nil {
				return failure(422)
			}
		}
		return JSON(201, map[string]string{"sha": tree}), nil
	case method == http.MethodGet && strings.HasPrefix(relative, "/git/trees/"):
		sha := strings.TrimPrefix(relative, "/git/trees/")
		list, err := f.treeEntries(sha, u.Query().Get("recursive") == "1")
		if err != nil {
			return failure(404)
		}
		return JSON(200, map[string]any{"sha": sha, "tree": list, "truncated": false}), nil
	case method == http.MethodPost && relative == "/git/commits":
		var in struct {
			Message string   `json:"message"`
			Tree    string   `json:"tree"`
			Parents []string `json:"parents"`
		}
		if !bind(input, &in) || f.trees[in.Tree] == nil {
			return failure(422)
		}
		for _, parent := range in.Parents {
			if f.commits[parent].SHA == "" {
				return failure(422)
			}
		}
		return JSON(201, map[string]string{"sha": f.newCommit(in.Tree, in.Parents, in.Message)}), nil
	case method == http.MethodGet && strings.HasPrefix(relative, "/git/commits/"):
		sha := strings.TrimPrefix(relative, "/git/commits/")
		c, ok := f.commits[sha]
		if !ok {
			return failure(404)
		}
		parents := make([]map[string]string, 0, len(c.Parents))
		for _, parent := range c.Parents {
			parents = append(parents, map[string]string{"sha": parent})
		}
		return JSON(200, map[string]any{"sha": sha, "message": c.Message, "tree": map[string]string{"sha": c.Tree}, "parents": parents}), nil
	case method == http.MethodPost && relative == "/merges":
		return f.merge(input)
	case strings.HasPrefix(relative, "/issues/"):
		return f.issueRequest(method, relative, u, input)
	case method == http.MethodGet && (relative == "/issues" || relative == "/pulls" || relative == "/labels"):
		return f.page(u, []any{})
	}
	return failure(404)
}

func (f *Fixture) treeEntries(tree string, recursive bool) ([]entry, error) {
	var out []entry
	var visit func(string, string) error
	visit = func(sha, prefix string) error {
		items, ok := f.trees[sha]
		if !ok {
			return errors.New("unknown fixture tree")
		}
		names := make([]string, 0, len(items))
		for name := range items {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			e := items[name]
			e.Path = prefix + name
			out = append(out, e)
			if recursive && e.Type == "tree" {
				if err := visit(e.SHA, e.Path+"/"); err != nil {
					return err
				}
			}
		}
		return nil
	}
	err := visit(tree, "")
	if out == nil {
		out = []entry{}
	}
	return out, err
}

func (f *Fixture) page(u *url.URL, list []any) (*githubapi.Response, error) {
	page := 1
	if value := u.Query().Get("page"); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 {
			return failure(422)
		}
		page = n
	}
	size := f.pageSize
	if size == 0 {
		size = max(1, len(list))
	}
	start := len(list)
	if page-1 <= len(list)/size {
		start = min((page-1)*size, len(list))
	}
	end := min(start+size, len(list))
	response := JSON(200, list[start:end])
	if end < len(list) {
		next := *u
		next.Scheme, next.Host = "https", "api.github.com"
		values := next.Query()
		values.Set("page", strconv.Itoa(page+1))
		next.RawQuery = values.Encode()
		response.Next = next.String()
	}
	return response, nil
}

func (f *Fixture) issueRequest(method, relative string, u *url.URL, input any) (*githubapi.Response, error) {
	if relative == "/issues/comments" && method == http.MethodGet {
		all := make([]comment, 0)
		for _, items := range f.comments {
			all = append(all, items...)
		}
		sort.Slice(all, func(i, j int) bool { return all[i].ID < all[j].ID })
		list := make([]any, len(all))
		for i, item := range all {
			list[i] = item
		}
		return f.page(u, list)
	}
	parts := strings.Split(strings.TrimPrefix(relative, "/issues/"), "/")
	if len(parts) != 2 || parts[1] != "comments" {
		return failure(404)
	}
	number, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || number <= 0 {
		return failure(404)
	}
	if method == http.MethodGet {
		items := f.comments[number]
		list := make([]any, len(items))
		for i, item := range items {
			list[i] = item
		}
		return f.page(u, list)
	}
	if method != http.MethodPost {
		return failure(404)
	}
	var in struct {
		Body string `json:"body"`
	}
	if !bind(input, &in) {
		return failure(422)
	}
	f.commentID++
	c := comment{ID: f.commentID, Body: in.Body,
		IssueURL: "https://api.github.com/repos/" + f.repository + "/issues/" + strconv.FormatInt(number, 10),
		Updated:  time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(f.commentID) * time.Second)}
	c.User.ID, c.User.Login = f.userID, "fixture-bot"
	if f.appID != 0 {
		c.App = &struct {
			ID int64 `json:"id"`
		}{ID: f.appID}
	}
	f.comments[number] = append(f.comments[number], c)
	return JSON(201, c), nil
}

func (f *Fixture) distances(head string) map[string]int {
	distances := map[string]int{head: 0}
	queue := []string{head}
	for len(queue) != 0 {
		current := queue[0]
		queue = queue[1:]
		for _, parent := range f.commits[current].Parents {
			if _, seen := distances[parent]; !seen {
				distances[parent] = distances[current] + 1
				queue = append(queue, parent)
			}
		}
	}
	return distances
}

func (f *Fixture) isAncestor(ancestor, head string) bool {
	_, ok := f.distances(head)[ancestor]
	return ok
}

func (f *Fixture) commonAncestor(a, b string) string {
	left, right := f.distances(a), f.distances(b)
	best, score := "", int(^uint(0)>>1)
	for sha, distance := range left {
		other, ok := right[sha]
		if ok && (distance+other < score || (distance+other == score && sha < best)) {
			best, score = sha, distance+other
		}
	}
	return best
}

func (f *Fixture) merge(input any) (*githubapi.Response, error) {
	var in struct {
		Base    string `json:"base"`
		Head    string `json:"head"`
		Message string `json:"commit_message"`
	}
	if !bind(input, &in) || f.refs[in.Base] == "" || f.commits[in.Head].SHA == "" {
		return failure(404)
	}
	base := f.refs[in.Base]
	if f.mergeMode == "conflict" {
		return failure(409)
	}
	if f.mergeMode == "noop" || f.isAncestor(in.Head, base) {
		return &githubapi.Response{Status: 204}, nil
	}
	ancestor := f.commonAncestor(base, in.Head)
	if ancestor == "" {
		return failure(409)
	}
	original, err := f.files(f.commits[ancestor].Tree)
	if err != nil {
		return failure(422)
	}
	left, err := f.files(f.commits[base].Tree)
	if err != nil {
		return failure(422)
	}
	right, err := f.files(f.commits[in.Head].Tree)
	if err != nil {
		return failure(422)
	}
	names := map[string]bool{}
	for name := range original {
		names[name] = true
	}
	for name := range left {
		names[name] = true
	}
	for name := range right {
		names[name] = true
	}
	sorted := make([]string, 0, len(names))
	for name := range names {
		sorted = append(sorted, name)
	}
	sort.Strings(sorted)
	tree := f.commits[base].Tree
	for _, name := range sorted {
		a, aok := original[name]
		b, bok := left[name]
		c, cok := right[name]
		same := func(x entry, xok bool, y entry, yok bool) bool {
			return xok == yok && (!xok || (x.SHA == y.SHA && x.Mode == y.Mode && x.Type == y.Type))
		}
		if same(b, bok, c, cok) || same(a, aok, c, cok) {
			continue
		}
		if !same(a, aok, b, bok) {
			return failure(409)
		}
		var change *entry
		if cok {
			copy := c
			change = &copy
		}
		tree, err = f.putTree(tree, strings.Split(name, "/"), change)
		if err != nil {
			return failure(409)
		}
	}
	sha := f.newCommit(tree, []string{base, in.Head}, in.Message)
	f.refs[in.Base] = sha
	if f.mergeMode == "ambiguous" {
		return nil, errors.New("fixture merge response lost")
	}
	return JSON(201, map[string]string{"sha": sha}), nil
}
