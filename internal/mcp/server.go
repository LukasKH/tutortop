// Package mcp serves the tools agents change the app's state through, one MCP
// server per thread. It knows the workspaces and the sandbox, not the agents
// that call it: a thread's agent hands it a UI to show its sandbox checks and
// questions.
//
// tools (tools.go) lists which kind of thread gets which tool. Each area's
// tools live in their own file; docs/architecture.md ("MCP tools") has the
// steps for adding one.
package mcp

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/LukasKH/tutortop/internal/sandbox"
	"github.com/LukasKH/tutortop/internal/workspace"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// SandboxCheck is a check in the sandbox that an agent waits for and the
// learner watches: a writer's new task in the quality gate, or a language a
// chat sets up with set_toolchain. app.WorkspaceSnapshot.Checks keeps
// writers' latest ones.
type SandboxCheck struct {
	Kind CheckKind `json:"kind"`
	// Thread is the thread whose agent waits for it: an objective's writer
	// for a task, the chat that called set_toolchain for a toolchain.
	Thread string `json:"thread"`
	// Objective is, for a task, the objective whose writer checks it.
	Objective string `json:"objective,omitempty"`
	Title     string `json:"title"`
	Running   bool   `json:"running"`
	Passed    bool   `json:"passed"`
}

// CheckKind is what a SandboxCheck checks.
type CheckKind string

const (
	CheckTask      CheckKind = "task"      // a writer's new task, in the quality gate
	CheckToolchain CheckKind = "toolchain" // a language a chat sets up with set_toolchain
)

// UI shows the learner what a thread's tools start, in order with what its
// agent does: the thread's agent implements it.
type UI interface {
	// StartCheck reports a sandbox check as running and returns a
	// FinishCheck that reports it finished.
	StartCheck(wsID string, c SandboxCheck) FinishCheck
	// SetQuestions saves the form a thread asks the learner, or clears it
	// (nil), and shows it.
	SetQuestions(w *workspace.Workspace, q *workspace.Questions) error
}

// FinishCheck finishes a running sandbox check.
type FinishCheck func(passed bool)

// Pass reports that the check passed.
func (finish FinishCheck) Pass() { finish(true) }

// Fail reports that the check failed.
func (finish FinishCheck) Fail() { finish(false) }

// Name is the name agents know Tutortop's MCP server by.
const Name = "tutortop"

// Server serves one MCP server per thread, chats and writers alike, on
// localhost. Each gets a random token in its URL, so an agent can only reach
// its own workspace, and tools like ask_user know which thread called them.
type Server struct {
	runner  *sandbox.Runner // sandbox checks: toolchains and the quality gate
	links   *LinkChecker    // the references a plan or lesson cites
	baseURL string

	mu      sync.Mutex
	servers map[string]*mcpsdk.Server // token -> server
	tokens  map[threadKey]tokenEntry
}

type tokenEntry struct {
	token string
	gen   uint64 // writer generation when created; 0 for chats
}

// Start serves the threads' tools on a free port on localhost. They run
// sandbox checks on runner and check the links agents cite with links.
func Start(runner *sandbox.Runner, links *LinkChecker) (*Server, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &Server{
		runner:  runner,
		links:   links,
		baseURL: "http://" + ln.Addr().String(),
		servers: map[string]*mcpsdk.Server{},
		tokens:  map[threadKey]tokenEntry{},
	}
	handler := mcpsdk.NewStreamableHTTPHandler(func(r *http.Request) *mcpsdk.Server {
		token := strings.TrimPrefix(r.URL.Path, "/mcp/")
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.servers[token] // nil -> 400
	}, nil)
	go func() {
		// Serve returns only if the listener fails. The agents then lose their tools.
		slog.Error("MCP server stopped", "err", http.Serve(ln, handler))
	}()
	return s, nil
}

// URL returns the MCP endpoint for one thread, creating its server on first
// use (or replacing a cached writer server whose generation is stale). ui
// shows the thread's sandbox checks and questions; it's the thread's agent,
// which needs this URL to start.
func (s *Server) URL(w *workspace.Workspace, thread workspace.Thread, ui UI) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var wantGen uint64
	if thread.Kind == workspace.WriterKind {
		wantGen = w.WriterGen()
	}
	key := threadKey{w.ID, thread.String()}
	cur, ok := s.tokens[key]
	if !ok || (thread.Kind == workspace.WriterKind && cur.gen < wantGen) {
		if ok {
			delete(s.servers, cur.token)
		}
		cur = tokenEntry{token: rand.Text(), gen: wantGen}
		s.tokens[key] = cur
		s.servers[cur.token] = s.newServer(w, thread, wantGen, ui)
	}
	return s.baseURL + "/mcp/" + cur.token
}

// Forget drops the MCP servers of a deleted workspace.
func (s *Server) Forget(wsID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, cur := range s.tokens {
		if key.ws == wsID {
			delete(s.tokens, key)
			delete(s.servers, cur.token)
		}
	}
}

// ForgetWriters drops the MCP servers of a workspace's writers, so stopped
// writers can no longer reach MCP tools and replacement writers get fresh
// servers stamped with the new writer generation.
func (s *Server) ForgetWriters(wsID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, cur := range s.tokens {
		t, err := workspace.ParseThread(key.name)
		if key.ws == wsID && err == nil && t.Kind == workspace.WriterKind {
			delete(s.tokens, key)
			delete(s.servers, cur.token)
		}
	}
}

// newServer builds one thread's server with the tools of its kind.
func (s *Server) newServer(w *workspace.Workspace, thread workspace.Thread, writerGen uint64, ui UI) *mcpsdk.Server {
	t := &threadTools{w: w, thread: thread, writerGen: writerGen, ui: ui, runner: s.runner, links: s.links}
	srv := mcpsdk.NewServer(&mcpsdk.Implementation{Name: Name, Version: "0.2.14"}, nil) // x-release-please-version
	for _, tool := range toolsFor(thread.Kind) {
		tool.add(srv, t)
	}
	return srv
}

// threadKey names one thread of one workspace by the thread's name.
type threadKey struct{ ws, name string }

// threadTools handles the tool calls of one thread.
//
// A handler that returns an error doesn't fail the call: the SDK sends the
// error's text back as an error result, which the agent reads and acts on. So
// errors here are written for the agent, and say what to do next.
type threadTools struct {
	w         *workspace.Workspace
	thread    workspace.Thread
	writerGen uint64 // captured when a writer's MCP server is created; 0 for chats
	ui        UI     // shows the thread's sandbox checks and questions
	runner    *sandbox.Runner
	links     *LinkChecker
}

// ownObjective refuses a writer's work on another objective, which has its
// own writer.
func (t *threadTools) ownObjective(id string) error {
	if id != t.thread.ID {
		return fmt.Errorf("you write for the objective %q only, not %q", t.thread.ID, id)
	}
	return nil
}

// textResult is a tool's reply to the agent.
func textResult(msg string) *mcpsdk.CallToolResult {
	return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: msg}}}
}

// fixAndRetry sends the agent back the problems with its call to tool.
func fixAndRetry(tool *mcpsdk.Tool, problems error) error {
	return fmt.Errorf("%w\nFix these and call %s again", problems, tool.Name)
}

// sandboxProblem reports a sandbox that doesn't work, which the agent can't fix.
func sandboxProblem(err error) error {
	return fmt.Errorf("sandbox problem (not your fault; tell the learner in plain words, without naming internal tools or files): %w", err)
}

// progressInterval is how often a slow tool call notifies its MCP client that
// it is still working, so clients with an idle timeout don't abort a slow
// image build or quality gate. Overridden in tests.
var progressInterval = 15 * time.Second

// keepAlive sends periodic MCP progress notifications while a slow tool call
// runs, when the client provided a progressToken. Call the returned function
// before returning from the tool handler.
func keepAlive(ctx context.Context, req *mcpsdk.CallToolRequest, message string) func() {
	if req == nil || req.Session == nil {
		return func() {}
	}
	token := req.Params.GetProgressToken()
	if token == nil {
		return func() {}
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(progressInterval)
		defer tick.Stop()
		for n := 1.0; ; n++ {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-tick.C:
				// Best-effort heartbeat; the tool call itself reports real errors.
				_ = req.Session.NotifyProgress(ctx, &mcpsdk.ProgressNotificationParams{
					ProgressToken: token,
					Progress:      n,
					Message:       message,
				})
			}
		}
	}()
	return func() {
		close(stop)
		<-done
	}
}
