package identity

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPrincipalBindsIssuerInstallationAndNumericBot(t *testing.T) {
	_, key := testKey(t)
	for _, invalid := range []string{"", "issuer", "installation", "bot", "duplicate"} {
		t.Run(invalid, func(t *testing.T) {
			app, err := NewApp("Iv1.example", 42, key)
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				count++
				switch r.URL.Path {
				case "/app":
					if r.Header.Get("Authorization") == "" {
						t.Error("App identity was requested without JWT authentication")
					}
					clientID := "Iv1.example"
					if invalid == "issuer" {
						clientID = "Iv1.other"
					}
					_, _ = fmt.Fprintf(w, `{"id":123,"slug":"mint-app","client_id":%q}`, clientID)
				case "/app/installations/42":
					appID := 123
					if invalid == "installation" {
						appID = 456
					}
					_, _ = fmt.Fprintf(w, `{"id":42,"app_id":%d}`, appID)
				case "/users/mint-app[bot]":
					if r.Header.Get("Authorization") != "" {
						t.Error("public bot lookup received a credential")
					}
					switch invalid {
					case "bot":
						_, _ = fmt.Fprint(w, `{"id":7,"login":"mint-app[bot]","type":"User"}`)
					case "duplicate":
						_, _ = fmt.Fprint(w, `{"id":7,"id":9,"login":"mint-app[bot]","type":"Bot"}`)
					default:
						_, _ = fmt.Fprint(w, `{"id":7,"login":"mint-app[bot]","type":"Bot"}`)
					}
				default:
					t.Error("unexpected identity endpoint")
				}
			}))
			defer server.Close()
			app.baseURL = server.URL
			defer func() { _ = app.Close(t.Context()) }()
			principal, err := app.Principal(t.Context())
			if invalid != "" {
				if err == nil {
					t.Fatal("mismatched or ambiguous principal was accepted")
				}
				return
			}
			if err != nil || principal.AppID != 123 || principal.UserID != 7 {
				t.Fatal("numeric bot or App identity was lost")
			}
			if _, err := app.Principal(t.Context()); err != nil || count != 3 {
				t.Fatal("verified principal was not reused")
			}
		})
	}
}
