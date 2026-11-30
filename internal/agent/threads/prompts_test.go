package threads

import (
	"strings"
	"testing"

	"github.com/LukasKH/tutortop/internal/workspace"
)

// Every placeholder in the prompts is filled, for every kind of thread, and
// each thread's instructions list only the tools it gets.
func TestInstructionsFillEveryPlaceholder(t *testing.T) {
	w := newTestWorkspace(t)
	for _, tc := range []struct {
		thread workspace.Thread
		want   []string
	}{
		{workspace.PlanThread, []string{"`propose_curriculum`", "`set_toolchain`", "Go and Python"}},
		{workspace.TaskThread("0001-x"), []string{"`get_state` and `ask_user`", "`tasks/0001-x`"}},
		{workspace.LessonThread("0001-x"), []string{"`get_state` and `ask_user`", "`lessons/0001-x`"}},
		{workspace.WriterThread("go.x"), []string{"`create_lesson`", "`create_task`", "(`go.x`)"}},
	} {
		text := instructions(w, tc.thread)
		if i := strings.Index(text, "{{"); i >= 0 {
			t.Errorf("%s: unfilled placeholder at %q", tc.thread, text[i:min(len(text), i+20)])
		}
		for _, want := range tc.want {
			if !strings.Contains(text, want) {
				t.Errorf("%s: instructions don't contain %q", tc.thread, want)
			}
		}
	}
}

// Each role's instructions stay in its own thread, so the others don't pay
// for them in tokens on every turn or act on rules that aren't theirs.
func TestInstructionsKeepRolesApart(t *testing.T) {
	w := newTestWorkspace(t)
	plan := []string{"## Workspace files you maintain", "## Other languages", "`set_toolchain`", "`propose_curriculum`"}
	writer := []string{"## Writing lessons", "## Writing tasks", "### The quality gate", "### Language conventions"}
	hints := []string{"**Nudge**", "**Reveal**"}
	for thread, foreign := range map[workspace.Thread][][]string{
		workspace.PlanThread:             {writer, hints},
		workspace.WriterThread("go.x"):   {plan, hints},
		workspace.TaskThread("0001-x"):   {plan, writer},
		workspace.LessonThread("0001-x"): {plan, writer, hints},
	} {
		text := instructions(w, thread)
		for _, sections := range foreign {
			for _, s := range sections {
				if strings.Contains(text, s) {
					t.Errorf("%s: instructions contain %q from another role", thread, s)
				}
			}
		}
	}
}

// Per-item placeholders ({{id}}, {{title}}) stay at the end of the instructions
// so consecutive writers, lesson tutors and task tutors share the longest
// possible prompt-cache prefix.
func TestInstructionsShareStaticPrefix(t *testing.T) {
	w := newTestWorkspace(t)
	for _, pair := range [][2]workspace.Thread{
		{workspace.WriterThread("go.a"), workspace.WriterThread("go.b")},
		{workspace.LessonThread("0001-a"), workspace.LessonThread("0002-b")},
		{workspace.TaskThread("0001-a"), workspace.TaskThread("0002-b")},
	} {
		a, b := instructions(w, pair[0]), instructions(w, pair[1])
		shared := 0
		for shared < len(a) && shared < len(b) && a[shared] == b[shared] {
			shared++
		}
		if pct := 100 * shared / min(len(a), len(b)); pct < 95 {
			t.Errorf("%s and %s share only %d%% of their instructions prefix; keep per-item placeholders at the end", pair[0], pair[1], pct)
		}
	}
}
