package daemon

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/JanDeDobbeleer/mint/internal/core"
	"github.com/JanDeDobbeleer/mint/internal/source"
)

func TestRetryHonorsRateLimitDespiteRepeatedEvents(t *testing.T) {
	provider := &channelSource{batches: make(chan source.Batch, 3)}
	provider.batches <- source.Batch{Events: []core.Event{routingEvent("3")}}
	started := make(chan time.Time, 3)
	var calls atomic.Int32
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	supervisor, err := New(Options{Config: routingConfig(), PollEvery: time.Second,
		Sources: map[string]source.Source{"project": provider},
		Worker: workerFunc(func(context.Context, Job) (string, error) {
			started <- time.Now()
			if calls.Add(1) == 1 {
				return "retry", core.ErrRateLimited{RetryAfter: 2200 * time.Millisecond}
			}
			return "done", nil
		})})
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- supervisor.Run(ctx) }()
	first := <-started
	provider.batches <- source.Batch{Events: []core.Event{routingEvent("3")}}
	select {
	case <-started:
		t.Fatal("duplicate event bypassed the retry delay")
	case <-time.After(1500 * time.Millisecond):
	}
	select {
	case second := <-started:
		require.GreaterOrEqual(t, second.Sub(first), 2200*time.Millisecond)
	case <-time.After(4 * time.Second):
		t.Fatal("retry did not resume")
	}
	cancel()
	require.NoError(t, <-done)
}
