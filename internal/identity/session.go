package identity

import (
	"context"
	"errors"
	"sync"
)

// Session retains one role-scoped orchestration lease between requests. It rotates before expiry
// and releases its last lease at shutdown; request leases never enter a controller or workload.
type Session struct {
	app    *App
	held   *Lease
	role   Role
	repo   int64
	mu     sync.Mutex
	closed bool
}

func NewSession(app *App, repositoryID int64, role Role) (*Session, error) {
	if app == nil || repositoryID <= 0 {
		return nil, errors.New("GitHub session requires an App and repository ID")
	}
	if _, err := permissions(role); err != nil {
		return nil, err
	}
	return &Session{app: app, repo: repositoryID, role: role}, nil
}

func (s *Session) Acquire(ctx context.Context) (*Lease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errors.New("GitHub session is closed")
	}
	lease, err := s.app.Acquire(ctx, s.repo, s.role)
	if err != nil {
		return nil, err
	}
	if s.held != nil && s.held.Generation() == lease.Generation() {
		return lease, nil
	}
	old := s.held
	s.held = lease
	if old != nil {
		if err := old.Release(ctx); err != nil {
			return nil, err
		}
	}
	return s.app.Acquire(ctx, s.repo, s.role)
}

func (s *Session) Close(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.held != nil {
		err := s.held.Release(ctx)
		if err != nil {
			return err
		}
		s.held = nil
	}
	return nil
}
