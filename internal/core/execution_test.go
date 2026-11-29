package core

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestToolPolicySeparatesFetchFromExecution(t *testing.T) {
	for _, policy := range []ToolPolicy{
		{Network: NetworkEnabled, Workspace: WorkspaceReadOnly, Tools: []string{ToolRead, ToolFetch, ToolFinish}},
		{Network: NetworkDisabled, Workspace: WorkspaceReadWrite, Tools: []string{ToolRead, ToolEdit, ToolExec, ToolFinish}},
	} {
		require.NoError(t, policy.Validate())
	}
	for _, policy := range []ToolPolicy{
		{Network: NetworkEnabled, Workspace: WorkspaceReadOnly, Tools: []string{ToolExec, ToolFinish}},
		{Network: NetworkEnabled, Workspace: WorkspaceReadWrite, Tools: []string{ToolRead, ToolFinish}},
		{Network: NetworkDisabled, Workspace: WorkspaceReadWrite, Tools: []string{ToolFetch, ToolFinish}},
		{Network: NetworkDisabled, Workspace: WorkspaceReadOnly, Tools: []string{ToolEdit, ToolFinish}},
		{Network: NetworkDisabled, Workspace: WorkspaceReadOnly, Tools: []string{"shell", ToolFinish}},
		{Network: NetworkDisabled, Workspace: WorkspaceReadOnly, Tools: []string{ToolRead}},
		{Network: NetworkDisabled, Workspace: WorkspaceReadOnly, Tools: []string{ToolFinish, ToolFinish}},
	} {
		require.Error(t, policy.Validate())
		require.False(t, policy.Allows(ToolExec))
	}
}

func TestExecutionPolicyNeverEnablesNetworking(t *testing.T) {
	require.NoError(t, (ExecutionPolicy{Network: NetworkDisabled}).Validate())
	require.Error(t, (ExecutionPolicy{Network: NetworkEnabled}).Validate())
	require.Error(t, (ExecutionPolicy{}).Validate())
}
