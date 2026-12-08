package mcp

import (
	"context"

	"github.com/LukasKH/tutortop/internal/events"
	"github.com/LukasKH/tutortop/internal/workspace"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// A writer's tool that publishes its objective's lesson.

// LessonPublished announces a newly published lesson.
const LessonPublished events.Name[LessonEvent] = "lesson:published"

// LessonEvent is the payload of LessonPublished.
type LessonEvent struct {
	Workspace string               `json:"workspace"`
	Lesson    workspace.LessonInfo `json:"lesson"`
}

var createLessonTool = &mcpsdk.Tool{
	Name:        "create_lesson",
	Description: "Publish the objective's one lesson, before its first task. The app checks it and that every link opens; if it's rejected, fix the problems and call create_lesson again.",
}

func (t *threadTools) createLesson(ctx context.Context, _ *mcpsdk.CallToolRequest, spec workspace.LessonSpec) (*mcpsdk.CallToolResult, any, error) {
	if err := t.ownObjective(spec.ObjectiveID); err != nil {
		return nil, nil, err
	}
	if err := t.w.ValidateLesson(spec); err != nil {
		return nil, nil, fixAndRetry(createLessonTool, err)
	}
	links := append(markdownLinks(spec.Body), spec.PrimarySource.URL)
	for _, s := range spec.Sources {
		links = append(links, s.URL)
	}
	if err := t.links.check(ctx, createLessonTool, links); err != nil {
		return nil, nil, err
	}
	info, err := t.w.SaveLessonForGen(spec, t.writerGen)
	if err != nil {
		return nil, nil, err
	}
	events.Emit(LessonPublished, LessonEvent{Workspace: t.w.ID, Lesson: info})
	return textResult("The lesson " + info.ID + " is available to the learner. Now create the task for this objective, if it doesn't have one."), nil, nil
}
