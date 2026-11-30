package mint

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/JanDeDobbeleer/mint/internal/githubapi"
)

type githubReadFixture struct {
	err  error
	body []byte
}

func (f githubReadFixture) Request(context.Context, string, string, any) (*githubapi.Response, error) {
	return &githubapi.Response{Body: f.body}, f.err
}

func TestGitHubContentsRemainsInertBoundedText(t *testing.T) {
	target := "https://api.github.com/repos/owner/repo/contents/task.txt"
	for _, test := range []struct {
		upstream error
		kind     string
		data     []byte
		valid    bool
	}{
		{data: []byte("$(execute nothing); inert content"), kind: "file", valid: true},
		{data: []byte{0xff}, kind: "file"},
		{data: []byte(strings.Repeat("x", (1<<20)+1)), kind: "file"},
		{data: []byte("text"), kind: "symlink"},
		{data: []byte("text"), kind: "file", upstream: errors.New("failed")},
	} {
		body, _ := json.Marshal(map[string]string{"type": test.kind, "encoding": "base64",
			"content": base64.StdEncoding.EncodeToString(test.data)})
		binding := &projectGitHub{client: githubReadFixture{body: body, err: test.upstream}}
		result, err := binding.Fetch(t.Context(), target)
		if !test.valid {
			if err == nil {
				t.Fatal("unbounded, non-text or non-file contents accepted")
			}
			continue
		}
		if err != nil || result.Text != string(test.data) || result.URL != target ||
			result.SourceID != "source-"+result.Digest || result.MediaType != "text/plain" {
			t.Fatal("GitHub file text or provenance was changed")
		}
	}
}
