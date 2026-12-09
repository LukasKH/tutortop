package workspace_test

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/LukasKH/tutortop/internal/sandbox"
	"github.com/LukasKH/tutortop/internal/workspace"
)

// Only a submission that passed every test is progress. Runs, failed
// submits and hints never are, and a pass stays a pass.
func TestProgressCountsOnlyPassedSubmissions(t *testing.T) {
	w := newWorkspace(t)
	approve(t, w, "a", "b", "c", "d")
	ta := addTask(t, w, "a")
	tb := addTask(t, w, "b")
	tc := addTask(t, w, "c")

	record(t, w,
		workspace.Attempt{TaskID: ta.ID, Kind: workspace.AttemptSubmit, Status: sandbox.StatusPassed},
		workspace.Attempt{TaskID: ta.ID, Kind: workspace.AttemptSubmit, Status: sandbox.StatusFailed}, // a later failure doesn't undo it
		workspace.Attempt{TaskID: tb.ID, Kind: workspace.AttemptRun, Status: sandbox.StatusPassed},
		workspace.Attempt{TaskID: tb.ID, Kind: workspace.AttemptHint, HintLevel: 2},
		workspace.Attempt{TaskID: tb.ID, Kind: workspace.AttemptHint, HintLevel: 1},
		workspace.Attempt{TaskID: tc.ID, Kind: workspace.AttemptSubmit, Status: sandbox.StatusError},
	)

	p := w.Progress()
	if p.Passed != 1 || p.Total != 4 || p.PassedEver != 1 {
		t.Fatalf("passed %d of %d, ever %d; want 1 of 4, ever 1", p.Passed, p.Total, p.PassedEver)
	}
	want := map[string]workspace.ObjectiveStatus{"a": workspace.ObjectivePassed, "b": workspace.ObjectiveInProgress, "c": workspace.ObjectiveInProgress, "d": workspace.ObjectivePlanned}
	for id, status := range want {
		if got := p.Objectives[id].Status; got != status {
			t.Errorf("objective %s is %q, want %q", id, got, status)
		}
	}
	if !slices.Equal(p.Objectives["a"].Tasks, []string{ta.ID}) {
		t.Errorf("objective a lists tasks %v, want [%s]", p.Objectives["a"].Tasks, ta.ID)
	}
	// The frontend reads tasks as a list, so an objective without any is [], not null.
	b, _ := json.Marshal(p.Objectives["d"])
	if !strings.Contains(string(b), `"tasks":[]`) {
		t.Errorf("objective without tasks encodes as %s", b)
	}

	statuses, err := w.TaskStatuses()
	if err != nil || len(statuses) != 3 || statuses[0].ID != ta.ID || statuses[1].ID != tb.ID {
		t.Fatalf("statuses not in task order: %+v, %v", statuses, err)
	}
	// The deepest hint, not the last one.
	if statuses[1].HintLevel != 2 || w.Hints(tb.ID) != (workspace.HintUse{Count: 2, Highest: 2}) {
		t.Errorf("hints: status %+v, use %+v; want 2 asked, deepest 2", statuses[1], w.Hints(tb.ID))
	}
}

// A crash can leave the attempt log's last line half written. It's skipped,
// a line's missing fields don't take the line before's values, and the next
// attempt still lands on a line of its own.
func TestProgressReadsATornAttemptLog(t *testing.T) {
	w := newWorkspace(t)
	approve(t, w, "a", "b", "c")
	ta := addTask(t, w, "a")
	tb := addTask(t, w, "b")
	tc := addTask(t, w, "c")
	log := `{"taskId":"` + ta.ID + `","kind":"submit","status":"passed"}
{"taskId":"` + tb.ID + `","kind":"submit"}
{"taskId":"` + tc.ID + `","kind":"submit","status":"pass`
	if err := os.WriteFile(filepath.Join(w.Dir, ".tutortop", "attempts.jsonl"), []byte(log), 0o644); err != nil {
		t.Fatal(err)
	}
	record(t, w, workspace.Attempt{TaskID: tc.ID, Kind: workspace.AttemptSubmit, Status: sandbox.StatusPassed})
	want := map[string]workspace.ObjectiveStatus{"a": workspace.ObjectivePassed, "b": workspace.ObjectiveInProgress, "c": workspace.ObjectivePassed}
	p := w.Progress()
	for id, status := range want {
		if got := p.Objectives[id].Status; got != status {
			t.Errorf("objective %s is %q, want %q", id, got, status)
		}
	}
}

// Changing the plan never looks like losing progress: an objective passed
// and then dropped still counts in PassedEver. A finished plan that gains an
// objective isn't complete any more.
func TestProgressSurvivesPlanChanges(t *testing.T) {
	w := newWorkspace(t)
	approve(t, w, "a", "b")
	ta := addTask(t, w, "a")
	tb := addTask(t, w, "b")
	record(t, w,
		workspace.Attempt{TaskID: ta.ID, Kind: workspace.AttemptSubmit, Status: sandbox.StatusPassed},
		workspace.Attempt{TaskID: tb.ID, Kind: workspace.AttemptSubmit, Status: sandbox.StatusPassed},
	)
	if !w.Progress().Complete() {
		t.Error("every objective passed, but the plan isn't complete")
	}

	approve(t, w, "b", "c") // a is dropped, b kept

	p := w.Progress()
	if p.Complete() {
		t.Error("the plan is complete before c has a task")
	}
	if p.Passed != 1 || p.Total != 2 || p.PassedEver != 2 {
		t.Fatalf("passed %d of %d, ever %d; want 1 of 2, ever 2", p.Passed, p.Total, p.PassedEver)
	}
	if _, ok := p.Objectives["a"]; ok {
		t.Error("a dropped objective still shows in the plan's progress")
	}
	if p.Objectives["b"].Status != workspace.ObjectivePassed {
		t.Errorf("kept objective b is %q, want passed", p.Objectives["b"].Status)
	}
}

// Writers keep the next unpassed objectives ready: each needs a lesson and
// a task the learner hasn't solved. Passed objectives don't use up the
// look-ahead.
func TestNeedsWriting(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, w *workspace.Workspace)
		want  []string
	}{
		{"nothing written", nil, []string{"a", "b"}},
		{"lesson and task ready", func(t *testing.T, w *workspace.Workspace) {
			addLesson(t, w, "a")
			addTask(t, w, "a")
		}, []string{"b"}},
		{"lesson and task on different objectives", func(t *testing.T, w *workspace.Workspace) {
			addLesson(t, w, "a")
			addTask(t, w, "b")
		}, []string{"a", "b"}},
		{"passed objective is skipped", func(t *testing.T, w *workspace.Workspace) {
			ta := addTask(t, w, "a")
			record(t, w, workspace.Attempt{TaskID: ta.ID, Kind: workspace.AttemptSubmit, Status: sandbox.StatusPassed})
		}, []string{"b", "c"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newWorkspace(t)
			approve(t, w, "a", "b", "c")
			if c.setup != nil {
				c.setup(t, w)
			}
			var got []string
			for _, o := range w.NeedsWriting(2) {
				got = append(got, o.ID)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("needs writing %v, want %v", got, c.want)
			}
		})
	}
}

// ClearUnsolved removes written lessons and tasks of unpassed objectives
// without touching passed ones.
func TestClearUnsolved(t *testing.T) {
	w := newWorkspace(t)
	approve(t, w, "a", "b", "c", "d")
	la := addLesson(t, w, "a")
	ta := addTask(t, w, "a")
	record(t, w, workspace.Attempt{TaskID: ta.ID, Kind: workspace.AttemptSubmit, Status: sandbox.StatusPassed})
	addLesson(t, w, "b")
	addTask(t, w, "b")
	addLesson(t, w, "c")
	addTask(t, w, "c")

	cleared, err := w.ClearUnsolved("")
	if err != nil {
		t.Fatal(err)
	}
	if got := objectiveIDs(cleared); !slices.Equal(got, []string{"b", "c"}) {
		t.Fatalf("cleared %v, want [b c]", got)
	}
	lessons, _ := w.Lessons()
	tasks, _ := w.TaskStatuses()
	if len(lessons) != 1 || lessons[0].ID != la.ID {
		t.Errorf("remaining lessons %+v, want only %s", lessons, la.ID)
	}
	if len(tasks) != 1 || tasks[0].ID != ta.ID {
		t.Errorf("remaining tasks %+v, want only %s", tasks, ta.ID)
	}
}

func TestClearUnsolvedKeepsOpenLesson(t *testing.T) {
	w := newWorkspace(t)
	approve(t, w, "a", "b")
	la := addLesson(t, w, "a")
	addTask(t, w, "a")
	addLesson(t, w, "b")
	addTask(t, w, "b")

	cleared, err := w.ClearUnsolved(la.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := objectiveIDs(cleared); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("cleared %v, want [a b]", got)
	}
	lessons, _ := w.Lessons()
	if len(lessons) != 1 || lessons[0].ID != la.ID {
		t.Errorf("remaining lessons %+v, want only kept lesson %s", lessons, la.ID)
	}
	if tasks, _ := w.TaskStatuses(); len(tasks) != 0 {
		t.Errorf("remaining tasks %+v, want none", tasks)
	}
}

func TestClearUnsolvedAvoidsIDCollisions(t *testing.T) {
	w := newWorkspace(t)
	approve(t, w, "a", "b")
	addLesson(t, w, "a") // 0001
	addTask(t, w, "a")   // 0001
	lb := addLesson(t, w, "b")
	tb := addTask(t, w, "b")
	record(t, w, workspace.Attempt{TaskID: tb.ID, Kind: workspace.AttemptSubmit, Status: sandbox.StatusPassed})

	if _, err := w.ClearUnsolved(""); err != nil {
		t.Fatal(err)
	}
	la2 := addLesson(t, w, "a")
	ta2 := addTask(t, w, "a")
	if !strings.HasPrefix(la2.ID, "0003-") || la2.ID == lb.ID {
		t.Errorf("rewritten lesson id %q, want prefix 0003-", la2.ID)
	}
	if !strings.HasPrefix(ta2.ID, "0003-") || ta2.ID == tb.ID {
		t.Errorf("rewritten task id %q, want prefix 0003-", ta2.ID)
	}
}

func objectiveIDs(objs []workspace.Objective) []string {
	ids := make([]string, len(objs))
	for i, o := range objs {
		ids[i] = o.ID
	}
	return ids
}

// Rewriting the highest-numbered lesson or task with the same title must get a
// new ID so it never inherits old quiz answers, hints or saved chat sessions.
func TestClearUnsolvedNeverReusesDeletedIDs(t *testing.T) {
	w := newWorkspace(t)
	approve(t, w, "a")
	l1 := addLesson(t, w, "a")
	t1 := addTask(t, w, "a")
	if _, err := w.AnswerQuiz(l1.ID, 0, 0); err != nil {
		t.Fatal(err)
	}
	record(t, w, workspace.Attempt{TaskID: t1.ID, Kind: workspace.AttemptHint, HintLevel: 2})
	if err := w.SetResumeID("claude", workspace.LessonThread(l1.ID), "old-lesson-sess"); err != nil {
		t.Fatal(err)
	}
	if err := w.SetResumeID("claude", workspace.TaskThread(t1.ID), "old-task-sess"); err != nil {
		t.Fatal(err)
	}

	if _, err := w.ClearUnsolved(""); err != nil {
		t.Fatal(err)
	}
	l2 := addLesson(t, w, "a")
	t2 := addTask(t, w, "a")
	if l2.ID == l1.ID || !strings.HasPrefix(l2.ID, "0002-") {
		t.Fatalf("rewritten lesson id %q, want a new 0002- id (old was %q)", l2.ID, l1.ID)
	}
	if t2.ID == t1.ID || !strings.HasPrefix(t2.ID, "0002-") {
		t.Fatalf("rewritten task id %q, want a new 0002- id (old was %q)", t2.ID, t1.ID)
	}
	detail, err := w.Lesson(l2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Answered != 0 || len(detail.Results) != 0 {
		t.Errorf("new lesson inherited old quiz answers: answered=%d results=%+v", detail.Answered, detail.Results)
	}
	if h := w.Hints(t2.ID); h.Count != 0 {
		t.Errorf("new task inherited old hints: %+v", h)
	}
}

// Saves from a writer started before ClearUnsolved are rejected under the
// workspace lock while a fresh writer's generation succeeds.
func TestClearUnsolvedRejectsStaleWriter(t *testing.T) {
	w := newWorkspace(t)
	approve(t, w, "a")
	oldGen := w.WriterGen()
	if _, err := w.ClearUnsolved(""); err != nil {
		t.Fatal(err)
	}
	if _, err := w.SaveLessonForGen(lessonSpec("a"), oldGen); !errors.Is(err, workspace.ErrStaleWriter) {
		t.Errorf("stale lesson save got %v, want ErrStaleWriter", err)
	}
	if _, err := w.SaveTaskForGen(taskSpec("a"), "go", sandbox.TestNames{}, oldGen); !errors.Is(err, workspace.ErrStaleWriter) {
		t.Errorf("stale task save got %v, want ErrStaleWriter", err)
	}
	newGen := w.WriterGen()
	if _, err := w.SaveLessonForGen(lessonSpec("a"), newGen); err != nil {
		t.Errorf("fresh lesson save failed: %v", err)
	}
	if _, err := w.SaveTaskForGen(taskSpec("a"), "go", sandbox.TestNames{}, newGen); err != nil {
		t.Errorf("fresh task save failed: %v", err)
	}
}

// Uncommitted learner edits in an unsolved task's work/ folder are committed to
// git history before ClearUnsolved deletes the task folder.
func TestClearUnsolvedPreservesWorkInGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("needs git")
	}
	w := newWorkspace(t)
	approve(t, w, "a")
	ta := addTask(t, w, "a")
	edited := "package task\n\nfunc Sum(a, b int) int { return a + b + 42 }\n"
	if err := w.SaveWork(ta.ID, sandbox.Files{"sum.go": edited}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ClearUnsolved(""); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "show", "HEAD~1:tasks/"+ta.ID+"/work/sum.go")
	cmd.Dir = w.Dir
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "GIT_") })
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("learner work not preserved in git history: %v", err)
	}
	if string(out) != edited {
		t.Errorf("saved work in HEAD~1:\n%s\nwant:\n%s", out, edited)
	}
}

// If staging a later removal fails, earlier staged folders are restored so no
// lesson or task vanishes on error.
func TestClearUnsolvedRollsBackOnMoveFailure(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("chmod 0555 does not block renames for root or on Windows")
	}
	w := newWorkspace(t)
	approve(t, w, "a")
	la := addLesson(t, w, "a")
	privDir := filepath.Join(w.Dir, ".tutortop", "private", "lessons")
	if err := os.Chmod(privDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(privDir, 0o755) })

	cleared, err := w.ClearUnsolved("")
	if err == nil {
		t.Fatal("expected ClearUnsolved to fail when private lessons dir is read-only")
	}
	if len(cleared) != 0 {
		t.Errorf("cleared %v on rolled-back failure, want empty", cleared)
	}
	lessons, err := w.Lessons()
	if err != nil {
		t.Fatal(err)
	}
	if len(lessons) != 1 || lessons[0].ID != la.ID {
		t.Errorf("lessons after rollback = %+v, want %s intact", lessons, la.ID)
	}
}

// If saving workspace.json fails after staging moves, rollback restores the
// lesson and its chat transcript remains intact.
func TestClearUnsolvedPreservesChatsOnMetadataFailure(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("chmod 0555 does not block file creation for root or on Windows")
	}
	w := newWorkspace(t)
	approve(t, w, "a")
	la := addLesson(t, w, "a")
	thread := workspace.LessonThread(la.ID).String()
	if err := w.AppendChat(workspace.ChatItem{Thread: thread, Role: workspace.RoleUser, Text: "keep me"}); err != nil {
		t.Fatal(err)
	}
	metaDir := filepath.Join(w.Dir, ".tutortop")
	if err := os.Chmod(metaDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(metaDir, 0o755) })

	if _, err := w.ClearUnsolved(""); err == nil {
		t.Fatal("expected ClearUnsolved to fail when .tutortop is read-only")
	}
	_ = os.Chmod(metaDir, 0o755)
	if lessons, err := w.Lessons(); err != nil || len(lessons) != 1 || lessons[0].ID != la.ID {
		t.Errorf("lessons after rollback = %+v, err=%v; want %s intact", lessons, err, la.ID)
	}
	chat, err := w.Chat(workspace.LessonThread(la.ID))
	if err != nil {
		t.Fatal(err)
	}
	if len(chat) != 1 || chat[0].Text != "keep me" {
		t.Errorf("chat after rollback = %+v, want preserved message", chat)
	}
}

// A task counts once, on its first pass; a lesson once every question has
// its first answer.
func TestCompletions(t *testing.T) {
	w := newWorkspace(t)
	approve(t, w, "a")
	ta := addTask(t, w, "a")
	lesson := addLesson(t, w, "a") // three questions
	day := time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC)
	at := func(h int) time.Time { return day.Add(time.Duration(h) * time.Hour) }
	record(t, w,
		workspace.Attempt{TaskID: ta.ID, Kind: workspace.AttemptSubmit, Status: sandbox.StatusPassed, At: at(1)},
		workspace.Attempt{TaskID: ta.ID, Kind: workspace.AttemptSubmit, Status: sandbox.StatusPassed, At: at(2)},
		workspace.Attempt{LessonID: lesson.ID, Kind: workspace.AttemptQuiz, Question: 0, At: at(3)},
		workspace.Attempt{LessonID: lesson.ID, Kind: workspace.AttemptQuiz, Question: 0, At: at(4)},
		workspace.Attempt{LessonID: lesson.ID, Kind: workspace.AttemptQuiz, Question: 1, At: at(5)},
		workspace.Attempt{LessonID: lesson.ID, Kind: workspace.AttemptQuiz, Question: 2, At: at(6)},
	)

	cs, err := w.Completions()
	if err != nil {
		t.Fatal(err)
	}
	want := []workspace.Completion{{Kind: "task", At: at(1)}, {Kind: "lesson", At: at(6)}}
	if !slices.EqualFunc(cs, want, func(a, b workspace.Completion) bool { return a.Kind == b.Kind && a.At.Equal(b.At) }) {
		t.Errorf("completions %+v, want %+v", cs, want)
	}
}

func TestSummarizeStreaks(t *testing.T) {
	now := time.Date(2026, 3, 10, 15, 0, 0, 0, time.UTC)
	on := func(month time.Month, day int, kind workspace.CompletionKind) workspace.Completion {
		return workspace.Completion{Kind: kind, At: time.Date(2026, month, day, 10, 0, 0, 0, time.UTC)}
	}
	cases := []struct {
		name                string
		cs                  []workspace.Completion
		today, streak, best int
	}{
		{name: "today only", cs: []workspace.Completion{on(3, 10, "task"), on(3, 10, "lesson")}, today: 2, streak: 1, best: 1},
		// Nothing yet today keeps yesterday's streak alive until midnight.
		{name: "up to yesterday", cs: []workspace.Completion{on(3, 8, "task"), on(3, 9, "task")}, today: 0, streak: 2, best: 2},
		{name: "broken two days ago", cs: []workspace.Completion{on(3, 7, "task"), on(3, 8, "task")}, today: 0, streak: 0, best: 2},
		{name: "best is an older run", cs: []workspace.Completion{on(2, 27, "task"), on(2, 28, "task"), on(3, 1, "task"), on(3, 10, "task")}, today: 1, streak: 1, best: 3},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := workspace.Summarize(c.cs, now)
			if a.Today != c.today || a.Streak != c.streak || a.Best != c.best || a.Total != len(c.cs) {
				t.Errorf("today %d, streak %d, best %d, total %d; want %d, %d, %d, %d", a.Today, a.Streak, a.Best, a.Total, c.today, c.streak, c.best, len(c.cs))
			}
		})
	}
}
