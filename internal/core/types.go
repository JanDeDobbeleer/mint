package core

import (
	"errors"
	"fmt"
	"time"
)

// Identity is a verified principal such as "github:login" or "email:a@b.c".
type Identity struct{ Scheme, ID, Display string }

// ThreadRef addresses a conversation in a source.
type ThreadRef struct{ Source, Key string }

// Message is an outbound reply.
type Message struct {
	Attrs    map[string]string
	Text     string
	Template string
}

// Event is one unit of inbound work. Body is untrusted.
type Event struct {
	Attrs    map[string]string
	ID       string // globally unique per source; the dedupe key
	Source   string // "github", "email", "whatsapp", "cron"
	Kind     string // "issue", "pr_review", "pr_comment", "message", "tick", "ci_completed", "run_failed"
	Subject  string
	Body     string
	Sender   Identity
	Thread   ThreadRef
	Verified bool
}

// FSPolicy lists filesystem paths a session may read or write.
type FSPolicy struct {
	ReadOnly  []string
	ReadWrite []string
	Denied    []string
}

// Limits bounds a session.
type Limits struct {
	CPUs         float64
	MemoryBytes  int64
	PIDs         int
	WallClock    time.Duration
	StallTimeout time.Duration
}

// Command describes the process a runtime must start.
type Command struct {
	Env   map[string]string // overrides on top of the runtime's filtered environment
	Files map[string][]byte // files to write under the session scratch directory (slash-separated relative paths)
	Path  string
	Dir   string
	Args  []string
}

var (
	// ErrUnknownChecker means a checker could not give a verdict; it must never count as clean.
	ErrUnknownChecker = errors.New("unknown checker result")
	// ErrUnverifiedShutdown means a runtime may still be using its resources.
	ErrUnverifiedShutdown = errors.New("runtime shutdown could not be verified")
)

// ErrRateLimited reports a rate limit and when to retry.
type ErrRateLimited struct{ RetryAfter time.Duration }

func (e ErrRateLimited) Error() string {
	return fmt.Sprintf("rate limited; retry after %s", e.RetryAfter)
}

func (e ErrRateLimited) RetryDelay() (time.Duration, bool) {
	return max(e.RetryAfter, 0), true
}

// ErrTransient reports a sanitized retryable remote failure.
type ErrTransient struct{ After time.Duration }

func (ErrTransient) Error() string { return "temporary remote failure" }
func (e ErrTransient) RetryDelay() (time.Duration, bool) {
	return max(e.After, 0), true
}

// RetryDelay identifies explicitly transient failures without exposing their details.
func RetryDelay(err error) (time.Duration, bool) {
	var fatal interface{ NonRetryable() }
	if errors.As(err, &fatal) {
		return 0, false
	}
	var retryable interface {
		RetryDelay() (time.Duration, bool)
	}
	if errors.As(err, &retryable) {
		return retryable.RetryDelay()
	}
	return 0, false
}
