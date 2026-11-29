// Package identity owns host-side GitHub App credentials and scoped installation tokens.
package identity

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/JanDeDobbeleer/mint/internal/core"
)

var issuerPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

func parseKey(secret core.Secret) (*rsa.PrivateKey, error) {
	data := []byte(secret.Reveal())
	defer clear(data)
	if len(data) == 0 || len(data) > 32<<10 {
		return nil, errors.New("GitHub App private key exceeds its size budget or is empty")
	}
	block, rest := pem.Decode(data)
	if block == nil || strings.TrimSpace(string(rest)) != "" || len(block.Headers) != 0 {
		return nil, errors.New("GitHub App requires one unencrypted RSA private key")
	}
	defer clear(block.Bytes)
	var key *rsa.PrivateKey
	switch block.Type {
	case "RSA PRIVATE KEY":
		key, _ = x509.ParsePKCS1PrivateKey(block.Bytes)
	case "PRIVATE KEY":
		parsed, _ := x509.ParsePKCS8PrivateKey(block.Bytes)
		key, _ = parsed.(*rsa.PrivateKey)
	}
	if key == nil || key.N.BitLen() < 2048 || key.Validate() != nil {
		return nil, errors.New("GitHub App requires a valid RSA private key of at least 2048 bits")
	}
	return key, nil
}

func signJWT(issuer string, secret core.Secret, now time.Time) (core.Secret, error) {
	key, err := parseKey(secret)
	if err != nil {
		return core.Secret{}, err
	}
	claims, err := json.Marshal(struct {
		Issuer  string `json:"iss"`
		Issued  int64  `json:"iat"`
		Expires int64  `json:"exp"`
	}{issuer, now.Add(-time.Minute).Unix(), now.Add(9 * time.Minute).Unix()})
	if err != nil {
		return core.Secret{}, errors.New("cannot encode GitHub App claims")
	}
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	message := header + "." + base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(message))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return core.Secret{}, errors.New("cannot sign GitHub App authentication")
	}
	return core.NewSecretString(message + "." + base64.RawURLEncoding.EncodeToString(signature)), nil
}
