package mcp

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/LukasKH/tutortop/internal/events"
	"github.com/LukasKH/tutortop/internal/sandbox"
	"github.com/LukasKH/tutortop/internal/text"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// The plan's tool for setting up a language the app doesn't ship.

var setToolchainTool = &mcpsdk.Tool{
	Name: "set_toolchain",
	Description: "Set up, or change, the sandbox for a language or tool the app doesn't ship (it ships " + text.List(sandbox.BuiltinLanguages()) + "), or for a built-in language with extra libraries under an id of its own. " +
		"The app builds the image (this can take minutes) and runs the example, whose tests must all pass; only then is the language saved. " +
		"If something fails, fix the toolchain using the report and call set_toolchain again. A language server that doesn't answer isn't a failure: the language is saved without it. " +
		"Changing a language affects its existing tasks, so keep the test command compatible. " +
		fmt.Sprintf("A check gets %d MB of memory and %d seconds for its tests. Raise memoryMb (up to %d) or timeoutSeconds (up to %d) only as far as the tools need, because the learner waits for every check. "+
			"A tool that crashes without a clear error has often run out of memory.",
			sandbox.DefaultMemoryMB, int(sandbox.DefaultTimeout.Seconds()), sandbox.MaxMemoryMB, int(sandbox.MaxTimeout.Seconds())),
}

type setToolchainInput struct {
	Toolchain toolchainInput   `json:"toolchain"`
	Example   toolchainExample `json:"example" jsonschema:"a tiny solution and test that must pass"`
}

type toolchainInput struct {
	Language       string        `json:"language" jsonschema:"lowercase id used in the curriculum, e.g. r; not a built-in"`
	Name           string        `json:"name" jsonschema:"shown to the learner, e.g. R"`
	EditorLanguage string        `json:"editorLanguage" jsonschema:"Monaco language id, e.g. r, rust, javascript, typescript, java, cpp, csharp, ruby, sql; plaintext if none fits"`
	Dockerfile     string        `json:"dockerfile" jsonschema:"for the sandbox image"`
	TestCommand    string        `json:"testCommand" jsonschema:"shell command run in /work, the task's files"`
	TestFiles      string        `json:"testFiles" jsonschema:"glob for test file base names, e.g. test-*.R"`
	LanguageServer []string      `json:"languageServer,omitempty" jsonschema:"optional argv of an LSP server over stdio, e.g. [\"rust-analyzer\"]"`
	ExtraFiles     sandbox.Files `json:"extraFiles,omitempty" jsonschema:"optional files added to every task, e.g. package.json"`
	MemoryMB       int           `json:"memoryMb,omitempty" jsonschema:"optional; see the tool's description"`
	TimeoutSeconds int           `json:"timeoutSeconds,omitempty" jsonschema:"optional; see the tool's description"`
}

func (in toolchainInput) spec() sandbox.ToolchainSpec {
	return sandbox.ToolchainSpec{
		Language:       in.Language,
		Name:           in.Name,
		EditorLanguage: in.EditorLanguage,
		Dockerfile:     in.Dockerfile,
		TestCommand:    in.TestCommand,
		TestFiles:      in.TestFiles,
		LanguageServer: in.LanguageServer,
		ExtraFiles:     in.ExtraFiles,
		MemoryMB:       in.MemoryMB,
		TimeoutSeconds: in.TimeoutSeconds,
	}
}

type toolchainExample struct {
	Solution sandbox.Files `json:"solution" jsonschema:"filename -> content"`
	Tests    sandbox.Files `json:"tests" jsonschema:"filename -> content, named to match testFiles"`
}

// setToolchain saves a language only once its example passes in the sandbox.
// The learner watches the check like a task's quality gate.
func (t *threadTools) setToolchain(ctx context.Context, req *mcpsdk.CallToolRequest, in setToolchainInput) (*mcpsdk.CallToolResult, any, error) {
	spec := in.Toolchain.spec()
	tc, err := spec.Toolchain()
	if err != nil {
		return nil, nil, err
	}
	if _, ok := sandbox.Builtin(tc.Language); ok {
		return nil, nil, fmt.Errorf("%s is built in; use it directly", tc.Language)
	}
	defer keepAlive(ctx, req, "setting up "+tc.Name+" sandbox")()
	finish := t.ui.StartCheck(t.w.ID, events.SandboxCheck{Kind: events.CheckToolchain, Thread: t.thread.String(), Title: tc.Name})
	report, err := t.checkToolchain(ctx, tc, in.Example)
	var lspErr error
	if err == nil && report == "" && len(tc.LanguageServer) > 0 {
		files := maps.Clone(in.Example.Solution)
		maps.Copy(files, in.Example.Tests)
		lspErr = t.runner.ProbeLanguageServer(ctx, tc, files)
	}
	finish(err == nil && report == "")
	if err != nil {
		return nil, nil, sandboxProblem(err)
	}
	if report != "" {
		return nil, nil, fixAndRetry(setToolchainTool, errors.New(report))
	}

	// The editor's language server is a nice-to-have: without one the
	// editor still highlights syntax, so it doesn't fail the setup.
	note := ""
	if lspErr != nil {
		spec.LanguageServer = nil
		note = " Its language server didn't work, so it's saved without one and the editor only highlights syntax: " + lspErr.Error() +
			". To add one, fix languageServer and call set_toolchain again."
	}
	if err := t.w.SaveToolchain(spec); err != nil {
		return nil, nil, err
	}
	events.Emit(events.WorkspaceChanged, events.Workspace{Workspace: t.w.ID})
	return textResult(fmt.Sprintf("%s is set up. Use language %q in the curriculum.%s", tc.Name, tc.Language, note)), nil, nil
}

// checkToolchain builds a new language's image and proves it works. It
// returns a report for the tutor when the setup is wrong, or an error when
// the sandbox itself is broken.
func (t *threadTools) checkToolchain(ctx context.Context, tc sandbox.Toolchain, ex toolchainExample) (string, error) {
	var problems []string
	if len(ex.Solution) == 0 || len(ex.Tests) == 0 {
		problems = append(problems, "the example needs a solution file and a test file")
	}
	for name := range ex.Tests {
		if !tc.IsTestFile(name) {
			problems = append(problems, fmt.Sprintf("example test %s doesn't match testFiles", name))
		}
	}
	for name := range ex.Solution {
		if tc.IsTestFile(name) {
			problems = append(problems, fmt.Sprintf("example solution %s matches testFiles", name))
		}
	}
	if len(problems) > 0 {
		return "Toolchain check FAILED.\n- " + strings.Join(problems, "\n- "), nil
	}
	if err := t.runner.Prepare(ctx, tc); err != nil {
		// Build errors are the tutor's to fix, not a broken sandbox.
		if t.runner.Available(ctx) != nil {
			return "", err
		}
		return "Toolchain check FAILED: the image didn't build.\n" + err.Error(), nil
	}
	res, err := t.runner.Run(ctx, sandbox.Job{Toolchain: tc, Solution: ex.Solution, Tests: ex.Tests})
	if err != nil {
		return "", err
	}
	if res.Status == sandbox.StatusPassed {
		return "", nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Toolchain check FAILED: the example's tests should all pass, but the run ended with status %q", res.Status)
	if res.Status == sandbox.StatusError {
		b.WriteString(" (no readable JUnit report at /tmp/junit.xml, or the code didn't build)")
	}
	for _, tr := range res.Tests {
		if !tr.Passed {
			fmt.Fprintf(&b, "\n- %s failed: %s", tr.Name, text.Tail(tr.Message, 400))
		}
	}
	fmt.Fprintf(&b, "\nOutput:\n%s", text.Tail(res.Output, 2000))
	// Running out of memory often looks like a tool crashing for no reason,
	// so remind the tutor of the limits it can raise.
	fmt.Fprintf(&b, "\nThe run had %d MB of memory and %d seconds for the tests (memoryMb, timeoutSeconds).", tc.MemoryMB, int(tc.Timeout.Seconds()))
	return b.String(), nil
}
