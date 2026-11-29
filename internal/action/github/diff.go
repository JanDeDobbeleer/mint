package github

import (
	"bytes"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/JanDeDobbeleer/mint/internal/config"
	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/flow"
	"github.com/JanDeDobbeleer/mint/internal/secretfilter"
)

// ValidateDiff applies the same publication limits to each durable workspace checkpoint.
func ValidateDiff(baseline, current map[string]flow.File, policy config.OutputPolicy, secrets []core.Secret) ([]string, error) {
	names := make([]string, 0, len(baseline)+len(current))
	seen := make(map[string]bool)
	for name := range current {
		names = append(names, name)
		seen[name] = true
	}
	for name := range baseline {
		if !seen[name] {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	maximum := policy.MaxPatchBytes
	if maximum == 0 {
		maximum = 1 << 20
	}
	total := 0
	var changed []string
	for _, name := range names {
		before, had := baseline[name]
		after, has := current[name]
		if had == has && bytes.Equal(before.Data, after.Data) {
			continue
		}
		if !filepath.IsLocal(filepath.FromSlash(name)) || strings.ContainsAny(name, "\\:\x00\r\n") {
			return nil, errors.New("workspace change has an unsafe publication path")
		}
		for _, protected := range append([]string{".git", ".mint", ".mint-cache"}, policy.ProtectedPaths...) {
			path, prefix := strings.ToLower(name), strings.ToLower(strings.TrimSuffix(protected, "/"))
			if path == prefix || strings.HasPrefix(path, prefix+"/") {
				return nil, errors.New("workspace changed a protected publication path")
			}
		}
		if !utf8.Valid(before.Data) || !utf8.Valid(after.Data) ||
			bytes.IndexByte(before.Data, 0) >= 0 || bytes.IndexByte(after.Data, 0) >= 0 {
			return nil, errors.New("durable workspace changes require bounded text")
		}
		if secretfilter.Redact(string(after.Data), secrets) != string(after.Data) {
			return nil, errors.New("workspace change contains a protected credential")
		}
		total += len(before.Data) + len(after.Data)
		if total > maximum {
			return nil, errors.New("workspace changes exceed the configured patch budget")
		}
		changed = append(changed, name)
	}
	return changed, nil
}
