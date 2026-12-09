package mcp

import (
	"context"

	"github.com/LukasKH/tutortop/internal/events"
	"github.com/LukasKH/tutortop/internal/sandbox"
	"github.com/LukasKH/tutortop/internal/workspace"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// A writer's tool that publishes its objective's task, once it passes the
// quality gate.

// TaskPublished announces a newly published task.
const TaskPublished events.Name[TaskEvent] = "task:published"

// TaskEvent is the payload of TaskPublished.
type TaskEvent struct {
	Workspace string             `json:"workspace"`
	Task      workspace.TaskInfo `json:"task"`
}

var createTaskTool = &mcpsdk.Tool{
	Name: "create_task",
	Description: "Submit the objective's exercise. The app publishes it only once it passes the quality gate in a sandbox; " +
		"if the gate fails, fix the task using the report and call create_task again.",
}

type createTaskOutput struct {
	Published bool                `json:"published"`
	TaskID    string              `json:"taskId,omitempty"`
	Gate      *sandbox.GateReport `json:"gate,omitempty"`
	Report    string              `json:"report"`
}

// createTask publishes a task only once it passes the quality gate.
func (t *threadTools) createTask(ctx context.Context, req *mcpsdk.CallToolRequest, spec workspace.TaskSpec) (*mcpsdk.CallToolResult, createTaskOutput, error) {
	if err := t.ownObjective(spec.ObjectiveID); err != nil {
		return nil, createTaskOutput{}, err
	}
	spec, tc, err := t.w.ValidateSpec(spec)
	if err != nil {
		return nil, createTaskOutput{}, err
	}
	defer keepAlive(ctx, req, "checking "+spec.Title)()
	rep, err := t.qualityGate(ctx, spec, tc)
	if err != nil {
		return nil, createTaskOutput{}, sandboxProblem(err)
	}
	out := createTaskOutput{Gate: &rep, Report: rep.String()}
	if !rep.Passed {
		// Unlike a returned error, this error result keeps the structured
		// gate report, so the agent sees which check failed.
		return &mcpsdk.CallToolResult{IsError: true}, out, nil
	}
	info, err := t.w.SaveTaskForGen(spec, tc.Language, rep.Names, t.writerGen)
	if err != nil {
		return nil, out, err
	}
	out.Published, out.TaskID = true, info.ID
	out.Report += "Task " + info.ID + " is now available to the learner."
	events.Emit(TaskPublished, TaskEvent{Workspace: t.w.ID, Task: info})
	return nil, out, nil
}

// qualityGate runs a task's quality gate, showing it on the objective's page
// while it runs and after.
func (t *threadTools) qualityGate(ctx context.Context, spec workspace.TaskSpec, tc sandbox.Toolchain) (sandbox.GateReport, error) {
	finish := t.ui.StartCheck(t.w.ID, SandboxCheck{Kind: CheckTask, Thread: t.thread.String(), Objective: t.thread.ID, Title: spec.Title})
	rep, err := t.runner.Gate(ctx, sandbox.GateInput{
		Toolchain:   tc,
		Starter:     spec.Starter,
		Reference:   spec.Reference,
		Tests:       spec.Tests,
		HiddenTests: spec.HiddenTests,
	})
	finish(rep.Passed)
	return rep, err
}
