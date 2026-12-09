// Package settings keeps the app-wide settings in settings.yaml, and serves
// the Settings screen (Service).
package settings

import (
	"cmp"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/LukasKH/tutortop/internal/agent"
	"github.com/LukasKH/tutortop/internal/atomicfile"
	"github.com/LukasKH/tutortop/internal/decode"
	"gopkg.in/yaml.v3"
)

// Prefs are the app-wide settings, kept in settings.yaml in the user's
// config folder. They apply to every workspace.
type Prefs struct {
	// Provider is the coding agent every thread runs on, tutors and writers
	// alike, an agent.Provider ID. It's "agent" in settings.yaml and to the
	// frontend, as the Settings screen calls it.
	Provider agent.ProviderID `yaml:"agent" json:"agent"`
	// Models holds the model and reasoning effort chosen for each agent, so
	// switching agents and back keeps both choices.
	Models map[string]ModelChoice `yaml:"models" json:"models"`
	// Agents holds each agent's setup: whether it's offered, and which CLI
	// to run. An agent missing here is on and found on PATH.
	Agents map[string]AgentSetup `yaml:"agents,omitempty" json:"agents"`
	// WorkspacesFolder holds the workspaces; "" means workspace.DefaultRoot.
	// The app reads it at startup.
	WorkspacesFolder string `yaml:"workspaces_folder,omitempty" json:"workspacesFolder,omitempty"`
	// Copilot shows GitHub Copilot's suggestions in the task editor, one line
	// at a time (internal/copilot). Off by default: it sends the file being
	// edited to GitHub.
	Copilot bool `yaml:"copilot,omitempty" json:"copilot"`
	// SyncMode controls GitHub workspace syncing: local only (""), selected
	// workspaces ("selected"), or all workspaces automatically ("all").
	SyncMode SyncMode `yaml:"sync_mode,omitempty" json:"syncMode,omitempty"`
}

// SyncMode controls whether and which workspaces sync to GitHub.
type SyncMode string

const (
	SyncOff      SyncMode = ""         // local only (default)
	SyncSelected SyncMode = "selected" // sync only workspaces the learner opts into
	SyncAll      SyncMode = "all"      // automatically sync every local and remote workspace
)

func (m SyncMode) valid() bool {
	switch m {
	case SyncOff, SyncSelected, SyncAll:
		return true
	}
	return false
}

// binary is the CLI to run for an agent: the path set up for it, or its name.
func (p Prefs) binary(provider agent.Provider) string {
	return cmp.Or(p.Agents[string(provider.ID)].Path, provider.Binary)
}

// clean checks p before it's saved, drops entries for unknown agents and
// cleans its paths.
func (p *Prefs) clean() error {
	if !knownProvider(p.Provider) {
		return fmt.Errorf("unknown agent %q", p.Provider)
	}
	if !p.SyncMode.valid() {
		return fmt.Errorf("unknown sync mode %q", p.SyncMode)
	}
	for id := range p.Models {
		if !knownProvider(agent.ProviderID(id)) {
			delete(p.Models, id)
		}
	}
	for id, a := range p.Agents {
		switch {
		case !knownProvider(agent.ProviderID(id)) || a == (AgentSetup{}):
			delete(p.Agents, id)
		case a.Off && agent.ProviderID(id) == p.Provider:
			return fmt.Errorf("the tutor's agent can't be turned off; choose another agent first")
		case a.Path != "" && !filepath.IsAbs(a.Path):
			return fmt.Errorf("the agent's CLI needs a full path, not %q", a.Path)
		case a.Path != "":
			a.Path = filepath.Clean(a.Path)
			p.Agents[id] = a
		}
	}
	if p.WorkspacesFolder == "" {
		return nil
	}
	if !filepath.IsAbs(p.WorkspacesFolder) {
		return fmt.Errorf("the workspaces folder needs a full path, not %q", p.WorkspacesFolder)
	}
	p.WorkspacesFolder = filepath.Clean(p.WorkspacesFolder)
	return nil
}

// ModelChoice is an agent's model and reasoning effort. Empty fields use the
// agent's own defaults.
type ModelChoice struct {
	Model  string `yaml:"model,omitempty" json:"model"`
	Effort string `yaml:"effort,omitempty" json:"effort"`
}

// AgentSetup is how one agent is set up.
type AgentSetup struct {
	// Off leaves the agent out of the tutor picker. The agent in use can't
	// be off.
	Off bool `yaml:"off,omitempty" json:"off"`
	// Path is the agent's CLI as a full path; "" finds agent.Provider.Binary
	// on PATH.
	Path string `yaml:"path,omitempty" json:"path"`
}

// Store keeps the Prefs in a settings.yaml file.
type Store struct {
	path             string
	mu               sync.Mutex // a load doesn't read a half-done save
	onSyncModeChange atomic.Pointer[func()]
}

// NewStore keeps the settings in the file at path, which needn't exist yet.
func NewStore(path string) *Store {
	return &Store{path: path}
}

// OnSyncModeChange registers a callback invoked when Save changes SyncMode.
func (s *Store) OnSyncModeChange(fn func()) {
	if fn == nil {
		s.onSyncModeChange.Store(nil)
		return
	}
	s.onSyncModeChange.Store(&fn)
}

// Load returns the saved settings, with an agent picked if none is saved
// (load).
func (s *Store) Load() Prefs {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, _ := os.ReadFile(s.path)
	return load(b)
}

// Save checks and stores the settings, creating a chosen workspaces folder.
func (s *Store) Save(p Prefs) error {
	if err := p.clean(); err != nil {
		return err
	}
	if p.WorkspacesFolder != "" {
		if err := os.MkdirAll(p.WorkspacesFolder, 0o755); err != nil {
			return fmt.Errorf("can't use %s for workspaces: %w", p.WorkspacesFolder, err)
		}
	}
	b, err := yaml.Marshal(p)
	if err != nil {
		return err
	}
	s.mu.Lock()
	prevBytes, _ := os.ReadFile(s.path) // missing file means default SyncOff
	prevMode := load(prevBytes).SyncMode
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		s.mu.Unlock()
		return err
	}
	err = atomicfile.Write(s.path, b)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if prevMode != p.SyncMode {
		if fn := s.onSyncModeChange.Load(); fn != nil {
			(*fn)()
		}
	}
	return nil
}

// load reads settings.yaml's content, which is empty if there's no file.
// Without a saved agent it picks the first one that's installed, or the
// first one listed if none is.
func load(b []byte) Prefs {
	s, _ := decode.YAML[Prefs](b)
	if s.Models == nil {
		s.Models = map[string]ModelChoice{}
	}
	if s.Agents == nil {
		s.Agents = map[string]AgentSetup{}
	}
	if !knownProvider(s.Provider) {
		s.Provider = installedProvider(s)
	}
	// The tutor's agent can't be off; clearing a stale flag from a hand-edited
	// file keeps later saves of unrelated settings from failing.
	if a := s.Agents[string(s.Provider)]; a.Off {
		a.Off = false
		if a == (AgentSetup{}) {
			delete(s.Agents, string(s.Provider))
		} else {
			s.Agents[string(s.Provider)] = a
		}
	}
	if !s.SyncMode.valid() {
		s.SyncMode = SyncOff
	}
	return s
}

// installedProvider is the first enabled agent whose CLI is installed, or
// the first one listed if none is.
func installedProvider(s Prefs) agent.ProviderID {
	for _, p := range agent.Providers() {
		if s.Agents[string(p.ID)].Off {
			continue
		}
		if _, err := exec.LookPath(s.binary(p)); err == nil {
			return p.ID
		}
	}
	return agent.Providers()[0].ID
}

func knownProvider(id agent.ProviderID) bool {
	_, ok := agent.Lookup(id)
	return ok
}
