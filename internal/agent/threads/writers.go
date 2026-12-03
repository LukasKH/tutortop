package threads

import (
	"fmt"
	"sync"

	"github.com/LukasKH/tutortop/internal/events"
	"github.com/LukasKH/tutortop/internal/workspace"
)

// Writers write lessons and exercises in the background. Each objective
// gets its own short-lived agent conversation, so several objectives are
// written at once, and the tutoring and planning chats stay free for the
// learner. A writer isn't shown as a chat; the UI shows its objective as
// being written while it's busy.
//
// A writer runs as a threadAgent like any thread (agents.go), with four
// differences: it starts a fresh conversation, it takes no second message
// while it's busy, it ends once it has nothing left to do, and its MCP tools
// publish lessons and tasks (internal/mcp).

// Writers start objectives' writers, on the thread agents.
type Writers struct {
	agents *Agents

	mu    sync.Mutex
	gates map[string]chan struct{} // wsID -> closed once the latest rewrite's planner turn ends
}

// NewWriters starts writers on the thread agents.
func NewWriters(agents *Agents) *Writers {
	return &Writers{
		agents: agents,
		gates:  map[string]chan struct{}{},
	}
}

// readyAhead is how many unpassed objectives, in plan order, KeepReady keeps
// written, so the learner never waits for the next one.
const readyAhead = 2

// KeepReady starts writers for the next unpassed objectives in plan order
// that are missing a lesson or an unsolved exercise.
func (wr *Writers) KeepReady(w *workspace.Workspace, why string) {
	for _, o := range w.NeedsWriting(readyAhead) {
		wr.Write(w, o, why)
	}
}

// RewriteAfter queues planMsg on the planning thread and immediately stops any
// running writers for w, clears already-written lessons (except keepLessonID)
// and tasks of unpassed objectives, and queues fresh writers for cleared
// objectives, any stopped in-flight objectives (such as "Write it now"
// requests), and KeepReady for missing ones ahead.
//
// Replacement writers show as busy right away, but wait to start their watchdog
// and open their CLIs until planMsg's turn ends (including any earlier queued
// plan turn). The gate releases on any planner outcome so cleared objectives
// aren't left empty; stopping a writer or ending the workspace still cancels it.
// Fails without clearing only if the planning tutor can't take planMsg; errors
// from ClearUnsolved are posted in the plan chat instead of returned.
func (wr *Writers) RewriteAfter(w *workspace.Workspace, planMsg Message, keepLessonID, why string) error {
	done := make(chan struct{})
	release := sync.OnceFunc(func() {
		close(done)
		wr.clearGate(w.ID, done)
	})
	if err := wr.agents.trySend(w, workspace.PlanThread, planMsg, release); err != nil {
		return err
	}
	wr.setGate(w.ID, done)
	stoppedIDs := wr.agents.endWriters(w.ID)
	cleared, err := w.ClearUnsolved(keepLessonID)
	if len(cleared) > 0 {
		events.Emit(events.WorkspaceChanged, events.Workspace{Workspace: w.ID})
	}
	started := map[string]bool{}
	start := func(o workspace.Objective) {
		if started[o.ID] {
			return
		}
		started[o.ID] = true
		wr.writeWaiting(w, o, why, done)
	}
	for _, o := range cleared {
		start(o)
	}
	for _, o := range w.NeedsWriting(readyAhead) {
		start(o)
	}
	if cur, curErr := w.Curriculum(); curErr == nil && cur != nil {
		p := w.Progress()
		for _, id := range stoppedIDs {
			if o, _, ok := cur.Objective(id); ok && p.Objectives[id].Status != workspace.ObjectivePassed {
				start(o)
			}
		}
	}
	if err != nil {
		Post(w, workspace.ChatItem{
			Thread: workspace.PlanThread.String(),
			Role:   workspace.RoleNotice,
			Status: workspace.ChatFailed,
			Text:   "Couldn't regenerate unsolved lessons and exercises: " + err.Error(),
		})
	}
	return nil
}

// Write starts a writer for one objective, unless one is already at work on
// it. why tells the writer what prompted it, and the message carries the
// objective's sources (writerContext). Like a chat message, it doesn't wait
// for the start; a failure is posted in the writer's thread, which the
// objective's page shows.
func (wr *Writers) Write(w *workspace.Workspace, o workspace.Objective, why string) {
	wr.writeWaiting(w, o, why, wr.activeGate(w.ID))
}

func (wr *Writers) writeWaiting(w *workspace.Workspace, o workspace.Objective, why string, gate <-chan struct{}) {
	t := workspace.WriterThread(o.ID)
	msg := contextFor(w, t) + fmt.Sprintf("[app] Write for the objective “%s” (%s). %s", o.Title, o.ID, why)
	if err := wr.agents.queueWaiting(w, t, prompt{text: msg}, gate); err != nil {
		postFailure(w, t.String(), err.Error())
	}
}

func (wr *Writers) setGate(wsID string, done chan struct{}) {
	wr.mu.Lock()
	defer wr.mu.Unlock()
	select {
	case <-done:
		return
	default:
	}
	wr.gates[wsID] = done
}

func (wr *Writers) clearGate(wsID string, done chan struct{}) {
	wr.mu.Lock()
	defer wr.mu.Unlock()
	if wr.gates[wsID] == done {
		delete(wr.gates, wsID)
	}
}

func (wr *Writers) activeGate(wsID string) <-chan struct{} {
	wr.mu.Lock()
	defer wr.mu.Unlock()
	return wr.gates[wsID]
}
