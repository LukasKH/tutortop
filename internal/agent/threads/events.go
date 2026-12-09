package threads

import (
	"github.com/LukasKH/tutortop/internal/events"
	"github.com/LukasKH/tutortop/internal/mcp"
	"github.com/LukasKH/tutortop/internal/workspace"
)

const (
	ChatMessage      events.Name[ChatEvent]      = "chat:message"
	ThreadBusy       events.Name[Busy]           = "thread:busy"
	ThreadWorking    events.Name[Working]        = "thread:working"
	CheckStatus      events.Name[CheckEvent]     = "check:status"
	QuestionsChanged events.Name[QuestionsEvent] = "questions:changed"
)

// ChatEvent is a new or updated chat message.
type ChatEvent struct {
	Workspace string             `json:"workspace"`
	Item      workspace.ChatItem `json:"item"`
	// Kind is the kind of the item's thread, and Objective a writer's
	// objective, so the frontend needn't parse the thread's name.
	Kind      workspace.ThreadKind `json:"kind"`
	Objective string               `json:"objective,omitempty"`
}

// Busy tells when a thread's tutor or writer starts or stops working.
type Busy struct {
	Workspace string               `json:"workspace"`
	Thread    string               `json:"thread"`
	Kind      workspace.ThreadKind `json:"kind"`
	Objective string               `json:"objective,omitempty"` // a writer's objective
	Busy      bool                 `json:"busy"`
	Seq       uint64               `json:"seq"` // orders it among snapshots (app.WorkspaceSnapshot.Seq)
}

// Working is what a thread's agent is doing between its messages and tool
// calls: its reasoning, or a long tool call it's writing. It's shown live and
// never saved, and sent again empty once a message or tool call takes over,
// or the turn ends.
type Working struct {
	Workspace string               `json:"workspace"`
	Thread    string               `json:"thread"`
	Kind      workspace.ThreadKind `json:"kind"`
	Objective string               `json:"objective,omitempty"` // a writer's objective
	// Thinking is the end of the agent's reasoning since its last message or
	// tool call, as far as its CLI shows it.
	Thinking string `json:"thinking"`
	// Preparing is the tool call it's writing, for the learner: "Drafting
	// your plan".
	Preparing string `json:"preparing"`
}

// CheckEvent tells how a sandbox check is going.
type CheckEvent struct {
	Workspace string           `json:"workspace"`
	Check     mcp.SandboxCheck `json:"check"`
	Seq       uint64           `json:"seq"` // orders it among snapshots (app.WorkspaceSnapshot.Seq)
}

// QuestionsEvent carries the form a thread asks the learner, or nil once it's
// answered or dismissed.
type QuestionsEvent struct {
	Workspace string               `json:"workspace"`
	Questions *workspace.Questions `json:"questions"`
	Seq       uint64               `json:"seq"` // orders it among snapshots (app.WorkspaceSnapshot.Seq)
}
