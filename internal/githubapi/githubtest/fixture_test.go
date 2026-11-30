package githubtest_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/JanDeDobbeleer/mint/internal/githubapi"
	"github.com/JanDeDobbeleer/mint/internal/githubapi/githubtest"
)

func TestHookAndRecordedRequestCopies(t *testing.T) {
	ctx := context.Background()
	f := githubtest.New(t)
	want := "/repos/acme/mint/pulls/7/reviews?per_page=100"
	f.SetHook(func(_ context.Context, method, target string, _ any) (*githubapi.Response, error, bool) {
		if method == http.MethodGet && target == want {
			return githubtest.JSON(200, []any{map[string]any{"id": 27, "state": "APPROVED"}}), nil, true
		}
		return nil, nil, false
	})
	response, err := f.Request(ctx, http.MethodGet, want, nil)
	if err != nil || response.Status != 200 || !strings.Contains(string(response.Body), "APPROVED") {
		t.Fatalf("hook: %v", err)
	}
	request := map[string]any{"value": "original"}
	if _, err := f.Request(ctx, http.MethodPost, "/repos/acme/mint/unhandled", request); err == nil {
		t.Fatal("expected 404")
	}
	request["value"] = "modified"
	log := f.Requests()
	if len(log) != 2 || !strings.Contains(string(log[1].Body), "original") {
		t.Fatal("request body was not copied")
	}
	log[1].Body[0] = 'X'
	if f.Requests()[1].Body[0] == 'X' {
		t.Fatal("request log was not copied")
	}
}
