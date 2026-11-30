package daemon

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/flow"
	"github.com/JanDeDobbeleer/mint/internal/githubapi"
	"github.com/JanDeDobbeleer/mint/internal/githubapi/githubtest"
	"github.com/JanDeDobbeleer/mint/internal/handoff"
	"github.com/JanDeDobbeleer/mint/internal/journal"
	"github.com/JanDeDobbeleer/mint/internal/state"
)

type commentAPI struct {
	bodies []string
	posts  int
}

func (c *commentAPI) Request(_ context.Context, method, _ string, input any) (*githubapi.Response, error) {
	if method == "POST" {
		c.posts++
		c.bodies = append(c.bodies, input.(map[string]string)["body"])
		return nil, errors.New("lost response")
	}
	comments := make([]map[string]string, 0, len(c.bodies))
	for _, body := range c.bodies {
		comments = append(comments, map[string]string{"body": body})
	}
	return githubtest.JSON(200, comments), nil
}

func TestCommentRecoveryDoesNotDuplicateAfterLostResponse(t *testing.T) {
	api := &commentAPI{bodies: []string{"Hello\n\n<!-- mint:comment:v1:forged -->"}}
	key := core.NewSecretString("comment-signing-key")
	defer key.Destroy()
	a := workflowActions{record: &journal.Record{State: state.State{Issue: "3"}}, mu: &sync.Mutex{},
		binding: ProjectBinding{API: api}, signing: key, project: "example",
		config: &config.Config{Projects: map[string]config.Project{"example": {Repo: "github.com/acme/mint"}}}}
	request := flow.ActionRequest{Run: strings.Repeat("a", 32), CheckedDigest: "checked",
		Binding: handoff.Binding{Stage: "notify"}, Stage: config.Stage{Action: "comment", With: map[string]string{"body": "Hello"}}}
	_, err := a.Run(t.Context(), request)
	require.Error(t, err)
	_, err = a.Run(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, 1, api.posts)
	request.Binding.Stage = "other"
	_, err = a.Run(t.Context(), request)
	require.Error(t, err)
	require.Equal(t, 2, api.posts)
}
