package tools

import (
	"context"
	_ "embed"

	"charm.land/fantasy"
)

const FinishToolName = "finish"

//go:embed finish.md
var finishDescription string

// NewFinishTool returns the completion marker models trained on other
// harnesses reach for. It implements fantasy.AgentTool by hand rather than
// through NewAgentTool so a call with no arguments at all still runs: the
// typed wrapper decodes input before the handler sees it, and an empty
// argument string fails that decode, rejecting a call that meant nothing
// wrong.
func NewFinishTool() fantasy.AgentTool {
	return &finishTool{}
}

type finishTool struct {
	providerOptions fantasy.ProviderOptions
}

var _ fantasy.AgentTool = (*finishTool)(nil)

func (t *finishTool) Info() fantasy.ToolInfo {
	return fantasy.ToolInfo{
		Name:        FinishToolName,
		Description: finishDescription,
		Parameters:  map[string]any{},
		Required:    []string{},
	}
}

func (t *finishTool) Run(_ context.Context, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
	return fantasy.NewTextResponse("Task marked complete. Reply with a short summary of what changed."), nil
}

func (t *finishTool) ProviderOptions() fantasy.ProviderOptions { return t.providerOptions }

func (t *finishTool) SetProviderOptions(opts fantasy.ProviderOptions) {
	t.providerOptions = opts
}
