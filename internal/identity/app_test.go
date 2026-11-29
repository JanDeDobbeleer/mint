package identity

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JanDeDobbeleer/mint/internal/core"
)

func testKey(t *testing.T) (*rsa.PrivateKey, core.Secret) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	secret := core.NewSecret(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	t.Cleanup(secret.Destroy)
	return key, secret
}

func TestJWTSignatureAndClaims(t *testing.T) {
	key, secret := testKey(t)
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	jwt, err := signJWT("Iv1.example", secret, now)
	if err != nil {
		t.Fatal(err)
	}
	defer jwt.Destroy()
	parts := strings.Split(jwt.Reveal(), ".")
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], signature); err != nil {
		t.Fatal(err)
	}
	payload, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var claims struct {
		Issuer  string `json:"iss"`
		Issued  int64  `json:"iat"`
		Expires int64  `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil || claims.Issuer != "Iv1.example" ||
		claims.Issued != now.Add(-time.Minute).Unix() || claims.Expires != now.Add(9*time.Minute).Unix() {
		t.Fatal("incorrect JWT issuer or clock-drift/expiry window")
	}
	pkcs8, _ := x509.MarshalPKCS8PrivateKey(key)
	other := core.NewSecret(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}))
	defer other.Destroy()
	if _, err := parseKey(other); err != nil {
		t.Fatalf("PKCS8 rejected: %v", err)
	}
	for _, value := range []string{"not a key", secret.Reveal() + secret.Reveal()} {
		invalid := core.NewSecretString(value)
		_, err := NewApp("123", 1, invalid)
		invalid.Destroy()
		if err == nil || strings.Contains(err.Error(), value) {
			t.Fatal("invalid key accepted or leaked")
		}
	}
}

func TestRolesLeaseReuseRotationAndRevocation(t *testing.T) {
	_, secret := testKey(t)
	app, err := NewApp("123", 42, secret)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	app.now = func() time.Time { return now }
	minted := 0
	revoked := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-GitHub-Api-Version") != "2026-03-10" {
			t.Error("missing API version")
		}
		if r.Method == http.MethodDelete && r.URL.Path == "/installation/token" {
			revoked[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]++
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/app/installations/42/access_tokens" ||
			len(strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")) != 3 {
			t.Error("incorrect mint endpoint/authentication")
		}
		var input struct {
			Permissions map[string]string `json:"permissions"`
			Repos       []int64           `json:"repository_ids"`
		}
		if json.NewDecoder(r.Body).Decode(&input) != nil || len(input.Repos) != 1 {
			t.Error("token request omitted explicit repository narrowing")
		}
		role := Orchestrator
		if input.Permissions["contents"] == "write" {
			role = Push
		}
		expected, _ := permissions(role)
		if !maps.Equal(input.Permissions, expected) {
			t.Error("incorrect permissions, including unexpected administrative grant")
		}
		minted++
		input.Permissions["metadata"] = "read"
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token": "opaque-token-" + strconv.Itoa(minted), "expires_at": now.Add(time.Hour),
			"permissions": input.Permissions, "repositories": []map[string]any{{"id": input.Repos[0], "name": "example"}},
		})
	}))
	defer server.Close()
	app.baseURL = server.URL
	ctx := t.Context()
	first, err := app.Acquire(ctx, 17, Orchestrator)
	if err != nil {
		t.Fatal(err)
	}
	second, err := app.Acquire(ctx, 17, Orchestrator)
	if err != nil || first.Generation() != second.Generation() || minted != 1 {
		t.Fatal("active same-scope lease did not reuse a token")
	}
	if err := first.Release(ctx); err != nil || !first.Token().IsZero() || len(revoked) != 0 {
		t.Fatal("release revoked another operation's token or failed to destroy its secret")
	}
	now = now.Add(59 * time.Minute)
	rotated, err := app.Acquire(ctx, 17, Orchestrator)
	if err != nil || rotated.Generation() == second.Generation() || minted != 2 {
		t.Fatal("near-expiry token did not rotate")
	}
	if err := second.Release(ctx); err != nil || revoked["opaque-token-1"] != 1 {
		t.Fatal("old generation was not separately revoked")
	}
	push, err := app.Acquire(ctx, 17, Push)
	if err != nil {
		t.Fatal(err)
	}
	merge, err := app.Acquire(ctx, 17, Merge)
	if err != nil || merge.Generation() == push.Generation() {
		t.Fatal("push and merge roles shared a grant")
	}
	otherRepo, err := app.Acquire(ctx, 18, Push)
	if err != nil || otherRepo.Generation() == push.Generation() {
		t.Fatal("repositories shared a grant")
	}
	if _, err := app.Acquire(ctx, 17, Role("admin")); err == nil {
		t.Fatal("unknown role accepted")
	}
	if err := app.Close(ctx); err != nil || !rotated.Token().IsZero() || !push.Token().IsZero() ||
		!merge.Token().IsZero() || !otherRepo.Token().IsZero() || len(revoked) != 5 {
		t.Fatal("shutdown did not revoke and destroy every generation")
	}
	if _, err := app.Acquire(ctx, 17, Push); err == nil {
		t.Fatal("closed App accepted work")
	}
	if err := second.Release(ctx); err != nil || revoked["opaque-token-1"] != 1 {
		t.Fatal("repeated release revoked twice")
	}
}

func TestRejectExpandedOrMalformedGrants(t *testing.T) {
	_, secret := testKey(t)
	for _, kind := range []string{"extra-repo", "wrong-repo", "extra-permission", "missing-permission", "metadata-write", "null-permissions", "expired", "long-expiry", "duplicate", "oversized", "redirect"} {
		t.Run(kind, func(t *testing.T) {
			app, err := NewApp("123", 42, secret)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			app.now = func() time.Time { return now }
			token := "opaque-rejected-token"
			revoked, redirected := 0, 0
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				redirected++
				w.WriteHeader(http.StatusCreated)
			}))
			defer target.Close()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					if r.Header.Get("Authorization") != "Bearer "+token {
						t.Error("cleanup used wrong credential")
					}
					revoked++
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if kind == "redirect" {
					http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
					return
				}
				w.WriteHeader(http.StatusCreated)
				if kind == "duplicate" {
					_, _ = fmt.Fprint(w, `{"token":"first","token":"second"}`)
					return
				}
				if kind == "oversized" {
					_, _ = fmt.Fprint(w, strings.Repeat("x", (1<<20)+1))
					return
				}
				granted, _ := permissions(Push)
				repos := []map[string]any{{"id": 17}}
				expires := now.Add(time.Hour)
				switch kind {
				case "extra-repo":
					repos = append(repos, map[string]any{"id": 18})
				case "wrong-repo":
					repos[0]["id"] = 18
				case "extra-permission":
					granted["workflows"] = "write"
				case "missing-permission":
					delete(granted, "pull_requests")
				case "metadata-write":
					granted["metadata"] = "write"
				case "null-permissions":
					granted = nil
				case "expired":
					expires = now
				case "long-expiry":
					expires = now.Add(2 * time.Hour)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"token": token, "expires_at": expires, "permissions": granted, "repositories": repos,
				})
			}))
			defer server.Close()
			app.baseURL = server.URL
			if lease, err := app.Acquire(t.Context(), 17, Push); err == nil || lease != nil || strings.Contains(err.Error(), token) {
				t.Fatal("invalid grant accepted or credential leaked")
			}
			if kind != "duplicate" && kind != "oversized" && kind != "redirect" && revoked != 1 {
				t.Fatal("rejected grant was not revoked")
			}
			if redirected != 0 {
				t.Fatal("App authentication followed a redirect")
			}
			if err := app.Close(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestFailedRevocationRetainedAndSecretsRedacted(t *testing.T) {
	_, secret := testKey(t)
	app, err := NewApp("123", 42, secret)
	if err != nil {
		t.Fatal(err)
	}
	token, attempts := "unusual.future-token/value", 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			attempts++
			if attempts < 3 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = fmt.Fprint(w, token)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		p, _ := permissions(Push)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token": token, "expires_at": time.Now().Add(time.Hour), "permissions": p,
			"repositories": []map[string]any{{"id": 17}},
		})
	}))
	defer server.Close()
	app.baseURL = server.URL
	lease, err := app.Acquire(t.Context(), 17, Push)
	if err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	slog.New(slog.NewTextHandler(&log, nil)).Info("identity", "app", app, "lease", lease, "token", lease.Token())
	encoded, _ := json.Marshal(lease.Token())
	all := fmt.Sprintf("%v %+v %#v %v %+v %#v %s %s", app, app, app, lease, lease, lease, encoded, log.String())
	if strings.Contains(all, token) || strings.Contains(all, secret.Reveal()) {
		t.Fatal("App or lease formatting/encoding/logging leaked a credential")
	}
	if err := lease.Release(t.Context()); err == nil || strings.Contains(err.Error(), token) ||
		!lease.Token().IsZero() || len(app.owned) != 1 {
		t.Fatal("failed revocation lost its cleanup record or exposed its secret")
	}
	if err := app.Close(t.Context()); err == nil || len(app.owned) != 1 {
		t.Fatal("failed Close lost revocation ownership")
	}
	if err := app.Close(t.Context()); err != nil || len(app.owned) != 0 || attempts != 3 {
		t.Fatal("Close did not retry revocation")
	}
}

func TestExpiryCleanupAndRateLimit(t *testing.T) {
	_, secret := testKey(t)
	app, err := NewApp("123", 42, secret)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	app.now = func() time.Time { return now }
	mode := "rate-limit"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			t.Error("expired credential should not require authenticated revocation")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if mode == "rate-limit" {
			w.Header().Set("Retry-After", now.Add(time.Minute).Format(http.TimeFormat))
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		p, _ := permissions(Push)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token": "expiring-token", "expires_at": now.Add(time.Hour), "permissions": p,
			"repositories": []map[string]any{{"id": 17}},
		})
	}))
	defer server.Close()
	app.baseURL = server.URL
	_, err = app.Acquire(t.Context(), 17, Push)
	var limited core.ErrRateLimited
	if !errors.As(err, &limited) || limited.RetryAfter != time.Minute {
		t.Fatal("rate-limit retry information was lost")
	}
	mode = "mint"
	lease, err := app.Acquire(t.Context(), 17, Push)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour)
	if err := app.Close(t.Context()); err != nil || !lease.Token().IsZero() || len(app.owned) != 0 {
		t.Fatal("expired grant could not be cleaned")
	}
}

func TestConcurrentAcquireMintsOnce(t *testing.T) {
	_, secret := testKey(t)
	app, err := NewApp("123", 42, secret)
	if err != nil {
		t.Fatal(err)
	}
	secret.Destroy()
	count := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		count++
		p, _ := permissions(Push)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token": "concurrent-opaque-token", "expires_at": time.Now().Add(time.Hour), "permissions": p,
			"repositories": []map[string]any{{"id": 17}},
		})
	}))
	defer server.Close()
	app.baseURL = server.URL
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := app.Acquire(t.Context(), 17, Push); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if count != 1 {
		t.Fatal("concurrent requests minted duplicate grants")
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := app.Acquire(cancelled, 17, Push); err == nil {
		t.Fatal("cancelled acquisition accepted")
	}
	if err := app.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
}
