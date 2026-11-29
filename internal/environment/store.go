package environment

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

const (
	maxDescriptorAssetsBytes = int64(8 << 30)
	maxStoreEntries          = 200000
)

// Store requires a private directory controlled by the caller. In particular,
// the caller must configure its Windows ACL.
type Store struct {
	root     *os.Root
	lockInfo os.FileInfo
	path     string
	key      []byte
	lockData []byte
	mu       sync.Mutex
	active   int
	closed   bool
}

// Open opens an existing private directory. key must be a vault-derived,
// environment-specific signing key of at least 32 bytes. Only one store may
// own the directory at a time; a crashed owner requires explicit recovery.
func Open(directory string, key []byte) (*Store, error) {
	if len(key) < 32 {
		return nil, errors.New("signing key must contain at least 32 bytes")
	}
	path, err := filepath.Abs(directory)
	if err != nil {
		return nil, err
	}
	root, err := openDirectory(path)
	if err != nil {
		return nil, err
	}
	data, info, err := acquireLock(root)
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	return &Store{root: root, path: path, key: bytes.Clone(key), lockData: data, lockInfo: info}, nil
}

func openDirectory(directory string) (*os.Root, error) {
	if err := validateDirectoryPath(directory); err != nil {
		return nil, err
	}
	return os.OpenRoot(directory)
}

func validateDirectoryPath(directory string) error {
	path, err := filepath.Abs(directory)
	if err != nil {
		return err
	}
	for {
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("store path must contain only directories, not symlinks")
		}
		parent := filepath.Dir(path)
		if parent == path {
			return nil
		}
		path = parent
	}
}

func (s *Store) validateDirectory() error {
	if err := validateDirectoryPath(s.path); err != nil {
		return err
	}
	pathInfo, err := os.Lstat(s.path)
	if err != nil {
		return err
	}
	rootInfo, err := s.root.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(pathInfo, rootInfo) {
		return errors.New("store directory changed")
	}
	return nil
}

// Close releases the lock only if its original file and contents still match.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	if s.active != 0 {
		return errors.New("resolved assets are still open")
	}
	s.closed = true
	err := s.releaseLock()
	clear(s.key)
	s.key = nil
	return errors.Join(err, s.root.Close())
}

type asset struct {
	digest string
	rootfs bool
}

func assets(d Descriptor) []asset {
	a := make([]asset, 0, len(d.Dependencies)+1)
	a = append(a, asset{digest: d.RootfsSHA256, rootfs: true})
	for _, dep := range d.Dependencies {
		a = append(a, asset{digest: dep.SHA256})
	}
	return a
}

func assetName(digest string) string { return "asset-" + digest + ".tar" }
func approvalName(id string) string  { return "approval-" + id + ".json" }

// Stage verifies and stores each asset without approving the descriptor.
// Sources are keyed by SHA-256; a source is needed only for a missing asset.
func (s *Store) Stage(d Descriptor, sources map[string]io.Reader) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stage(d, sources)
}

func (s *Store) stage(d Descriptor, sources map[string]io.Reader) error {
	if err := d.Validate(); err != nil {
		return err
	}
	var total int64
	for _, a := range assets(d) {
		f, err := s.openRegular(assetName(a.digest))
		if errors.Is(err, os.ErrNotExist) {
			source, ok := sources[a.digest]
			if !ok || source == nil {
				return fmt.Errorf("missing source for %s", a.digest)
			}
			if err := s.stageAsset(a, source, maxDescriptorAssetsBytes-total); err != nil {
				return fmt.Errorf("stage %s: %w", a.digest, err)
			}
			f, err = s.openRegular(assetName(a.digest))
		}
		if err != nil {
			return err
		}
		size, err := verifyAsset(f, a)
		closeErr := f.Close()
		if err != nil {
			return fmt.Errorf("verify %s: %w", a.digest, err)
		}
		if closeErr != nil {
			return closeErr
		}
		total += size
		if total > maxDescriptorAssetsBytes {
			return errors.New("descriptor assets exceed size limit")
		}
	}
	return nil
}

func (s *Store) stageAsset(a asset, source io.Reader, remaining int64) (err error) {
	name, f, err := s.temporary()
	if err != nil {
		return err
	}
	defer func() {
		_ = f.Close()
		_ = s.root.Remove(name)
	}()
	h := sha256.New()
	limit := min(maxArchiveBytes, remaining)
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(source, limit+1))
	if err != nil {
		return err
	}
	if n > limit {
		return errors.New("archive exceeds size limit")
	}
	if hex.EncodeToString(h.Sum(nil)) != a.digest {
		return errors.New("digest mismatch")
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if _, err := verifyAsset(f, a); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := s.root.Link(name, assetName(a.digest)); err != nil {
		return fmt.Errorf("publish asset: %w", err)
	}
	return nil
}

func verifyAsset(f *os.File, a asset) (int64, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	size := info.Size()
	if !info.Mode().IsRegular() || size < 1024 || size > maxArchiveBytes || size%512 != 0 {
		return 0, errors.New("invalid archive size or file type")
	}
	end := make([]byte, 1024)
	if _, err := f.ReadAt(end, size-1024); err != nil {
		return 0, err
	}
	if !bytes.Equal(end, make([]byte, len(end))) {
		return 0, errors.New("missing tar end marker")
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0, err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return 0, err
	}
	if hex.EncodeToString(h.Sum(nil)) != a.digest {
		return 0, errors.New("digest mismatch")
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0, err
	}
	if err := validateTar(f, a.rootfs); err != nil {
		return 0, err
	}
	_, err = f.Seek(0, io.SeekStart)
	return size, err
}

func (s *Store) temporary() (string, *os.File, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", nil, err
	}
	name := "staging-" + hex.EncodeToString(random[:])
	f, err := s.root.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	return name, f, err
}

func (s *Store) openRegular(name string) (*os.File, error) {
	info, err := s.root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", name)
	}
	f, err := s.root.Open(name)
	if err != nil {
		return nil, err
	}
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		_ = f.Close()
		if err != nil {
			return nil, err
		}
		return nil, errors.New("store entry changed while opening")
	}
	return f, nil
}

type approval struct {
	MAC        string     `json:"mac"`
	Descriptor Descriptor `json:"descriptor"`
}

func (s *Store) mac(canonical []byte) string {
	h := hmac.New(sha256.New, s.key)
	_, _ = h.Write([]byte("mint.environment.approval.v1\x00"))
	_, _ = h.Write(canonical)
	return hex.EncodeToString(h.Sum(nil))
}

// Approve records an operator decision after independently verifying all assets.
func (s *Store) Approve(d Descriptor) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.approve(d)
}

func (s *Store) approve(d Descriptor) (string, error) {
	canonical, id, err := d.canonical()
	if err != nil {
		return "", err
	}
	if err := s.stage(d, nil); err != nil {
		return "", err
	}
	record, err := json.Marshal(approval{Descriptor: d, MAC: s.mac(canonical)})
	if err != nil {
		return "", err
	}
	name := approvalName(id)
	if _, err := s.readApproval(id); err == nil {
		return id, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	tmp, f, err := s.temporary()
	if err != nil {
		return "", err
	}
	defer func() {
		_ = f.Close()
		_ = s.root.Remove(tmp)
	}()
	if _, err := f.Write(record); err != nil {
		return "", err
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if err := s.root.Link(tmp, name); err != nil {
		return "", err
	}
	return id, nil
}

func (s *Store) readApproval(id string) (Descriptor, error) {
	var empty Descriptor
	if !digestPattern.MatchString(id) {
		return empty, errors.New("invalid approval ID")
	}
	f, err := s.openRegular(approvalName(id))
	if err != nil {
		return empty, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxDescriptorBytes+1))
	if err != nil || len(b) > maxDescriptorBytes {
		return empty, errors.New("invalid approval size")
	}
	var rec approval
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rec); err != nil {
		return empty, err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return empty, errors.New("invalid approval trailing data")
	}
	canonical, actualID, err := rec.Descriptor.canonical()
	if err != nil || actualID != id || !hmac.Equal([]byte(rec.MAC), []byte(s.mac(canonical))) {
		return empty, errors.New("invalid approval authentication")
	}
	return rec.Descriptor, nil
}

// Resolved owns read-only asset handles and absolute paths keyed by digest.
// Paths are valid only until Resolved or its Store is closed. Store.Close and
// Prune reject calls while a Resolved is open. The private directory must not
// be modified outside the store, including by another process with ACL access.
type Resolved struct {
	Assets     map[string]*os.File
	Paths      map[string]string
	owner      *Store
	err        error
	Descriptor Descriptor
	once       sync.Once
}

func (r *Resolved) Close() error {
	r.once.Do(func() {
		if r.owner != nil {
			r.owner.mu.Lock()
			defer r.owner.mu.Unlock()
			defer func() { r.owner.active-- }()
		}
		var errs []error
		for _, f := range r.Assets {
			errs = append(errs, f.Close())
		}
		r.err = errors.Join(errs...)
	})
	return r.err
}

// Resolve authenticates the exact descriptor and verifies every asset. Rootfs
// symlinks are interpreted relative to the guest root, including absolute links;
// consumers must preserve that confinement and must not extract onto the host.
func (s *Store) Resolve(d Descriptor) (*Resolved, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	resolved, err := s.resolve(d)
	if err != nil {
		return nil, err
	}
	resolved.owner = s
	s.active++
	return resolved, nil
}

func (s *Store) resolve(d Descriptor) (*Resolved, error) {
	if err := s.validateDirectory(); err != nil {
		return nil, err
	}
	_, id, err := d.canonical()
	if err != nil {
		return nil, err
	}
	approved, err := s.readApproval(id)
	if err != nil {
		return nil, err
	}
	result := &Resolved{Descriptor: approved, Assets: make(map[string]*os.File), Paths: make(map[string]string)}
	var total int64
	for _, a := range assets(approved) {
		f, err := s.openRegular(assetName(a.digest))
		if err != nil {
			_ = result.Close()
			return nil, err
		}
		result.Assets[a.digest] = f
		size, err := verifyAsset(f, a)
		total += size
		if err != nil || total > maxDescriptorAssetsBytes {
			_ = result.Close()
			if err == nil {
				err = errors.New("descriptor assets exceed size limit")
			}
			return nil, err
		}
		path := filepath.Join(s.path, assetName(a.digest))
		pathInfo, err := os.Lstat(path)
		if err != nil || !pathInfo.Mode().IsRegular() {
			_ = result.Close()
			if err == nil {
				err = errors.New("asset path is not a regular file")
			}
			return nil, err
		}
		fileInfo, err := f.Stat()
		if err != nil || !os.SameFile(pathInfo, fileInfo) {
			_ = result.Close()
			if err == nil {
				err = errors.New("asset path changed")
			}
			return nil, err
		}
		result.Paths[a.digest] = path
	}
	if err := s.validateDirectory(); err != nil {
		_ = result.Close()
		return nil, err
	}
	return result, nil
}

// Update is an explicit operator approval of next. Previous approval is retained
// until explicitly pruned; failure leaves the previous environment intact.
func (s *Store) Update(previous, next Descriptor, sources map[string]io.Reader) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	old, err := s.resolve(previous)
	if err != nil {
		return "", err
	}
	if err := old.Close(); err != nil {
		return "", err
	}
	if err := s.stage(next, sources); err != nil {
		return "", err
	}
	return s.approve(next)
}

type PruneResult struct {
	Approvals []string
	Assets    []string
}

// Prune revokes only the listed obsolete approvals and deletes unreferenced
// assets, never deleting an in-use digest. Callers must synchronize asset use
// with prune and supply a complete in-use snapshot.
func (s *Store) Prune(obsolete []string, inUse map[string]struct{}) (PruneResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var result PruneResult
	if s.active != 0 {
		return result, errors.New("resolved assets are still open")
	}
	for digest := range inUse {
		if !digestPattern.MatchString(digest) {
			return result, errors.New("invalid in-use digest")
		}
	}
	remove := make(map[string]bool)
	for _, id := range obsolete {
		if !digestPattern.MatchString(id) || remove[id] {
			return result, errors.New("invalid or duplicate obsolete approval ID")
		}
		remove[id] = true
	}
	dir, err := s.root.Open(".")
	if err != nil {
		return result, err
	}
	entries, err := dir.ReadDir(maxStoreEntries + 1)
	_ = dir.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		return result, err
	}
	if len(entries) > maxStoreEntries {
		return result, errors.New("too many store entries")
	}
	referenced := make(map[string]bool)
	known := make(map[string]bool)
	var candidates []string
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, "approval-") && strings.HasSuffix(name, ".json") {
			id := strings.TrimSuffix(strings.TrimPrefix(name, "approval-"), ".json")
			if !digestPattern.MatchString(id) {
				continue
			}
			d, err := s.readApproval(id)
			if err != nil {
				return result, err
			}
			known[id] = true
			for _, a := range assets(d) {
				if remove[id] {
					if _, busy := inUse[a.digest]; busy {
						return result, fmt.Errorf("approval %s is in use", id)
					}
				} else {
					referenced[a.digest] = true
				}
			}
		} else if strings.HasPrefix(name, "asset-") && strings.HasSuffix(name, ".tar") {
			digest := strings.TrimSuffix(strings.TrimPrefix(name, "asset-"), ".tar")
			if digestPattern.MatchString(digest) {
				if !entry.Type().IsRegular() {
					return result, errors.New("invalid asset entry type")
				}
				candidates = append(candidates, digest)
			}
		}
	}
	for id := range remove {
		if !known[id] {
			return result, fmt.Errorf("unknown approval %s", id)
		}
	}
	ids := make([]string, 0, len(remove))
	for id := range remove {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	sort.Strings(candidates)
	for _, id := range ids {
		if err := s.root.Remove(approvalName(id)); err != nil {
			return result, err
		}
		result.Approvals = append(result.Approvals, id)
	}
	for _, digest := range candidates {
		if _, busy := inUse[digest]; busy || referenced[digest] {
			continue
		}
		if err := s.root.Remove(assetName(digest)); err != nil {
			return result, err
		}
		result.Assets = append(result.Assets, digest)
	}
	return result, nil
}
