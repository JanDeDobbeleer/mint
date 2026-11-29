package secretfilter

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"regexp"
	"strings"

	"github.com/JanDeDobbeleer/mint/internal/core"
)

var credentialPattern = regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?-----END [A-Z ]*PRIVATE KEY-----|github_pat_[A-Za-z0-9_]{20,}|gh[pousr]_[A-Za-z0-9_]{20,}`)

func Redact(text string, secrets []core.Secret) string {
	for _, secret := range secrets {
		if secret.IsZero() {
			continue
		}
		value := secret.Reveal()
		encoded, _ := json.Marshal(value)
		for _, variant := range []string{
			value, base64.StdEncoding.EncodeToString([]byte(value)), base64.RawStdEncoding.EncodeToString([]byte(value)),
			base64.URLEncoding.EncodeToString([]byte(value)), base64.RawURLEncoding.EncodeToString([]byte(value)),
			url.QueryEscape(value), string(encoded[1 : len(encoded)-1]),
		} {
			text = strings.ReplaceAll(text, variant, "[REDACTED]")
		}
	}
	return credentialPattern.ReplaceAllString(text, "[REDACTED]")
}
