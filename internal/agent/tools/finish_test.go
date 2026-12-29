package tools

import (
	"testing"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
)

func TestFinishToolHasNoRequiredParams(t *testing.T) {
	t.Parallel()
	tool := NewFinishTool()
	require.Equal(t, FinishToolName, tool.Info().Name)
	require.Empty(t, tool.Info().Required)
	require.Empty(t, tool.Info().Parameters)
}

// Models that expect a completion tool send whatever they were trained to
// send; every form has to decode and get a result that points back at the
// final summary.
func TestFinishToolAcceptsImprovisedInput(t *testing.T) {
	t.Parallel()
	tool := NewFinishTool()
	for _, input := range []string{"", "{}", `null`, `{"summary":"done"}`} {
		resp, err := tool.Run(t.Context(), fantasy.ToolCall{ID: "f1", Name: FinishToolName, Input: input})
		require.NoError(t, err, input)
		require.False(t, resp.IsError, input)
		require.Contains(t, resp.Content, "summary", input)
		require.False(t, resp.StopTurn, input)
	}
}
