package threads

import (
	"context"
	"fmt"
	"sync"
	"time"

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
// while it's busy, it ends once it has nothing left to do (policyFor), and its
// MCP tools publish lessons and tasks (internal/mcp).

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

// endWriters stops every running writer for wsID, drops their MCP endpoints,
// and returns the objective IDs that were being written so RewriteAfter can
// restart requested writes (such as "Write it now") alongside cleared ones.
func (ag *Agents) endWriters(wsID string) []string {
	ag.mu.Lock()
	var stopped []string
	for key, ta := range ag.agents {
		if key.ws == wsID && ta.thread.Kind == workspace.WriterKind {
			stopped = append(stopped, ta.thread.ID)
			ag.end(ta)
		}
	}
	ag.mu.Unlock()
	ag.mcp.ForgetWriters(wsID)
	return stopped
}

// watchWriter ends a writer that shows no sign of life for ta.idle: no event
// from its CLI and no running sandbox check.
func (ag *Agents) watchWriter(ctx context.Context, w *workspace.Workspace, ta *threadAgent) {
	t := time.NewTimer(ta.idle)
	defer t.Stop()
	rearm := func() {
		if ta.checks.Load() > 0 {
			t.Stop()
			return
		}
		t.Reset(max(0, ta.idle-ta.idleTime()))
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ta.watchCh:
			rearm()
		case <-t.C:
			if ag.stalled(w, ta) {
				return
			}
			rearm()
		}
	}
}

// stalled ends a writer its watchdog found stuck, and says why in its
// thread, which the objective's page shows. Posting before end() under ag.mu
// orders the notice ahead of busy:false so a quick retry clears it cleanly.
// It reports whether the writer is done (ended now or already gone).
func (ag *Agents) stalled(w *workspace.Workspace, ta *threadAgent) bool {
	ag.mu.Lock()
	defer ag.mu.Unlock()
	if ag.agents[ta.key] != ta {
		return true
	}
	if ta.checks.Load() > 0 || ta.idleTime() < ta.idle {
		return false // raced with alive() or a sandbox check
	}
	postFailure(w, ta.key.name, "The writer stopped making progress, so it was stopped.")
	ag.end(ta)
	return true
}

// finishWriterTurn verifies that a writer published both parts of its
// objective. If it published only one part (e.g. the lesson without the
// exercise), it nudges the same session once to publish the missing part; if
// anything is still missing afterwards, it posts a failure notice so the UI
// prompts the learner to retry instead of silently leaving it unwritten.
func (ag *Agents) finishWriterTurn(ctx context.Context, w *workspace.Workspace, ta *threadAgent) error {
	missingLesson, missingTask := writerMissing(w, ta.thread.ID)
	if !missingLesson && !missingTask {
		return nil
	}
	if missingLesson != missingTask {
		nudge := "[app] You published the lesson, but not the exercise yet. Call create_task now."
		if missingLesson {
			nudge = "[app] You published the exercise, but not the lesson yet. Call create_lesson now."
		}
		ta.tr.startTurn()
		err := ta.cli.Prompt(ctx, nudge, nil)
		ta.tr.endTurn()
		if err != nil || ctx.Err() != nil {
			return err
		}
		missingLesson, missingTask = writerMissing(w, ta.thread.ID)
	}
	if missingLesson || missingTask {
		postFailure(w, ta.key.name, missingWriterMessage(missingLesson, missingTask))
	}
	return nil
}

// alive records a sign of life from a writer's CLI.
func (ta *threadAgent) alive() {
	if ta.watchCh == nil {
		return
	}
	ta.lastAlive.Store(int64(time.Since(ta.started)))
	ta.pingWatch()
}

// pauseWatch pauses a writer's watchdog while a sandbox check runs.
func (ta *threadAgent) pauseWatch() {
	if ta.watchCh == nil {
		return
	}
	ta.checks.Add(1)
	ta.pingWatch()
}

// resumeWatch resumes a writer's watchdog once a sandbox check finishes.
func (ta *threadAgent) resumeWatch() {
	if ta.watchCh == nil {
		return
	}
	ta.lastAlive.Store(int64(time.Since(ta.started)))
	ta.checks.Add(-1)
	ta.pingWatch()
}

func (ta *threadAgent) pingWatch() {
	select {
	case ta.watchCh <- struct{}{}:
	default:
	}
}

func (ta *threadAgent) idleTime() time.Duration {
	return time.Since(ta.started) - time.Duration(ta.lastAlive.Load())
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

// writerMissing reports whether an unpassed objective in w's curriculum is
// missing a lesson or an exercise.
func writerMissing(w *workspace.Workspace, objectiveID string) (missingLesson, missingTask bool) {
	cur, err := w.Curriculum()
	if err != nil || cur == nil {
		return false, false
	}
	if _, _, ok := cur.Objective(objectiveID); !ok {
		return false, false
	}
	p := w.Progress()
	op := p.Objectives[objectiveID]
	if op.Status == workspace.ObjectivePassed {
		return false, false
	}
	lessons, _ := w.Lessons()
	hasLesson := false
	for _, l := range lessons {
		if l.Objective == objectiveID {
			hasLesson = true
			break
		}
	}
	return !hasLesson, len(op.Tasks) == 0
}

func missingWriterMessage(missingLesson, missingTask bool) string {
	switch {
	case missingLesson && missingTask:
		return "The writer finished without publishing the lesson or exercise."
	case missingLesson:
		return "The writer finished without publishing the lesson."
	default:
		return "The writer finished without publishing the exercise."
	}
}
