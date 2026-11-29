package githubapi

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/JanDeDobbeleer/mint/internal/strictjson"
)

const cacheVersion = "mint.github-cache.v1"
const maxCacheFile = 24 << 20

type cacheEntry struct {
	Saved     time.Time     `json:"saved"`
	ETag      string        `json:"etag"`
	Next      string        `json:"next"`
	Body      []byte        `json:"body"`
	PollAfter time.Duration `json:"pollAfter"`
}

func (c *Client) cacheName(address string) string {
	key := []byte(c.cacheKey.Reveal())
	defer clear(key)
	mac := hmac.New(sha256.New, key)
	// Token identity prevents generation-counter reuse across App instances or restarts.
	_, _ = fmt.Fprintf(mac, "%s\x00%s\x00%d\x00%s\x00%s\x00%s", cacheVersion,
		c.repository, c.generation, c.token.Reveal(), "2026-03-10", address)
	return hex.EncodeToString(mac.Sum(nil)) + ".ghc"
}

func (c *Client) cacheCipher() (cipher.AEAD, error) {
	key := []byte(c.cacheKey.Reveal())
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, errors.New("GitHub cache encryption key is unavailable")
	}
	return cipher.NewGCM(block)
}

func (c *Client) loadCache(address string) *cacheEntry {
	if c.root == nil {
		return nil
	}
	name := c.cacheName(address)
	info, err := c.root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxCacheFile {
		return nil
	}
	file, err := c.root.Open(name)
	if err != nil {
		return nil
	}
	defer func() { _ = file.Close() }()
	info, err = file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxCacheFile {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(file, maxCacheFile+1))
	defer clear(data)
	gcm, cipherErr := c.cacheCipher()
	if err != nil || cipherErr != nil || len(data) > maxCacheFile || len(data) < gcm.NonceSize()+gcm.Overhead() {
		return nil
	}
	plain, err := gcm.Open(nil, data[:gcm.NonceSize()], data[gcm.NonceSize():], []byte(cacheVersion+"\x00"+name))
	if err != nil {
		return nil
	}
	defer clear(plain)
	var entry cacheEntry
	if strictjson.Decode(plain, maxCacheFile, &entry) != nil || !validETag(entry.ETag) ||
		!validJSON(entry.Body) || entry.Saved.After(c.now()) || c.now().Sub(entry.Saved) > 24*time.Hour ||
		entry.PollAfter < 0 || entry.PollAfter > 24*time.Hour {
		clear(entry.Body)
		return nil
	}
	if entry.Next != "" {
		if _, err := c.scopedURL(entry.Next); err != nil {
			clear(entry.Body)
			return nil
		}
	}
	return &entry
}

func (c *Client) saveCache(address string, entry cacheEntry) error {
	if c.root == nil {
		return nil
	}

	plain, err := json.Marshal(entry)
	if err != nil || len(plain) > maxCacheFile {
		return errors.New("GitHub cache representation exceeds its byte budget")
	}
	defer clear(plain)
	gcm, err := c.cacheCipher()
	if err != nil {
		return err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return errors.New("cannot generate GitHub cache encryption nonce")
	}
	name := c.cacheName(address)
	data := gcm.Seal(nonce, nonce, plain, []byte(cacheVersion+"\x00"+name))
	defer clear(data)
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return errors.New("cannot generate GitHub cache transaction")
	}
	temp := ".cache-" + hex.EncodeToString(random[:])
	file, err := c.root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return errors.New("cannot stage encrypted GitHub cache")
	}
	defer func() { _ = c.root.Remove(temp) }()
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return errors.New("cannot write encrypted GitHub cache")
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return errors.New("cannot persist encrypted GitHub cache")
	}
	if err := file.Close(); err != nil {
		return errors.New("cannot finish encrypted GitHub cache transaction")
	}
	if err := c.root.Rename(temp, name); err != nil {
		return errors.New("cannot replace encrypted GitHub cache")
	}
	return nil
}

func (c *Client) evictCache(address string) error {
	if c.root == nil {
		return nil
	}
	if err := c.root.Remove(c.cacheName(address)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.New("cannot discard encrypted GitHub cache")
	}
	return nil
}
