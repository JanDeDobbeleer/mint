package secretfilter

import (
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/JanDeDobbeleer/mint/internal/core"
)

func TestRedactKnownEncodingsAndPrivateKeys(t *testing.T) {
	secret := core.NewSecretString("sensitive\"quoted\nvalue")
	defer secret.Destroy()
	for _, value := range []string{secret.Reveal(), base64.StdEncoding.EncodeToString([]byte(secret.Reveal())), `sensitive\"quoted\nvalue`} {
		require.Equal(t, "[REDACTED]", Redact(value, []core.Secret{secret}))
	}
	require.Equal(t, "[REDACTED]", Redact("-----BEGIN PRIVATE KEY-----\nsecret material\n-----END PRIVATE KEY-----", nil))
	require.Equal(t, "plain source", Redact("plain source", []core.Secret{secret}))
}
