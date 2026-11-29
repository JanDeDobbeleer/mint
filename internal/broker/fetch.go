package broker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/JanDeDobbeleer/mint/internal/core"
)

const maxFetchBytes = 1 << 20

type FetchResult struct {
	RetrievedAt time.Time `json:"retrievedAt"`
	SourceID    string    `json:"sourceId"`
	URL         string    `json:"url"`
	Digest      string    `json:"digest"`
	Text        string    `json:"text"`
	MediaType   string    `json:"mediaType"`
}

type fetcher struct {
	client      *http.Client
	credentials []FetchCredential
}

type FetchCredential struct {
	Read       func(context.Context, string) (FetchResult, error)
	Secret     core.Secret
	Host       string
	PathPrefix string
}

func newFetcher(credentials ...FetchCredential) *fetcher {
	transport := &http.Transport{
		Proxy:                 nil,
		ResponseHeaderTimeout: 15 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		DisableCompression:    true,
		DialContext:           publicDial,
	}
	f := &fetcher{credentials: credentials}
	f.client = &http.Client{
		Transport: transport,
		Timeout:   30 * time.Second,
		CheckRedirect: func(request *http.Request, previous []*http.Request) error {
			if len(previous) >= 5 {
				return errors.New("fetch redirect budget exceeded")
			}
			request.Header.Del("Authorization")
			f.authorize(request)
			return validURL(request.URL)
		},
	}
	return f
}

func (f *fetcher) authorize(request *http.Request) {
	if request.URL.Scheme != "https" || path.Clean(request.URL.Path) != request.URL.Path || strings.Contains(request.URL.Path, "%") {
		return
	}
	for _, credential := range f.credentials {
		if credential.Secret.IsZero() {
			continue
		}
		target := request.URL.Path
		prefix := strings.TrimSuffix(credential.PathPrefix, "/")
		if strings.EqualFold(request.URL.Hostname(), credential.Host) &&
			(target == prefix || strings.HasPrefix(target, prefix+"/")) {
			request.Header.Set("Authorization", "Bearer "+credential.Secret.Reveal())
			if credential.Host == "api.github.com" && strings.HasPrefix(target, prefix+"/contents/") {
				request.Header.Set("Accept", "application/vnd.github.raw+json")
			}
			return
		}
	}
}

func validURL(value *url.URL) error {
	if value == nil || (value.Scheme != "https" && value.Scheme != "http") ||
		value.Hostname() == "" || value.User != nil || value.Opaque != "" ||
		value.Fragment != "" {
		return errors.New("fetch requires an HTTP(S) URL without credentials or a fragment")
	}
	port := value.Port()
	if port != "" && port != "80" && port != "443" {
		return errors.New("fetch permits only standard HTTP(S) ports")
	}
	host := strings.ToLower(strings.TrimSuffix(value.Hostname(), "."))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") || strings.ContainsAny(host, "%\\\x00") {
		return errors.New("fetch target is not a public host")
	}
	if address, err := netip.ParseAddr(host); err == nil && !publicAddress(address) {
		return errors.New("fetch target is not a public address")
	}
	return nil
}

var deniedNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
}

func publicAddress(address netip.Addr) bool {
	address = address.Unmap()
	if !address.IsGlobalUnicast() || address.IsPrivate() || address.IsLoopback() ||
		address.IsLinkLocalUnicast() || address.IsLinkLocalMulticast() {
		return false
	}
	for _, prefix := range deniedNetworks {
		if prefix.Contains(address) {
			return false
		}
	}
	return true
}

func publicDial(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, errors.New("invalid fetch address")
	}
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil || len(addresses) == 0 {
		return nil, errors.New("cannot resolve a public fetch target")
	}
	for _, ip := range addresses {
		if !publicAddress(ip) {
			return nil, errors.New("fetch DNS returned a non-public address")
		}
	}
	dialer := net.Dialer{Timeout: 10 * time.Second}
	for _, ip := range addresses {
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
	}
	return nil, errors.New("cannot connect to the public fetch target")
}

func (f *fetcher) get(ctx context.Context, rawURL string) (FetchResult, error) {
	target, err := url.Parse(rawURL)
	if err != nil {
		return FetchResult{}, errors.New("invalid fetch URL")
	}
	if err := validURL(target); err != nil {
		return FetchResult{}, err
	}
	for _, credential := range f.credentials {
		prefix := strings.TrimSuffix(credential.PathPrefix, "/")
		if credential.Read != nil && target.Scheme == "https" && strings.EqualFold(target.Hostname(), credential.Host) &&
			path.Clean(target.Path) == target.Path && !strings.ContainsAny(target.Path, "%\\\x00\r\n") &&
			(target.Path == prefix || strings.HasPrefix(target.Path, prefix+"/")) {
			result, err := credential.Read(ctx, rawURL)
			if err != nil {
				return FetchResult{}, err
			}
			sum := sha256.Sum256([]byte(result.Text))
			digest := hex.EncodeToString(sum[:])
			if len(result.Text) > maxFetchBytes || !utf8.ValidString(result.Text) ||
				result.URL != rawURL || result.Digest != digest || result.SourceID != "source-"+digest ||
				result.RetrievedAt.IsZero() || len(result.MediaType) > 128 {
				return FetchResult{}, errors.New("scoped read returned invalid inert text or provenance")
			}
			return result, nil
		}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return FetchResult{}, errors.New("cannot create fetch request")
	}
	request.Header.Set("User-Agent", "Mint-read-broker")
	f.authorize(request)
	response, err := f.client.Do(request)
	if err != nil {
		return FetchResult{}, errors.New("fetch failed or target was denied")
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return FetchResult{}, fmt.Errorf("fetch returned HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxFetchBytes+1))
	if err != nil || len(data) > maxFetchBytes || !utf8.Valid(data) {
		return FetchResult{}, errors.New("fetch response is not bounded UTF-8 text")
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	finalURL := target
	if response.Request != nil && response.Request.URL != nil {
		finalURL = response.Request.URL
	}
	return FetchResult{
		SourceID:    "source-" + digest,
		URL:         finalURL.String(),
		Digest:      digest,
		Text:        string(data),
		MediaType:   response.Header.Get("Content-Type"),
		RetrievedAt: time.Now().UTC(),
	}, nil
}
