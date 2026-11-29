package identity

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func TestSessionRetainsReadGenerationAndRotatesWithOutstandingRequests(t *testing.T) {
	_, key := testKey(t)
	app, err := NewApp("123", 42, key)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	app.now = func() time.Time { return now }
	minted, revoked := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			revoked++
			w.WriteHeader(http.StatusNoContent)
			return
		}
		minted++
		granted, _ := permissions(Orchestrator)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token": "session-token-" + strconv.Itoa(minted), "expires_at": now.Add(time.Hour),
			"permissions": granted, "repositories": []map[string]any{{"id": 99}},
		})
	}))
	defer server.Close()
	app.baseURL = server.URL
	defer func() { _ = app.Close(t.Context()) }()
	session, err := NewSession(app, 99, Orchestrator)
	if err != nil {
		t.Fatal(err)
	}
	first, err := session.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	generation := first.Generation()
	if err := first.Release(t.Context()); err != nil {
		t.Fatal(err)
	}
	second, err := session.Acquire(t.Context())
	if err != nil || second.Generation() != generation || minted != 1 || revoked != 0 {
		t.Fatal("read token was revoked or rotated between requests")
	}
	now = now.Add(59 * time.Minute)
	rotated, err := session.Acquire(t.Context())
	if err != nil || rotated.Generation() == generation || minted != 2 || revoked != 0 {
		t.Fatal("rotation invalidated an outstanding request")
	}
	if err := second.Release(t.Context()); err != nil || revoked != 1 {
		t.Fatal("old token was not revoked after its last request")
	}
	if err := rotated.Release(t.Context()); err != nil || revoked != 1 {
		t.Fatal("new orchestration hold was lost")
	}
	if err := session.Close(t.Context()); err != nil || revoked != 2 {
		t.Fatal("shutdown did not revoke its retained token")
	}
	if _, err := session.Acquire(t.Context()); err == nil {
		t.Fatal("closed session acquired a token")
	}
	if err := session.Close(t.Context()); err != nil || revoked != 2 {
		t.Fatal("session shutdown was not idempotent")
	}
}
