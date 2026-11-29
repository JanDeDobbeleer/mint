// Package environment stores explicitly approved, content-addressed guest assets.
package environment

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"

	"go.yaml.in/yaml/v3"
)

const (
	maxDescriptorBytes = 1 << 20
	maxDependencies    = 128
)

var (
	digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	namePattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
)

// Descriptor contains only the data an operator approves, not commands or secrets.
type Descriptor struct {
	Architecture string       `json:"architecture" yaml:"architecture"`
	RootfsSHA256 string       `json:"rootfs_sha256" yaml:"rootfs_sha256"`
	Dependencies []Dependency `json:"dependencies" yaml:"dependencies"`
	Version      int          `json:"version" yaml:"version"`
}

type Dependency struct {
	Name   string `json:"name" yaml:"name"`
	SHA256 string `json:"sha256" yaml:"sha256"`
}

// ParseDescriptor parses exactly one bounded YAML document with no unknown fields.
func ParseDescriptor(r io.Reader) (Descriptor, error) {
	var d Descriptor
	b, err := io.ReadAll(io.LimitReader(r, maxDescriptorBytes+1))
	if err != nil {
		return d, err
	}
	if len(b) > maxDescriptorBytes {
		return d, errors.New("descriptor exceeds size limit")
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&d); err != nil {
		return d, fmt.Errorf("decode descriptor: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("multiple YAML documents")
		}
		return d, fmt.Errorf("decode descriptor: %w", err)
	}
	return d, d.Validate()
}

func (d Descriptor) Validate() error {
	if d.Version != 1 {
		return errors.New("unsupported descriptor version")
	}
	if d.Architecture != "amd64" && d.Architecture != "arm64" {
		return errors.New("unsupported architecture")
	}
	if !digestPattern.MatchString(d.RootfsSHA256) {
		return errors.New("invalid rootfs digest")
	}
	if len(d.Dependencies) > maxDependencies {
		return errors.New("too many dependencies")
	}
	names := make(map[string]bool)
	digests := map[string]bool{d.RootfsSHA256: true}
	for _, dep := range d.Dependencies {
		if !namePattern.MatchString(dep.Name) || names[dep.Name] {
			return errors.New("invalid or duplicate dependency name")
		}
		if !digestPattern.MatchString(dep.SHA256) || digests[dep.SHA256] {
			return errors.New("invalid or duplicate asset digest")
		}
		names[dep.Name], digests[dep.SHA256] = true, true
	}
	return nil
}

func (d Descriptor) canonical() ([]byte, string, error) {
	if err := d.Validate(); err != nil {
		return nil, "", err
	}
	// Normalize nil and empty dependencies to the same descriptor.
	if len(d.Dependencies) == 0 {
		d.Dependencies = nil
	}
	b, err := json.Marshal(d)
	if err != nil {
		return nil, "", err
	}
	h := sha256.Sum256(b)
	return b, hex.EncodeToString(h[:]), nil
}

// ID returns the SHA-256 of the canonical descriptor.
func (d Descriptor) ID() (string, error) {
	_, id, err := d.canonical()
	return id, err
}
