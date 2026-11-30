package workspace

import (
	"fmt"
	"strings"
)

// Statement is an exercise's problem statement in a guided-assignment shape:
// real-world context and what's already in the starter file first, then a
// step-by-step assignment telling the learner what to build, realistic usage
// examples, and optional notes and background.
type Statement struct {
	Context    string    `json:"context" jsonschema:"2-3 sentences"`
	Task       string    `json:"task" jsonschema:"1-2 sentences"`
	Signature  string    `json:"signature,omitempty" jsonschema:"optional declaration(s), no code fence"`
	Steps      []string  `json:"steps" jsonschema:"1-5 steps"`
	Examples   []Example `json:"examples" jsonschema:"2-3 examples"`
	Notes      []string  `json:"notes,omitempty" jsonschema:"optional"`
	Background string    `json:"background,omitempty" jsonschema:"optional markdown with a code block"`
}

// Markdown renders the statement as the task's README.md.
func (s Statement) Markdown(title, language string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n%s\n\n## Assignment\n\n%s\n", title, strings.TrimSpace(s.Context), strings.TrimSpace(s.Task))
	if sig := strings.TrimSpace(s.Signature); sig != "" {
		fmt.Fprintf(&b, "\n```%s\n%s\n```\n", language, sig)
	}
	b.WriteString("\n")
	for i, step := range s.Steps {
		if len(s.Steps) == 1 {
			fmt.Fprintf(&b, "- %s\n", indentStep(step))
		} else {
			fmt.Fprintf(&b, "%d. %s\n", i+1, indentStep(step))
		}
	}
	b.WriteString("\n## Examples\n")
	for _, e := range s.Examples {
		if label := oneLine(e.Title); label != "" {
			fmt.Fprintf(&b, "\n**%s**\n", label)
		}
		fmt.Fprintf(&b, "\n```%s\n%s\n```\n", language, strings.TrimSpace(e.Code))
		if x := strings.TrimSpace(e.Explanation); x != "" {
			fmt.Fprintf(&b, "\n%s\n", x)
		}
	}
	if len(s.Notes) > 0 {
		b.WriteString("\n## Notes\n\n")
		for _, n := range s.Notes {
			fmt.Fprintf(&b, "- %s\n", strings.TrimSpace(n))
		}
	}
	if bg := strings.TrimSpace(s.Background); bg != "" {
		fmt.Fprintf(&b, "\n## Background\n\n%s\n", bg)
	}
	return b.String()
}

func (s Statement) check(p *problems) {
	if strings.TrimSpace(s.Context) == "" {
		p.addf("statement.context is required: explain the scenario and what's already in the starter file")
	}
	if strings.TrimSpace(s.Task) == "" {
		p.addf("statement.task is required: say what the learner will build, e.g. 'Complete NewNote in note.go...'")
	}
	if len(s.Steps) == 0 {
		p.addf("statement.steps needs at least one actionable instruction")
	}
	if len(s.Examples) < 2 {
		p.addf("statement.examples needs at least 2 examples")
	}
	for i, e := range s.Examples {
		if strings.TrimSpace(e.Code) == "" {
			p.addf("statement.examples[%d] needs a code snippet showing how it's used and what it returns", i)
		}
	}
	if b := strings.TrimSpace(s.Background); b != "" && !strings.Contains(b, "```") {
		p.addf("statement.background must show the technique with a worked example in a code block, on a different problem than the task")
	}
}

type Example struct {
	Title       string `json:"title,omitempty" jsonschema:"optional short label"`
	Code        string `json:"code" jsonschema:"a caller's code with results as comments, no code fence"`
	Explanation string `json:"explanation,omitempty" jsonschema:"optional"`
}

// indentStep indents continuation lines so multi-line steps (such as sub-bullets)
// stay inside their list item in Markdown.
func indentStep(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := 1; i < len(lines); i++ {
		if lines[i] != "" {
			lines[i] = "   " + lines[i]
		}
	}
	return strings.Join(lines, "\n")
}

// oneLine joins lines with a space so labels stay on a single line.
func oneLine(s string) string {
	return strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
}
