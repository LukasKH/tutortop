package threads

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LukasKH/tutortop/internal/agent"
	"github.com/LukasKH/tutortop/internal/events"
	"github.com/LukasKH/tutortop/internal/mcp"
	"github.com/LukasKH/tutortop/internal/mcp/mcptest"
	"github.com/LukasKH/tutortop/internal/sandbox"
	"github.com/LukasKH/tutortop/internal/settings"
	"github.com/LukasKH/tutortop/internal/workspace"
)

// Queueing doesn't wait for the agent to start. A thread is busy from the
// moment a message is queued, through its agent's start, until every queued
// message is answered.
func TestBusyFromStartUntilQueueIsDone(t *testing.T) {
	ag, fake, w := newHeldAgents(t)
	busy := func() bool { b := busyThreads(ag, w); return b["plan"] }

	fake.holdStart = make(chan struct{})
	queue(t, ag, w, workspace.PlanThread, "one")
	if !busy() {
		t.Fatal("idle while starting")
	}
	close(fake.holdStart)
	first := fake.next(t)
	queue(t, ag, w, workspace.PlanThread, "two")
	first.end(nil)
	second := fake.next(t)
	if second.text != "two" || second.s != first.s {
		t.Fatalf("second turn = %q on a new session: %v", second.text, second.s != first.s)
	}
	if !busy() {
		t.Fatal("idle between queued turns")
	}
	second.end(nil)
	eventually(t, "idle once answered", func() bool { return !busy() })

	// An agent ended mid-turn shows idle too.
	shown := recordBusy(t)
	queue(t, ag, w, workspace.PlanThread, "three")
	fake.next(t)
	ag.EndWorkspace(w.ID)
	if busy() || shown.last("plan") != "idle" {
		t.Fatalf("after the workspace ended: busy %v, last event %q", busy(), shown.last("plan"))
	}
}

// A writer starts fresh, isn't queued twice, keeps its sandbox check while
// it works and ends after its turn, with a failure if the turn failed; the
// next message starts a new writer.
func TestWriterEndsAfterItsTurn(t *testing.T) {
	ag, fake, w := newHeldAgents(t)
	writer := workspace.WriterThread("go.errors")

	queue(t, ag, w, writer, "write")
	turn := fake.next(t)
	if turn.s.opts.ResumeID != "" {
		t.Fatalf("writer resumed %q", turn.s.opts.ResumeID)
	}
	queue(t, ag, w, writer, "write again")
	ag.StartCheck(w.ID, events.SandboxCheck{Kind: events.CheckTask, Thread: writer.String(), Title: "Wrap errors"})
	if busy, checks := busyThreads(ag, w), ag.State(w).Checks; !busy[writer.String()] || !checks["go.errors"].Running {
		t.Fatalf("busy %v, checks %v", busy, checks)
	}
	turn.end(nil)
	eventually(t, "writer gone", func() bool {
		busy, checks := busyThreads(ag, w), ag.State(w).Checks
		return len(busy) == 0 && len(checks) == 0 && turn.s.closed.Load()
	})
	if saved, _ := w.UseProvider("claude"); len(saved) != 0 {
		t.Fatalf("a writer's resume id was saved: %v", saved)
	}

	queue(t, ag, w, writer, "write")
	again := fake.next(t)
	if again.s == turn.s || again.text != "write" {
		t.Fatalf("got %q on the first writer: %v", again.text, again.s == turn.s)
	}

	// A failed turn, such as one Antigravity cancelled after a refusal, ends
	// the writer with a failure on its objective, so it can be written again.
	again.end(errors.New("turn ended in Antigravity after Tutortop refused read_file"))
	eventually(t, "failed writer gone", func() bool {
		busy := busyThreads(ag, w)
		return len(busy) == 0 && again.s.closed.Load() && failures(w, writer) == 1
	})
	queue(t, ag, w, writer, "write")
	if retry := fake.next(t); retry.s == again.s {
		t.Fatal("retried on the failed writer")
	}
}

// A writer that shows no sign of life is ended and its thread shows idle,
// with a failure on its objective, so it can be written again. A running
// sandbox check doesn't count as stuck.
func TestStuckWriterIsEnded(t *testing.T) {
	ag, fake, w := newHeldAgents(t)
	busy := recordBusy(t)
	ag.writerIdle = 120 * time.Millisecond
	writer := workspace.WriterThread("go.errors")

	queue(t, ag, w, writer, "write")
	stuck := fake.next(t)
	// Activity from the CLI resets the watchdog and keeps the writer alive past writerIdle.
	for range 6 {
		stuck.s.onEvent(agent.Event{Kind: agent.EventThinking, Text: "."})
		time.Sleep(ag.writerIdle / 4)
	}
	if b := busyThreads(ag, w); !b[writer.String()] {
		t.Fatal("ended while receiving events")
	}
	first := ag.StartCheck(w.ID, events.SandboxCheck{Kind: events.CheckTask, Thread: writer.String(), Title: "Wrap errors"})
	second := ag.StartCheck(w.ID, events.SandboxCheck{Kind: events.CheckTask, Thread: writer.String(), Title: "Wrap errors"})
	time.Sleep(2 * ag.writerIdle)
	first.Fail()
	// A second overlapping check keeps the watchdog paused until it finishes too.
	time.Sleep(2 * ag.writerIdle)
	if b := busyThreads(ag, w); !b[writer.String()] {
		t.Fatal("ended during a sandbox check")
	}
	second.Fail()
	eventually(t, "stuck writer ended", func() bool {
		b := busyThreads(ag, w)
		return !b[writer.String()] && stuck.s.closed.Load() && busy.last(writer.String()) == "idle"
	})
	eventually(t, "failure shown", func() bool { return failures(w, writer) == 1 })

	ag.writerIdle = time.Minute
	queue(t, ag, w, writer, "write")
	again := fake.next(t)
	if again.s == stuck.s {
		t.Fatal("retried on the stuck writer")
	}
	again.end(nil)
	eventually(t, "retry done", func() bool { b := busyThreads(ag, w); return !b[writer.String()] })
}

// Stopping a writer ends it at once, while it works or while its CLI is
// still opening, without a failure; the next message starts a new one.
func TestStoppedWriterEnds(t *testing.T) {
	ag, fake, w := newHeldAgents(t)
	busy := recordBusy(t)
	writer := workspace.WriterThread("go.errors")
	idle := func() bool { b := busyThreads(ag, w); return !b[writer.String()] }

	queue(t, ag, w, writer, "write")
	turn := fake.next(t)
	turn.s.onEvent(agent.Event{Kind: agent.EventThinking, Text: "Drafting"})
	ag.stop(w.ID, writer)
	if !idle() || !turn.s.closed.Load() || busy.last(writer.String()) != "idle" {
		t.Fatalf("after stop: idle %v, closed %v, last event %q", idle(), turn.s.closed.Load(), busy.last(writer.String()))
	}
	if w := busy.working(writer.String()); w.Thinking != "" || w.Preparing != "" {
		t.Fatalf("working not cleared on stop: %+v", w)
	}
	// Late events from the stopped CLI don't bring its working state back.
	turn.s.onEvent(agent.Event{Kind: agent.EventThinking, Text: "late"})
	if w := busy.working(writer.String()); w.Thinking != "" || w.Preparing != "" {
		t.Fatalf("late event restored working after stop: %+v", w)
	}

	fake.holdStart = make(chan struct{})
	queue(t, ag, w, writer, "write")
	ag.stop(w.ID, writer)
	if !idle() {
		t.Fatal("busy after stopping while opening")
	}
	close(fake.holdStart)

	queue(t, ag, w, writer, "write")
	again := fake.next(t)
	if again.s == turn.s || again.text != "write" {
		t.Fatalf("got %q on the stopped writer: %v", again.text, again.s == turn.s)
	}
	again.end(nil)
	eventually(t, "idle", idle)
	if n := failures(w, writer); n != 0 {
		t.Fatalf("%d failures shown for a stop", n)
	}
}

// A stale watchdog callback that raced with alive() or a sandbox check does
// not kill an active writer, and a stopped writer's late check status does
// not clobber a retried writer.
func TestWriterWatchdogAndChecksRaceSafely(t *testing.T) {
	ag, fake, w := newHeldAgents(t)
	ag.writerIdle = time.Minute
	writer := workspace.WriterThread("go.errors")

	queue(t, ag, w, writer, "write")
	_ = fake.next(t)
	ag.mu.Lock()
	ta1 := ag.agents[threadKey{w.ID, writer.String()}]
	ag.mu.Unlock()

	// Simulates a timer callback acquiring ag.mu after alive() already reset the deadline.
	ag.stalled(w, ta1)
	if b := busyThreads(ag, w); !b[writer.String()] {
		t.Fatal("stalled ended an active writer whose deadline hasn't passed")
	}

	// Stopping writer 1 while its check is running and retrying starts writer 2;
	// writer 1's late finish call must not touch writer 2.
	finishOld := ag.StartCheck(w.ID, events.SandboxCheck{Kind: events.CheckTask, Thread: writer.String(), Title: "Old check"})
	ag.stop(w.ID, writer)
	queue(t, ag, w, writer, "write again")
	second := fake.next(t)
	finishOld.Fail()
	if checks := ag.State(w).Checks; len(checks) != 0 {
		t.Fatalf("stale writer check leaked onto retried writer: %+v", checks)
	}
	second.end(nil)
	eventually(t, "retry done", func() bool { b := busyThreads(ag, w); return !b[writer.String()] })

	// A chat's toolchain check finishing after its agent ended still emits
	// Running: false so the UI never stays stuck on a running check.
	busy := recordBusy(t)
	queue(t, ag, w, workspace.PlanThread, "setup rust")
	planTurn := fake.next(t)
	finishToolchain := ag.StartCheck(w.ID, events.SandboxCheck{Kind: events.CheckToolchain, Thread: workspace.PlanThread.String(), Title: "Rust"})
	ag.EndWorkspace(w.ID)
	planTurn.end(nil)
	finishToolchain.Fail()
	if c, ok := busy.check(workspace.PlanThread.String()); !ok || c.Running {
		t.Fatalf("toolchain check after agent end = (%+v, %v), want Running: false", c, ok)
	}
}

// A writer's first message hands it its objective's sources: the module's
// references and the learner's resources.
func TestWriterGetsItsSources(t *testing.T) {
	ag, fake, w := newHeldAgents(t)
	ref := workspace.Source{Title: "Go blog: Working with Errors", URL: "https://go.dev/blog/go1.13-errors"}
	o := workspace.Objective{ID: "go.errors", Name: "Wrapping errors", Title: "Wrap errors"}
	plan := workspace.Curriculum{
		Language: "go",
		Modules: []workspace.Module{{
			ID:         "errors",
			Title:      "Errors",
			References: []workspace.Source{ref},
			Objectives: []workspace.Objective{o},
		}},
	}
	if err := w.Propose(plan); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ApproveProposal(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.Dir, "RESOURCES.md"), []byte("# Resources\n\n- [Effective Go](https://go.dev/doc/effective_go): idioms\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	NewWriters(ag).Write(w, o, "The learner just approved the plan.")
	turn := fake.next(t)
	for _, want := range []string{"[context]", "[" + ref.Title + "](" + ref.URL + ")", "[Effective Go](https://go.dev/doc/effective_go)", "Write for the objective “Wrap errors” (go.errors)"} {
		if !strings.Contains(turn.text, want) {
			t.Errorf("writer's message lacks %q:\n%s", want, turn.text)
		}
	}
	turn.end(nil)
}

// New settings restart a thread's agent once it's idle, resuming its
// conversation, but not while it works.
func TestSettingsRestartIdleSession(t *testing.T) {
	ag, fake, w := newHeldAgents(t)
	queue(t, ag, w, workspace.PlanThread, "one")
	first := fake.next(t)
	if err := ag.settings.Save(settings.Prefs{Provider: "claude", Models: map[string]settings.ModelChoice{"claude": {Model: "other"}}}); err != nil {
		t.Fatal(err)
	}
	queue(t, ag, w, workspace.PlanThread, "two")
	first.end(nil)
	second := fake.next(t)
	if second.s != first.s {
		t.Fatal("restarted a busy session")
	}
	second.end(nil)
	eventually(t, "idle", func() bool { b := busyThreads(ag, w); return !b["plan"] })

	queue(t, ag, w, workspace.PlanThread, "three")
	third := fake.next(t)
	if third.s == first.s || !first.s.closed.Load() {
		t.Fatal("the idle session wasn't restarted")
	}
	if third.s.opts.Model != "other" || third.s.opts.ResumeID != first.s.ID() {
		t.Fatalf("restarted with model %q, resuming %q", third.s.opts.Model, third.s.opts.ResumeID)
	}
}

// Opening a lesson closes the idle task tutors, but not a busy one or the plan.
func TestIdleTutorsCloseWhenAnotherStarts(t *testing.T) {
	ag, fake, w := newHeldAgents(t)
	open := func(thread workspace.Thread) *heldSession {
		t.Helper()
		queue(t, ag, w, thread, "hi")
		return fake.next(t).s
	}
	answer := func(thread workspace.Thread, s *heldSession) {
		t.Helper()
		s.turn <- nil
		eventually(t, thread.String()+" idle", func() bool { b := busyThreads(ag, w); return !b[thread.String()] })
	}
	busyTask := open(workspace.TaskThread("0001-busy"))
	idleTask := open(workspace.TaskThread("0002-idle"))
	answer(workspace.TaskThread("0002-idle"), idleTask)
	plan := open(workspace.PlanThread)
	answer(workspace.PlanThread, plan)

	open(workspace.LessonThread("0001-errors"))
	if !idleTask.closed.Load() || busyTask.closed.Load() || plan.closed.Load() {
		t.Fatalf("closed: idle task %v, busy task %v, plan %v", idleTask.closed.Load(), busyTask.closed.Load(), plan.closed.Load())
	}
	// The closed tutor's thread starts a new one when it's used again.
	if again := open(workspace.TaskThread("0002-idle")); again == idleTask {
		t.Fatal("reused a closed session")
	}
}

// A stop that lands after the turn finished on its own, as the queue drains,
// doesn't drop the learner's next message.
func TestStopAfterTurnEndsKeepsNextMessage(t *testing.T) {
	ag, fake, w := newHeldAgents(t)
	// onDone runs after the turn's reply is in, but before the thread shows idle.
	stopLate := func() { ag.stop(w.ID, workspace.PlanThread) }
	if err := ag.trySend(w, workspace.PlanThread, Message{Role: workspace.RoleUser, Shown: "explain", Agent: "explain"}, stopLate); err != nil {
		t.Fatal(err)
	}
	fake.next(t).end(nil)
	eventually(t, "idle", func() bool { b := busyThreads(ag, w); return !b["plan"] })

	queue(t, ag, w, workspace.PlanThread, "and now?")
	if turn := fake.next(t); turn.text != "and now?" {
		t.Fatalf("next turn = %q", turn.text)
	}
}

// Stop cuts the turn short; the notice comes after what was said so far.
func TestStopPostsNoticeAfterReply(t *testing.T) {
	ag, fake, w := newHeldAgents(t)
	queue(t, ag, w, workspace.PlanThread, "explain")
	turn := fake.next(t)
	turn.s.onEvent(agent.Event{Kind: agent.EventText, Text: "Well, "})
	ag.stop(w.ID, workspace.PlanThread)
	eventually(t, "stopped", func() bool { c, _ := w.Chat(workspace.PlanThread); return len(c) == 2 })
	chat, _ := w.Chat(workspace.PlanThread)
	if chat[0].Role != workspace.RoleAssistant || chat[0].Text != "Well, " || chat[1].Role != workspace.RoleNotice {
		t.Fatalf("chat = %+v", chat)
	}
}

// Stopping a chat thread while its CLI is still opening cancels startup
// immediately, posts the stopped notice, and prevents the cancelled prompt from
// running once the CLI opens.
func TestStopWhileOpeningCancelsChatTurn(t *testing.T) {
	ag, fake, w := newHeldAgents(t)
	thread := workspace.LessonThread("0001-intro")
	idle := func() bool { b := busyThreads(ag, w); return !b[thread.String()] }

	fake.holdStart = make(chan struct{})
	queue(t, ag, w, thread, "first prompt")
	ag.stop(w.ID, thread)
	if !idle() {
		t.Fatal("chat thread still busy after Stop during CLI startup")
	}
	chat, _ := w.Chat(thread)
	if len(chat) != 1 || chat[0].Role != workspace.RoleNotice || !strings.Contains(chat[0].Text, "Stopped") {
		t.Fatalf("chat after early stop = %+v, want Stopped notice", chat)
	}
	close(fake.holdStart)

	queue(t, ag, w, thread, "second prompt")
	turn := fake.next(t)
	if turn.text != "second prompt" {
		t.Fatalf("started turn = %q, want only second prompt", turn.text)
	}
	turn.end(nil)
	eventually(t, "idle after second prompt", idle)
}

// SupersedeTurn flushes already-streamed prose ahead of a learner answer or plan
// approval mark and drops late closing prose from that turn so nothing stale
// lands after the mark, while the next turn streams normally.
func TestSupersedeTurnDropsTrailingProse(t *testing.T) {
	ag, fake, w := newHeldAgents(t)
	queue(t, ag, w, workspace.PlanThread, "propose")
	first := fake.next(t)
	first.s.onEvent(agent.Event{Kind: agent.EventText, Text: "Here is your plan."})

	ag.SupersedeTurn(w.ID, workspace.PlanThread)
	Post(w, workspace.ChatItem{
		Thread: workspace.PlanThread.String(),
		Role:   workspace.RoleNotice,
		Mark:   workspace.MarkPlanApproved,
		Text:   "You approved the plan (revision 1).",
	})
	first.s.onEvent(agent.Event{Kind: agent.EventText, Text: "Go ahead and approve whenever you're ready!"})
	first.end(nil)

	queue(t, ag, w, workspace.PlanThread, "next change")
	second := fake.next(t)
	second.s.onEvent(agent.Event{Kind: agent.EventText, Text: "Updated plan."})
	second.end(nil)
	eventually(t, "plan idle", func() bool { b := busyThreads(ag, w); return !b["plan"] })

	chat, _ := w.Chat(workspace.PlanThread)
	if len(chat) != 3 {
		t.Fatalf("chat = %+v, want 3 items (pre-approval prose, mark, post-approval reply)", chat)
	}
	if chat[0].Text != "Here is your plan." || chat[1].Mark != workspace.MarkPlanApproved || chat[2].Text != "Updated plan." {
		t.Fatalf("unexpected chat order/contents: %+v", chat)
	}
}

// A writer that publishes only one part of an objective (e.g. lesson without
// exercise) is nudged once in the same session. If it publishes the missing
// part on the nudge it finishes cleanly; if anything is still missing it posts
// a failure notice so the UI offers retry.
func TestWriterNudgesIncompleteTurnAndReportsMissing(t *testing.T) {
	ag, fake, w := newHeldAgents(t)
	plan := workspace.Curriculum{
		Language: "go",
		Modules: []workspace.Module{{
			ID:         "m1",
			Title:      "Basics",
			References: []workspace.Source{{Title: "Go docs", URL: "https://go.dev/doc/"}},
			Objectives: []workspace.Objective{
				{ID: "go.one", Name: "One", Title: "Objective one"},
				{ID: "go.two", Name: "Two", Title: "Objective two"},
				{ID: "go.three", Name: "Three", Title: "Objective three"},
			},
		}},
	}
	if err := w.Propose(plan); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ApproveProposal(); err != nil {
		t.Fatal(err)
	}
	saveLesson := func(obj string) {
		t.Helper()
		_, err := w.SaveLessonForGen(workspace.LessonSpec{
			ObjectiveID:   obj,
			Title:         "Lesson " + obj,
			Summary:       "Summary.",
			Body:          "Body.\n\n```go\nvar x = 1\n```",
			PrimarySource: workspace.Source{Title: "Go", URL: "https://go.dev/"},
			Quiz: []workspace.QuizQuestion{
				{Question: "A?", Options: []string{"a", "b"}, Answer: 0, Explanation: "A."},
				{Question: "B?", Options: []string{"a", "b"}, Answer: 1, Explanation: "B."},
			},
		}, 0)
		if err != nil {
			t.Fatal(err)
		}
	}
	saveTask := func(obj string) {
		t.Helper()
		_, err := w.SaveTaskForGen(workspace.TaskSpec{
			ObjectiveID: obj,
			Title:       "Task " + obj,
			Statement:   workspace.Statement{Task: "Do it."},
			Starter:     sandbox.Files{"main.go": "package main\n"},
			Reference:   sandbox.Files{"main.go": "package main\n"},
			Tests:       sandbox.Files{"main_test.go": "package main\n"},
			HiddenTests: sandbox.Files{"hidden_test.go": "package main\n"},
		}, "go", sandbox.TestNames{Visible: []string{"TestA"}, Hidden: []string{"TestB"}}, 0)
		if err != nil {
			t.Fatal(err)
		}
	}

	// go.one: publishes lesson on turn 1 -> receives nudge -> publishes task on turn 2 -> 0 failures.
	w1 := workspace.WriterThread("go.one")
	queue(t, ag, w, w1, "write one")
	t1 := fake.next(t)
	saveLesson("go.one")
	t1.end(nil)
	nudge1 := fake.next(t)
	if nudge1.s != t1.s || !strings.Contains(nudge1.text, "create_task") {
		t.Fatalf("nudge1 = %q on same session %v, want create_task nudge on same session", nudge1.text, nudge1.s == t1.s)
	}
	saveTask("go.one")
	nudge1.end(nil)
	eventually(t, "w1 idle", func() bool { b := busyThreads(ag, w); return !b[w1.String()] })
	if n := failures(w, w1); n != 0 {
		t.Fatalf("w1 failures = %d, want 0", n)
	}

	// go.two: publishes lesson on turn 1 -> still omits task on nudge -> posts failure notice.
	w2 := workspace.WriterThread("go.two")
	queue(t, ag, w, w2, "write two")
	t2 := fake.next(t)
	saveLesson("go.two")
	t2.end(nil)
	nudge2 := fake.next(t)
	nudge2.end(nil)
	eventually(t, "w2 idle with failure", func() bool {
		b := busyThreads(ag, w)
		return !b[w2.String()] && failures(w, w2) == 1
	})

	// go.three: publishes nothing on turn 1 -> posts failure immediately without hanging on a nudge.
	w3 := workspace.WriterThread("go.three")
	queue(t, ag, w, w3, "write three")
	t3 := fake.next(t)
	t3.end(nil)
	eventually(t, "w3 idle with failure", func() bool {
		b := busyThreads(ag, w)
		return !b[w3.String()] && failures(w, w3) == 1
	})
}

// When the agent can't start or its process exits, the thread shows the
// error once in the chat and goes idle, and the next message starts a new
// agent.
func TestFailedAgentIsReplaced(t *testing.T) {
	ag, fake, w := newHeldAgents(t)
	idle := func() bool { b := busyThreads(ag, w); return !b["plan"] }
	fake.holdStart = make(chan struct{})
	fake.startErr = errors.New("claude isn't installed")
	queue(t, ag, w, workspace.PlanThread, "one")
	queue(t, ag, w, workspace.PlanThread, "one again")
	close(fake.holdStart)
	eventually(t, "idle after a failed start", idle)
	fake.startErr = nil
	queue(t, ag, w, workspace.PlanThread, "two")
	crashed := fake.next(t)
	crashed.end(fmt.Errorf("%w: out of memory", agent.ErrExited))
	eventually(t, "idle after the crash", idle)
	queue(t, ag, w, workspace.PlanThread, "three")
	if fake.next(t).s == crashed.s {
		t.Fatal("queued on a stopped agent")
	}
	// One for the failed start, though two messages waited for it, and one
	// for the crash.
	eventually(t, "failures shown", func() bool { return failures(w, workspace.PlanThread) >= 2 })
	if n := failures(w, workspace.PlanThread); n != 2 {
		t.Fatalf("%d failures shown", n)
	}
}

// RewriteAfter marks replacement writers busy right away while waiting for the
// planner turn: stopping or failing the planner releases the gate so cleared
// objectives are still written, stopping one waiting writer drops only that
// one, EndWorkspace cancels waiting writers, the writer watchdog pauses while
// waiting, and Write during a pending rewrite waits for the planner too.
func TestRewriteAfterGateLifecycle(t *testing.T) {
	approve := func(t *testing.T, w *workspace.Workspace, ids ...string) {
		t.Helper()
		objs := make([]workspace.Objective, len(ids))
		for i, id := range ids {
			objs[i] = workspace.Objective{ID: id, Name: id, Title: id}
		}
		plan := workspace.Curriculum{Language: "go", Modules: []workspace.Module{{
			ID:         "basics",
			Title:      "Basics",
			References: []workspace.Source{{Title: "Go docs", URL: "https://go.dev/doc/"}},
			Objectives: objs,
		}}}
		if err := w.Propose(plan); err != nil {
			t.Fatal(err)
		}
		if _, err := w.ApproveProposal(); err != nil {
			t.Fatal(err)
		}
	}

	drainWriters := func(t *testing.T, fake *heldAgents, want ...string) {
		t.Helper()
		got := map[string]bool{}
		for range want {
			turn := fake.next(t)
			for _, id := range want {
				if strings.Contains(turn.text, id) {
					got[id] = true
				}
			}
			turn.end(nil)
		}
		for _, id := range want {
			if !got[id] {
				t.Fatalf("writer %s did not start; started = %v", id, got)
			}
		}
	}

	t.Run("stop planner releases waiting writers", func(t *testing.T) {
		ag, fake, w := newHeldAgents(t)
		approve(t, w, "go.one", "go.two")
		wr := NewWriters(ag)
		w1, w2 := workspace.WriterThread("go.one"), workspace.WriterThread("go.two")

		if err := wr.RewriteAfter(w, Message{Role: workspace.RoleNotice, Shown: "fb", Agent: "update notes"}, "", "regen"); err != nil {
			t.Fatal(err)
		}
		fake.next(t)
		if b := busyThreads(ag, w); !b[w1.String()] || b[w2.String()] {
			t.Fatalf("busy = %v, want only the next objective's writer", b)
		}
		if len(fake.turns) != 0 {
			t.Fatal("writer started before planner finished")
		}

		ag.stop(w.ID, workspace.PlanThread)
		drainWriters(t, fake, "go.one")
		eventually(t, "all threads idle", func() bool { b := busyThreads(ag, w); return len(b) == 0 })
	})

	t.Run("failed planner releases waiting writers", func(t *testing.T) {
		ag, fake, w := newHeldAgents(t)
		approve(t, w, "go.one", "go.two")
		wr := NewWriters(ag)

		if err := wr.RewriteAfter(w, Message{Role: workspace.RoleNotice, Shown: "fb", Agent: "update notes"}, "", "regen"); err != nil {
			t.Fatal(err)
		}
		planTurn := fake.next(t)
		planTurn.end(errors.New("planner exploded"))
		drainWriters(t, fake, "go.one")
		eventually(t, "all threads idle", func() bool { b := busyThreads(ag, w); return len(b) == 0 })
	})

	t.Run("planner CLI open failure unblocks waiting writers", func(t *testing.T) {
		ag, fake, w := newHeldAgents(t)
		approve(t, w, "go.one")
		wr := NewWriters(ag)
		w1 := workspace.WriterThread("go.one")
		fake.holdStart = make(chan struct{})
		fake.startErr = errors.New("claude isn't installed")

		if err := wr.RewriteAfter(w, Message{Role: workspace.RoleNotice, Shown: "fb", Agent: "update notes"}, "", "regen"); err != nil {
			t.Fatal(err)
		}
		if b := busyThreads(ag, w); !b[w1.String()] {
			t.Fatalf("writer not immediately busy: %v", b)
		}
		close(fake.holdStart)
		eventually(t, "all threads idle after open failure", func() bool { b := busyThreads(ag, w); return len(b) == 0 })
	})

	t.Run("stopping one waiting writer and watchdog pause while waiting", func(t *testing.T) {
		ag, fake, w := newHeldAgents(t)
		ag.writerIdle = 50 * time.Millisecond
		approve(t, w, "go.one", "go.two")
		wr := NewWriters(ag)
		w1, w2 := workspace.WriterThread("go.one"), workspace.WriterThread("go.two")

		if err := wr.RewriteAfter(w, Message{Role: workspace.RoleNotice, Shown: "fb", Agent: "update notes"}, "", "regen"); err != nil {
			t.Fatal(err)
		}
		planTurn := fake.next(t)
		wr.Write(w, workspace.Objective{ID: "go.two", Title: "Two"}, "write now")

		// Waiting longer than writerIdle must not trigger the writer watchdog.
		time.Sleep(3 * ag.writerIdle)
		if b := busyThreads(ag, w); !b[w1.String()] || !b[w2.String()] {
			t.Fatalf("watchdog killed waiting writers: %v", b)
		}

		// Stop w1 while waiting; when planner completes, only w2 should start.
		ag.stop(w.ID, w1)
		if b := busyThreads(ag, w); b[w1.String()] || !b[w2.String()] {
			t.Fatalf("after stopping w1: busy = %v", b)
		}
		ag.writerIdle = time.Minute
		planTurn.end(nil)
		drainWriters(t, fake, "go.two")
		eventually(t, "all idle", func() bool { b := busyThreads(ag, w); return len(b) == 0 })
		if len(fake.turns) != 0 {
			t.Fatal("stopped writer w1 started unexpectedly")
		}
	})

	t.Run("Write during pending rewrite waits for planner", func(t *testing.T) {
		ag, fake, w := newHeldAgents(t)
		approve(t, w, "go.one", "go.two", "go.three")
		wr := NewWriters(ag)
		w3 := workspace.WriterThread("go.three")
		w2 := workspace.WriterThread("go.two")

		if err := wr.RewriteAfter(w, Message{Role: workspace.RoleNotice, Shown: "fb", Agent: "update notes"}, "", "regen"); err != nil {
			t.Fatal(err)
		}
		planTurn := fake.next(t)

		// Requesting a later objective ("Write it now") while the planner is
		// updating NOTES.md marks it busy immediately but waits for the planner too.
		wr.Write(w, workspace.Objective{ID: "go.three", Title: "Three"}, "write now")
		if b := busyThreads(ag, w); !b[w3.String()] || b[w2.String()] {
			t.Fatalf("busy = %v, want go.one and go.three", b)
		}
		if len(fake.turns) != 0 {
			t.Fatal("go.three started before planner finished")
		}

		planTurn.end(nil)
		drainWriters(t, fake, "go.one", "go.three")
		eventually(t, "all idle", func() bool { b := busyThreads(ag, w); return len(b) == 0 })
	})

	t.Run("overlapping rewrites hold writers until the last planner turn", func(t *testing.T) {
		ag, fake, w := newHeldAgents(t)
		approve(t, w, "go.one", "go.two")
		wr := NewWriters(ag)
		w1 := workspace.WriterThread("go.one")

		var wg sync.WaitGroup
		for _, note := range []string{"update notes A", "update notes B"} {
			wg.Go(func() {
				if err := wr.RewriteAfter(w, Message{Role: workspace.RoleNotice, Shown: "fb", Agent: note}, "", "regen"); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if b := busyThreads(ag, w); !b[w1.String()] {
			t.Fatalf("writer not immediately busy: %v", b)
		}

		// The first planner turn ending must not release the writers while the
		// second is still updating NOTES.md.
		first := fake.next(t)
		first.end(nil)
		second := fake.next(t)
		if !strings.Contains(second.text, "update notes") || second.text == first.text {
			t.Fatalf("second turn = %q, want the other planner turn", second.text)
		}
		time.Sleep(50 * time.Millisecond)
		if n := fake.started.Load(); n != 1 {
			t.Fatalf("%d CLIs opened before the last planner turn ended, want only the planner's", n)
		}

		second.end(nil)
		drainWriters(t, fake, "go.one")
		eventually(t, "all idle", func() bool { b := busyThreads(ag, w); return len(b) == 0 })
	})

	t.Run("EndWorkspace cancels waiting writers without starting CLIs", func(t *testing.T) {
		ag, fake, w := newHeldAgents(t)
		approve(t, w, "go.one", "go.two")
		wr := NewWriters(ag)

		if err := wr.RewriteAfter(w, Message{Role: workspace.RoleNotice, Shown: "fb", Agent: "update notes"}, "", "regen"); err != nil {
			t.Fatal(err)
		}
		fake.next(t)
		ag.EndWorkspace(w.ID)
		eventually(t, "all idle", func() bool { b := busyThreads(ag, w); return len(b) == 0 })
		if len(fake.turns) != 0 {
			t.Fatal("writer started after workspace ended")
		}
	})
}

// newHeldAgents is a workspace's thread agents whose turns last until the
// test ends them.
func newHeldAgents(t *testing.T) (*Agents, *heldAgents, *workspace.Workspace) {
	t.Helper()
	fake := &heldAgents{turns: make(chan heldTurn, 8)}
	ag, store := newTestAgents(t, fake)
	if err := ag.settings.Save(settings.Prefs{Provider: "claude"}); err != nil {
		t.Fatal(err)
	}
	w, err := store.Create("Go", "claude")
	if err != nil {
		t.Fatal(err)
	}
	return ag, fake, w
}

// newTestAgents runs thread agents on cli, with the settings and the
// workspaces in store in temp dirs, and links that all open. They end with
// the test.
func newTestAgents(t *testing.T, cli CLI) (*Agents, *workspace.Store) {
	t.Helper()
	tools, err := mcp.Start(sandbox.New(), mcptest.Links())
	if err != nil {
		t.Fatal(err)
	}
	ag := NewAgents(settings.NewStore(filepath.Join(t.TempDir(), "settings.yaml")), tools, cli)
	t.Cleanup(ag.endAll)
	return ag, newTestStore(t)
}

// newTestStore keeps a test's workspaces in temp dirs.
func newTestStore(t *testing.T) *workspace.Store {
	return &workspace.Store{Root: t.TempDir()}
}

// newTestWorkspace is a new workspace in a newTestStore.
func newTestWorkspace(t *testing.T) *workspace.Workspace {
	t.Helper()
	w, err := newTestStore(t).Create("Go", "claude")
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// queue queues a message for a thread's agent.
func queue(t *testing.T, ag *Agents, w *workspace.Workspace, thread workspace.Thread, msg string) {
	t.Helper()
	if err := ag.queue(w, thread, prompt{text: msg}); err != nil {
		t.Fatal(err)
	}
}

// heldAgents fakes the agent CLI the thread agents start.
type heldAgents struct {
	holdStart chan struct{} // if set, starts wait until it's closed
	startErr  error         // if set, starts fail
	started   atomic.Int32
	turns     chan heldTurn // turns that have started
}

func (f *heldAgents) Start(ctx context.Context, _ agent.ProviderID, opts agent.Options, onEvent func(agent.Event)) (agent.Session, error) {
	if f.holdStart != nil {
		<-f.holdStart
	}
	if f.startErr != nil {
		return nil, f.startErr
	}
	return &heldSession{agents: f, id: fmt.Sprint("session-", f.started.Add(1)), opts: opts, onEvent: onEvent, turn: make(chan error, 1), cancel: make(chan struct{}, 1)}, nil
}

// next waits for the next turn to start.
func (f *heldAgents) next(t *testing.T) heldTurn {
	t.Helper()
	select {
	case turn := <-f.turns:
		return turn
	case <-time.After(2 * time.Second):
		t.Fatal("no turn started")
		return heldTurn{}
	}
}

type heldTurn struct {
	s      *heldSession
	text   string
	images []agent.Image
}

// end makes the turn's Prompt return err.
func (turn heldTurn) end(err error) { turn.s.turn <- err }

type heldSession struct {
	agents  *heldAgents
	id      string
	opts    agent.Options
	onEvent func(agent.Event)
	turn    chan error // the current turn returns what's sent here; buffered, so ending a turn that's gone doesn't hang the test
	cancel  chan struct{}
	closed  atomic.Bool
}

func (s *heldSession) Prompt(ctx context.Context, text string, images []agent.Image) error {
	s.agents.turns <- heldTurn{s, text, images}
	select {
	case err := <-s.turn:
		return err
	case <-s.cancel:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *heldSession) ID() string { return s.id }

func (s *heldSession) Cancel() {
	select {
	case s.cancel <- struct{}{}:
	default:
	}
}

func (s *heldSession) Close() error { s.closed.Store(true); return nil }

// failures counts the failures shown in a thread's chat.
func failures(w *workspace.Workspace, thread workspace.Thread) (n int) {
	chat, _ := w.Chat(thread)
	for _, c := range chat {
		if c.Status == workspace.ChatFailed {
			n++
		}
	}
	return n
}

// busyEvents records the thread:busy, thread:working and check:status events
// sent during a test.
type busyEvents struct {
	mu      sync.Mutex
	latest  map[string]bool                // by thread
	current map[string]events.Working      // by thread
	checks  map[string]events.SandboxCheck // by thread
}

// recordBusy records the thread:busy, thread:working and check:status events
// until the test ends.
func recordBusy(t *testing.T) *busyEvents {
	t.Helper()
	b := &busyEvents{
		latest:  map[string]bool{},
		current: map[string]events.Working{},
		checks:  map[string]events.SandboxCheck{},
	}
	events.SetEmitter(func(_ string, data any) {
		switch e := data.(type) {
		case events.Busy:
			b.mu.Lock()
			b.latest[e.Thread] = e.Busy
			b.mu.Unlock()
		case events.Working:
			b.mu.Lock()
			b.current[e.Thread] = e
			b.mu.Unlock()
		case events.Check:
			b.mu.Lock()
			b.checks[e.Check.Thread] = e.Check
			b.mu.Unlock()
		}
	})
	t.Cleanup(func() { events.SetEmitter(nil) })
	return b
}

// check is the last check:status sent for a thread.
func (b *busyEvents) check(thread string) (events.SandboxCheck, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	c, ok := b.checks[thread]
	return c, ok
}

// working is the last thread:working state sent for a thread.
func (b *busyEvents) working(thread string) events.Working {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.current[thread]
}

// last is what the last event for a thread said: "busy", "idle", or "" if none came.
func (b *busyEvents) last(thread string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	busy, ok := b.latest[thread]
	switch {
	case !ok:
		return ""
	case busy:
		return "busy"
	}
	return "idle"
}

// eventually waits up to two seconds for cond to hold.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting: %s", what)
		}
	}
}

// busyThreads is which of w's threads are busy now, by name.
func busyThreads(ag *Agents, w *workspace.Workspace) map[string]bool {
	busy := map[string]bool{}
	for name, b := range ag.State(w).Busy {
		busy[name] = b.Busy
	}
	return busy
}

// Questions are numbered in the same sequence as snapshots, and a snapshot
// reads them under its number, so the frontend can tell whether a snapshot
// was read before or after the questions changed.
func TestQuestionsAreOrderedWithSnapshots(t *testing.T) {
	ag, _, w := newHeldAgents(t)
	var mu sync.Mutex
	var sent []events.Questions
	events.SetEmitter(func(_ string, data any) {
		if q, ok := data.(events.Questions); ok {
			mu.Lock()
			sent = append(sent, q)
			mu.Unlock()
		}
	})
	t.Cleanup(func() { events.SetEmitter(nil) })

	before := ag.State(w)
	q := workspace.Questions{Thread: "plan", Questions: []workspace.Question{{ID: "a", Question: "A?"}, {ID: "b", Question: "B?"}}}
	if err := ag.SetQuestions(w, &q); err != nil {
		t.Fatal(err)
	}
	after := ag.State(w)
	if err := ag.SetQuestions(w, nil); err != nil {
		t.Fatal(err)
	}
	cleared := ag.State(w)

	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 2 || sent[0].Questions == nil || sent[1].Questions != nil {
		t.Fatalf("sent %+v, want the questions, then nil", sent)
	}
	if before.Questions != nil || before.Seq >= sent[0].Seq {
		t.Errorf("snapshot before: questions %v, seq %d; want none, before the event's %d", before.Questions, before.Seq, sent[0].Seq)
	}
	if after.Questions == nil || after.Seq <= sent[0].Seq || after.Seq >= sent[1].Seq {
		t.Errorf("snapshot between: questions %v, seq %d; want them, between %d and %d", after.Questions, after.Seq, sent[0].Seq, sent[1].Seq)
	}
	if cleared.Questions != nil || cleared.Seq <= sent[1].Seq {
		t.Errorf("snapshot after clearing: questions %v, seq %d; want none, after %d", cleared.Questions, cleared.Seq, sent[1].Seq)
	}
}

// A snapshot says what kind of thread is busy, and a writer's objective, so
// the frontend doesn't parse thread names.
func TestBusyEventsCarryThreadKind(t *testing.T) {
	ag, fake, w := newHeldAgents(t)
	writer := workspace.WriterThread("go.errors")
	queue(t, ag, w, writer, "write")
	fake.next(t)
	b := ag.State(w).Busy[writer.String()]
	if !b.Busy || b.Kind != workspace.WriterKind || b.Objective != "go.errors" {
		t.Errorf("snapshot busy = %+v, want the writer of go.errors", b)
	}
}
