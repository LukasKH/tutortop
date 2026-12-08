// Package app wires the app together and serves the workspaces, tasks and
// lessons to the frontend. Each area of the frontend's API is a Wails
// service: WorkspaceService, TaskService and LessonService here, the chats'
// threads.ChatService, the Settings screen's settings.Service and the
// editor's editor.Service and copilot.Service.
package app

import (
	"cmp"
	"log"
	"os"
	"path/filepath"

	"github.com/LukasKH/tutortop/internal/agent/threads"
	"github.com/LukasKH/tutortop/internal/copilot"
	"github.com/LukasKH/tutortop/internal/editor"
	"github.com/LukasKH/tutortop/internal/events"
	"github.com/LukasKH/tutortop/internal/github"
	"github.com/LukasKH/tutortop/internal/mcp"
	"github.com/LukasKH/tutortop/internal/sandbox"
	"github.com/LukasKH/tutortop/internal/settings"
	"github.com/LukasKH/tutortop/internal/workspace"
	"github.com/adrg/xdg"
)

// SandboxChanged tells that Docker Desktop started booting or finished doing so.
const SandboxChanged events.Name[SandboxEvent] = "sandbox:changed"

// SandboxEvent is the payload of SandboxChanged.
type SandboxEvent struct{}

// Services are the app's Wails services, one per area. main.go registers
// each; their exported methods are the frontend's API.
type Services struct {
	Settings   *settings.Service
	Workspaces *WorkspaceService
	Tasks      *TaskService
	Lessons    *LessonService
	Chat       *threads.ChatService
	Editor     *editor.Service
	Copilot    *copilot.Service
	GitHub     *github.Service

	sync *github.Syncer // GitHub's background sync, which Start starts
}

// New builds the services on the user's workspaces and settings, with
// thread agents on the agent CLIs installed on the computer.
func New(browser copilot.Browser) (*Services, error) {
	configDir := filepath.Join(xdg.ConfigHome, "tutortop")
	settingsStore := settings.NewStore(filepath.Join(configDir, "settings.yaml"))
	// The workspaces folder: TUTORTOP_HOME, else the one chosen in the
	// settings, else ~/Tutortop. It's fixed for the run: running agents open
	// their workspace by id.
	store := workspace.NewStore(cmp.Or(os.Getenv("TUTORTOP_HOME"), settingsStore.Load().WorkspacesFolder, workspace.DefaultRoot()))
	if err := store.MigratePrivate(); err != nil {
		log.Printf("migrating legacy private workspace files: %v", err)
	}
	runner := sandbox.New()
	runner.OnStartingChange(func() {
		events.Emit(SandboxChanged, SandboxEvent{})
	})
	tools, err := mcp.Start(runner, mcp.NewLinkChecker(nil))
	if err != nil {
		return nil, err
	}
	agents := threads.NewAgents(settingsStore, tools, threads.InstalledCLI{})
	return newServices(store, settingsStore, configDir, runner, agents, browser), nil
}

// Start runs the background work the app starts with: building the unfinished
// workspaces' sandbox images ahead, removing unused ones, and starting GitHub
// workspace sync.
func (s *Services) Start() {
	s.Workspaces.warmUp()
	s.sync.Start()
}

// newServices builds the pieces several services share once, and the
// services on them: the workspaces in store, the settings, the sandbox
// runner and the thread agents. Tests pass agents on a fake CLI.
func newServices(store *workspace.Store, settingsStore *settings.Store, configDir string, runner *sandbox.Runner, agents *threads.Agents, browser copilot.Browser) *Services {
	writers := threads.NewWriters(agents)
	servers := editor.NewServers()
	sync := github.NewSyncer(store, settingsStore, configDir, browser, agents)
	store.OnChange(sync.HandleWorkspaceChange)
	agents.OnIdle(sync.NotifyIdle)
	settingsStore.OnSyncModeChange(sync.NotifySettingsChanged)
	return &Services{
		Settings:   settings.NewService(settingsStore, runner, store.Root),
		Workspaces: newWorkspaceService(store, settingsStore, runner, agents, writers, servers),
		Tasks:      newTaskService(store, runner, agents, writers),
		Lessons:    newLessonService(store, agents, writers),
		Chat:       threads.NewChatService(store, agents),
		Editor:     editor.NewService(store, runner, servers),
		Copilot:    copilot.NewService(filepath.Join(xdg.DataHome, "tutortop", "copilot"), browser),
		GitHub:     github.NewService(sync),
		sync:       sync,
	}
}
