package mcp

import (
	"context"
	"errors"
	"strings"

	"github.com/LukasKH/tutortop/internal/events"
	"github.com/LukasKH/tutortop/internal/workspace"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// The chats' tools for talking with the learner and shaping the plan: ask
// them questions (every chat), pick the workspace's icon and propose a
// curriculum (the plan only).

var askUserTool = &mcpsdk.Tool{
	Name:        "ask_user",
	Description: "Show the learner 2-4 focused questions as a form. Use it instead of asking in prose. The app decides where the form shows, so don't say where; say something like \"I've sent you a few questions\". End your turn after calling this; the answers arrive as the next message.",
}

type askUserInput struct {
	Intro     string               `json:"intro,omitempty" jsonschema:"one sentence shown above the questions"`
	Questions []workspace.Question `json:"questions"`
}

// askUser shows a form in this thread. The answers come back to this thread,
// so the form remembers which one asked.
func (t *threadTools) askUser(_ context.Context, _ *mcpsdk.CallToolRequest, in askUserInput) (*mcpsdk.CallToolResult, any, error) {
	if len(in.Questions) < 2 || len(in.Questions) > 4 {
		return nil, nil, errors.New("ask 2-4 questions")
	}
	q := workspace.Questions{Thread: t.thread.String(), Intro: in.Intro, Questions: in.Questions}
	if err := t.ui.SetQuestions(t.w, &q); err != nil {
		return nil, nil, err
	}
	return textResult("The learner can see the questions now. End your turn; the answers will arrive as the next message."), nil, nil
}

var setIconTool = &mcpsdk.Tool{
	Name: "set_icon",
	Description: "Set the workspace's picture: the language or tool it centres on, else the glyph closest to the topic. " +
		"Call it once you know the topic while get_state shows no icon, and again if the plan changes direction. One of: " + strings.Join(workspace.Icons(), ", ") + ".",
}

type setIconInput struct {
	Icon string `json:"icon"`
}

func (t *threadTools) setIcon(_ context.Context, _ *mcpsdk.CallToolRequest, in setIconInput) (*mcpsdk.CallToolResult, any, error) {
	if err := t.w.SetIcon(in.Icon); err != nil {
		return nil, nil, err
	}
	events.Emit(events.WorkspaceChanged, events.Workspace{Workspace: t.w.ID})
	return textResult("The workspace shows the " + in.Icon + " icon now."), nil, nil
}

// CurriculumProposed announces that the plan tutor proposed a curriculum.
const CurriculumProposed events.Name[events.Workspace] = "curriculum:proposed"

var proposeCurriculumTool = &mcpsdk.Tool{
	Name:        "propose_curriculum",
	Description: "Show a curriculum (new or revised) to the learner for approval; never write curriculum.yaml yourself. The app checks that every reference opens. Keep the ids of unchanged objectives so progress carries over. End your turn after calling this.",
}

type proposeCurriculumInput struct {
	Language     string                 `json:"language" jsonschema:"default task language: go, python or a set_toolchain id"`
	TaskDefaults workspace.TaskDefaults `json:"taskDefaults,omitempty"`
	Modules      []workspace.Module     `json:"modules"`
}

// proposeCurriculum saves a proposal for the learner to approve. Approving
// it is the learner's call, in the app, not the agent's.
func (t *threadTools) proposeCurriculum(ctx context.Context, _ *mcpsdk.CallToolRequest, in proposeCurriculumInput) (*mcpsdk.CallToolResult, any, error) {
	cur := workspace.Curriculum{
		Language:     in.Language,
		TaskDefaults: in.TaskDefaults,
		Modules:      in.Modules,
	}
	if err := t.links.check(ctx, proposeCurriculumTool, cur.URLs()); err != nil {
		return nil, nil, err
	}
	if err := t.w.Propose(cur); err != nil {
		return nil, nil, fixAndRetry(proposeCurriculumTool, err)
	}
	events.Emit(CurriculumProposed, events.Workspace{Workspace: t.w.ID})
	return textResult("The proposal is shown to the learner. End your turn now. If they approve, the app has writers prepare the first lessons and tasks; if they want changes, you'll get a message."), nil, nil
}
