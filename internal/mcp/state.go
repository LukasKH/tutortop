package mcp

import (
	"context"
	"encoding/json"

	"github.com/LukasKH/tutortop/internal/sandbox"
	"github.com/LukasKH/tutortop/internal/workspace"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// The tool every thread gets: reading the workspace's state.

var getStateTool = &mcpsdk.Tool{
	Name:        "get_state",
	Description: "The workspace as JSON: icon (empty until set), mission, notes, curriculum, pending proposal, progress, tasks, lessons with quiz results (answered, correct on first try), recent attempts, and toolchains set up besides the built-ins.",
}

// stateOutput is get_state's reply. It goes back as text, not structured
// content: an output schema would cost every thread its size in tokens on
// each turn, and structured content would send the state twice.
type stateOutput struct {
	Icon       string                   `json:"icon"`
	Mission    string                   `json:"mission"`
	Notes      string                   `json:"notes"`
	Curriculum *workspace.Curriculum    `json:"curriculum"`
	Proposal   *workspace.Curriculum    `json:"pendingProposal"`
	Progress   workspace.Progress       `json:"progress"`
	Tasks      []workspace.TaskStatus   `json:"tasks"`
	Lessons    []workspace.LessonStatus `json:"lessons"`
	Recent     []workspace.Attempt      `json:"recentAttempts"`
	Toolchains []sandbox.ToolchainSpec  `json:"toolchains"`
}

func (t *threadTools) getState(context.Context, *mcpsdk.CallToolRequest, struct{}) (*mcpsdk.CallToolResult, any, error) {
	w := t.w
	out := stateOutput{Icon: w.Meta.Icon, Mission: w.ReadDoc("MISSION.md"), Notes: w.ReadDoc("NOTES.md"), Progress: w.Progress()}
	out.Curriculum, _ = w.Curriculum()
	out.Proposal, _ = w.Proposal()
	out.Tasks, _ = w.TaskStatuses()
	out.Lessons, _ = w.LessonStatuses()
	attempts, _ := w.Attempts()
	out.Recent = attempts[max(0, len(attempts)-20):]
	out.Toolchains = w.ToolchainSpecs()
	b, err := json.Marshal(out)
	if err != nil {
		return nil, nil, err
	}
	return textResult(string(b)), nil, nil
}
