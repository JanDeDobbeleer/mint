package mint

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/JanDeDobbeleer/mint/internal/journal"
	"github.com/JanDeDobbeleer/mint/internal/state"
)

func TestScheduledRecoveryUsesOriginalQueueKey(t *testing.T) {
	const key = "project:flow:2026-01-01T00:00:00Z"
	record := journal.Record{State: state.State{
		Run: journal.RunKey(key), Flow: "flow", Issue: "0", ScheduledAt: "2026-01-01T00:00:00Z",
	}}
	job, err := recoveryJob("project", record)
	require.NoError(t, err)
	require.Equal(t, key, job.Key)
	require.Equal(t, record.State.Run, job.Run)
	record.State.ScheduledAt = "2026-01-02T00:00:00Z"
	_, err = recoveryJob("project", record)
	require.ErrorContains(t, err, "does not match")
}

func TestLegacyScheduledRecoveryRetainsRunKey(t *testing.T) {
	record := journal.Record{State: state.State{Run: "old-run", Flow: "flow", Issue: "0"}}
	job, err := recoveryJob("project", record)
	require.NoError(t, err)
	require.Equal(t, "project:flow:old-run", job.Key)
}
