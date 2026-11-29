package identity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/strictjson"
)

type Principal struct {
	Slug   string
	UserID int64
	AppID  int64
}

var slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,99}$`)
var loginPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)

func (a *App) ApproverIDs(ctx context.Context, names []string) ([]int64, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || len(names) > 128 {
		return nil, errors.New("App approver lookup is closed or exceeds its budget")
	}
	result := make([]int64, 0, len(names))
	seen := make(map[int64]bool)
	for _, name := range names {
		var id int64
		if value, numeric := strings.CutPrefix(name, "github-id:"); numeric {
			var err error
			id, err = strconv.ParseInt(value, 10, 64)
			if err != nil || id <= 0 {
				return nil, errors.New("configured approver has an invalid numeric identity")
			}
		} else {
			name = strings.TrimPrefix(name, "github:")
			if !loginPattern.MatchString(name) {
				return nil, errors.New("configured approver has an invalid login")
			}
			data, err := a.request(ctx, http.MethodGet, "/users/"+url.PathEscape(name), core.Secret{}, nil, http.StatusOK)
			if err != nil {
				return nil, err
			}
			var fields map[string]json.RawMessage
			decodeErr := strictjson.Decode(data, 1<<20, &fields)
			clear(data)
			var login, kind string
			if decodeErr != nil || json.Unmarshal(fields["id"], &id) != nil ||
				json.Unmarshal(fields["login"], &login) != nil || json.Unmarshal(fields["type"], &kind) != nil ||
				id <= 0 || !strings.EqualFold(login, name) || kind != "User" {
				return nil, errors.New("configured approver could not be verified as a human account")
			}
		}
		if seen[id] {
			return nil, errors.New("configured approvers resolve to duplicate identities")
		}
		seen[id] = true
		result = append(result, id)
	}
	return result, nil
}

func (a *App) Principal(ctx context.Context) (Principal, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return Principal{}, errors.New("GitHub App identity is closed")
	}
	if a.principal != nil {
		return *a.principal, nil
	}
	jwt, err := signJWT(a.issuer, a.privateKey, a.now())
	if err != nil {
		return Principal{}, err
	}
	defer jwt.Destroy()
	data, err := a.request(ctx, http.MethodGet, "/app", jwt, nil, http.StatusOK)
	if err != nil {
		return Principal{}, fmt.Errorf("authenticate GitHub App: %w", err)
	}
	defer clear(data)
	var fields map[string]json.RawMessage
	if strictjson.Decode(data, 1<<20, &fields) != nil {
		return Principal{}, errors.New("GitHub App metadata is ambiguous")
	}
	var appID int64
	var clientID, slug string
	if json.Unmarshal(fields["id"], &appID) != nil || json.Unmarshal(fields["slug"], &slug) != nil ||
		appID <= 0 || !slugPattern.MatchString(slug) {
		return Principal{}, errors.New("GitHub App metadata has an invalid identity")
	}
	_ = json.Unmarshal(fields["client_id"], &clientID)
	if a.issuer != strconv.FormatInt(appID, 10) && a.issuer != clientID {
		return Principal{}, errors.New("GitHub App metadata does not match its configured issuer")
	}
	installation, err := a.request(ctx, http.MethodGet, "/app/installations/"+strconv.FormatInt(a.installation, 10), jwt, nil, http.StatusOK)
	if err != nil {
		return Principal{}, fmt.Errorf("authenticate configured installation: %w", err)
	}
	defer clear(installation)
	clear(fields)
	if strictjson.Decode(installation, 1<<20, &fields) != nil {
		return Principal{}, errors.New("GitHub installation metadata is ambiguous")
	}
	var installedApp, installationID int64
	if json.Unmarshal(fields["id"], &installationID) != nil || json.Unmarshal(fields["app_id"], &installedApp) != nil ||
		installationID != a.installation || installedApp != appID {
		return Principal{}, errors.New("GitHub installation does not belong to the configured App")
	}
	// Bot lookup is public; it must never receive an installation token or JWT.
	user, err := a.request(ctx, http.MethodGet, "/users/"+url.PathEscape(slug+"[bot]"), core.Secret{}, nil, http.StatusOK)
	if err != nil {
		return Principal{}, fmt.Errorf("resolve App bot identity: %w", err)
	}
	defer clear(user)
	clear(fields)
	if strictjson.Decode(user, 1<<20, &fields) != nil {
		return Principal{}, errors.New("GitHub bot metadata is ambiguous")
	}
	var userID int64
	var login, kind string
	if json.Unmarshal(fields["id"], &userID) != nil || json.Unmarshal(fields["login"], &login) != nil ||
		json.Unmarshal(fields["type"], &kind) != nil || userID <= 0 || login != slug+"[bot]" || kind != "Bot" {
		return Principal{}, errors.New("GitHub App bot identity could not be verified")
	}
	principal := Principal{Slug: slug, UserID: userID, AppID: appID}
	a.principal = &principal
	return principal, nil
}
