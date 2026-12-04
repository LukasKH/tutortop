package threads

import (
	"context"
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

	// rewriting runs one RewriteAfter at a time, so two can't stop and
	// clear each other's replacement writers halfway.
	rewriting sync.Mutex
}

// NewWriters starts writers on the thread agents.
func NewWriters(agents *Agents) *Writers {
	return &Writers{agents: agents}
}

// readyAhead is how many unpassed objectives, in plan order, KeepReady keeps
// written, so the learner never waits for the next one.
const readyAhead = 1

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
// Replacement writers show as busy right away, but no writer in w opens its
// CLI until planMsg's turn ends, nor while any other rewrite's turn is
// pending. The hold releases on any planner outcome so cleared objectives
// aren't left empty; stopping a writer or ending the workspace still cancels it.
// Fails without clearing only if the planning tutor can't take planMsg; errors
// from ClearUnsolved are posted in the plan chat instead of returned.
func (wr *Writers) RewriteAfter(w *workspace.Workspace, planMsg Message, keepLessonID, why string) error {
	wr.rewriting.Lock()
	defer wr.rewriting.Unlock()
	release := wr.agents.held.hold(w.ID)
	if err := wr.agents.trySend(w, workspace.PlanThread, planMsg, release); err != nil {
		release()
		return err
	}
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
		wr.Write(w, o, why)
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
// objective's page shows. During a rewrite the writer shows as busy but waits
// for the planner (RewriteAfter).
func (wr *Writers) Write(w *workspace.Workspace, o workspace.Objective, why string) {
	t := workspace.WriterThread(o.ID)
	msg := contextFor(w, t) + fmt.Sprintf("[app] Write for the objective “%s” (%s). %s", o.Title, o.ID, why)
	if err := wr.agents.queue(w, t, prompt{text: msg}); err != nil {
		postFailure(w, t.String(), err.Error())
	}
}

// writerHolds keeps each workspace's writers from opening their CLIs while
// one or more holds on it are outstanding. A writer checks when it's about to
// open, not when it's queued, so it waits for every rewrite pending then,
// whichever order the rewrites were set up in.
type writerHolds struct {
	mu          sync.Mutex
	byWorkspace map[string]*writerHold
}

// writerHold is one workspace's outstanding holds.
type writerHold struct {
	count    int
	released chan struct{} // closed once count drops to 0
}

// hold holds back wsID's writers until the returned release is called.
// Calling release more than once is harmless.
func (h *writerHolds) hold(wsID string) (release func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	wh := h.byWorkspace[wsID]
	if wh == nil {
		wh = &writerHold{released: make(chan struct{})}
		h.byWorkspace[wsID] = wh
	}
	wh.count++
	return sync.OnceFunc(func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		wh.count--
		if wh.count == 0 {
			close(wh.released)
			delete(h.byWorkspace, wsID)
		}
	})
}

// wait blocks until wsID has no holds or ctx ends, reporting whether the
// writer should go on.
func (h *writerHolds) wait(ctx context.Context, wsID string) bool {
	for {
		h.mu.Lock()
		wh := h.byWorkspace[wsID]
		h.mu.Unlock()
		if wh == nil {
			return ctx.Err() == nil
		}
		select {
		case <-ctx.Done():
			return false
		case <-wh.released:
			// Another rewrite may have started since: check again.
		}
	}
}
