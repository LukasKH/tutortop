// Package workspace stores one learning topic as plain files on disk.
//
// Layout (public, in ~/Tutortop/<id>):
//
//	MISSION.md, NOTES.md, GLOSSARY.md, RESOURCES.md, learning-records/   written by the agent
//	curriculum.yaml                                                         the approved plan
//	lessons/0001-slug/{lesson.yaml,README.md}                               lessons, the theory before a task
//	tasks/0001-slug/{task.yaml,README.md,starter/,tests/,work/}             tasks; work/ is the learner's code
//	.tutortop/{workspace.json,attempts.jsonl,proposal.yaml,questions.json}  app state
//	.tutortop/local.json                                                    machine-local agent provider and resume ids (gitignored)
//	.tutortop/toolchains/<language>.yaml                                    languages the tutor set up (beyond the built-in ones)
//	.tutortop/chat/<thread>.jsonl                                           one chat per thread, by its name (Thread)
//	.tutortop/chat/<thread>/                                                pictures the learner attached in it
//	.tutortop/private/                                                      app-managed hidden tests, test names, lesson quizzes and last_run.json
//
// Progress is never stored. The app alone appends to attempts.jsonl
// (attempts.go), and progress and activity are derived from it, so nothing
// the agent writes can change them.
package workspace

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LukasKH/tutortop/internal/atomicfile"
	"github.com/adrg/xdg"
)

// ChangeKind classifies a workspace change reported through Store.OnChange.
type ChangeKind int

const (
	ChangeCommitted ChangeKind = iota // a milestone commit or progress record
	ChangeEdited                      // an in-progress edit (work file save/reset, run, hint)
	ChangeDeleted                     // workspace is about to be deleted locally
)

const (
	// localGitignore keeps machine-local agent sessions out of git.
	localGitignore = "local.json"
	// privateGitignore keeps per-run check output out of git so it doesn't
	// churn history or conflict when syncing across machines.
	privateGitignore = "tasks/*/last_run.json"
	// gitAttributes lets git merge append-only progress logs from two machines
	// without conflict markers.
	gitAttributes = ".tutortop/attempts.jsonl merge=union"
)

type Store struct {
	Root string // workspaces folder, ~/Tutortop
	// LegacyPrivateRoot is the pre-consolidation ~/.local/share/tutortop/private
	// folder, migrated into each workspace's .tutortop/private/ at startup.
	LegacyPrivateRoot string

	locks    sync.Map // workspace id -> *wsState, shared by every Open of that id
	onChange atomic.Pointer[func(wsID string, kind ChangeKind)]
}

type wsState struct {
	syncMu sync.Mutex // serializes remote git syncs (fetch/push) without blocking local saves
	mu     sync.Mutex
	gen    uint64 // writer generation; incremented on ClearUnsolved to reject saves from stopped writers
}

// NewStore keeps workspaces in root and records the legacy private folder so
// MigratePrivate can move existing workspaces' files into them on startup.
func NewStore(root string) *Store {
	return &Store{Root: root, LegacyPrivateRoot: filepath.Join(xdg.DataHome, "tutortop", "private")}
}

// OnChange registers a callback fired when a workspace commits a milestone,
// saves in-progress edits, or is about to be deleted locally.
func (s *Store) OnChange(fn func(wsID string, kind ChangeKind)) {
	if fn == nil {
		s.onChange.Store(nil)
		return
	}
	s.onChange.Store(&fn)
}

// DefaultRoot is ~/Tutortop, the workspaces folder unless the learner picks another.
func DefaultRoot() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Tutortop")
}

func (s *Store) List() ([]Summary, error) {
	entries, err := os.ReadDir(s.Root)
	if errors.Is(err, os.ErrNotExist) {
		return []Summary{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := []Summary{}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") || !ValidName(e.Name()) {
			continue
		}
		w, err := s.Open(e.Name())
		if errors.Is(err, os.ErrNotExist) {
			continue // no workspace.json: not a workspace
		}
		if err != nil {
			// Listed with the reason, so a workspace that fails to open, such
			// as one whose migration failed, doesn't vanish from Home unexplained.
			out = append(out, Summary{ID: e.Name(), Title: e.Name(), Problem: err.Error()})
			continue
		}
		out = append(out, Summary{ID: w.ID, Title: w.Meta.Title, Icon: w.Meta.Icon, Progress: w.Progress(), Next: w.nextTask()})
	}
	return out, nil
}

// Create makes a new workspace. The caller checks the provider is known.
func (s *Store) Create(title, provider string) (*Workspace, error) {
	base := slugify(title)
	id := base
	for i := 2; ; i++ {
		_, errDir := os.Stat(filepath.Join(s.Root, id))
		legacyFree := true
		if s.LegacyPrivateRoot != "" {
			// Avoid taking an id whose unmigrated private files still live
			// in the legacy folder for another workspaces root.
			_, errLegacy := os.Stat(filepath.Join(s.LegacyPrivateRoot, id))
			legacyFree = errors.Is(errLegacy, os.ErrNotExist)
		}
		if errors.Is(errDir, os.ErrNotExist) && legacyFree {
			break
		}
		id = fmt.Sprintf("%s-%d", base, i)
	}
	w := s.workspace(id)
	if err := os.MkdirAll(filepath.Join(w.Dir, ".tutortop"), 0o755); err != nil {
		return nil, err
	}
	w.Meta = Meta{Title: title, CreatedAt: time.Now()}
	if err := w.saveMeta(); err != nil {
		return nil, err
	}
	if err := w.saveLocal(localState{Provider: provider}); err != nil {
		return nil, err
	}
	_ = ensureLines(filepath.Join(w.Dir, ".gitignore"), ".tutortop/chat/") // best effort; workspace works without git
	_ = w.ensureGitAttributes()                                            // best effort; workspace works without git
	w.git("init", "-q")
	w.Commit("Create workspace")
	return w, nil
}

// ErrNeedsMigration is returned when a workspace's legacy private files have
// not yet been moved into .tutortop/private/.
var ErrNeedsMigration = errors.New("workspace private files could not be migrated; restart Tutortop after freeing space or fixing permissions")

func (s *Store) Open(id string) (*Workspace, error) {
	w, err := s.open(id)
	if err != nil {
		return nil, err
	}
	if v := w.Meta.Version; v > FormatVersion {
		return nil, fmt.Errorf("workspace %s was saved by a newer version of Tutortop (format %d; this one reads up to %d). Update Tutortop to open it", id, v, FormatVersion)
	}
	if s.needsMigration(w) {
		return nil, fmt.Errorf("workspace %s: %w", id, ErrNeedsMigration)
	}
	return w, nil
}

// Delete removes a workspace for good: its folder, with the learner's code,
// notes, learning records and app-managed task files.
func (s *Store) Delete(id string) error {
	w, err := s.open(id)
	if err != nil {
		return fmt.Errorf("workspace %s not found", id)
	}
	// Notify listeners (such as GitHub sync) before acquiring locks and removing
	// files so they can read origin metadata and cancel pending timers cleanly.
	s.notify(id, ChangeDeleted)
	w.state.syncMu.Lock()
	defer w.state.syncMu.Unlock()
	w.mu.Lock()
	defer w.mu.Unlock()
	err = os.RemoveAll(w.Dir)
	if s.LegacyPrivateRoot != "" {
		err = errors.Join(err, os.RemoveAll(filepath.Join(s.LegacyPrivateRoot, id)))
	}
	return err
}

func (s *Store) notify(wsID string, kind ChangeKind) {
	if fn := s.onChange.Load(); fn != nil {
		(*fn)(wsID, kind)
	}
}

func (s *Store) open(id string) (*Workspace, error) {
	if !ValidName(id) {
		return nil, fmt.Errorf("invalid workspace id %q", id)
	}
	w := s.workspace(id)
	var err error
	if w.Meta, err = readJSON[Meta](w.path(".tutortop", "workspace.json")); err != nil {
		return nil, err
	}
	return w, nil
}

// needsMigration reports whether w has no .tutortop/private/ yet and its
// legacy folder still exists or cannot be checked (for example, permission
// denied).
func (s *Store) needsMigration(w *Workspace) bool {
	if s.LegacyPrivateRoot == "" {
		return false
	}
	if _, err := os.Stat(w.private()); err == nil {
		return false
	}
	_, err := os.Stat(filepath.Join(s.LegacyPrivateRoot, w.ID))
	return !errors.Is(err, os.ErrNotExist)
}

func (s *Store) workspace(id string) *Workspace {
	v, _ := s.locks.LoadOrStore(id, &wsState{gen: 1})
	st := v.(*wsState)
	return &Workspace{ID: id, Dir: filepath.Join(s.Root, id), mu: &st.mu, state: st, store: s}
}

type Summary struct {
	ID       string   `json:"id"`
	Title    string   `json:"title"`
	Icon     string   `json:"icon"`
	Progress Progress `json:"progress"`
	Next     string   `json:"next"` // what's next in plan order (task, lesson or objective title), "" if none
	// Problem says why the workspace can't be opened; then only ID and Title
	// (its folder's name) are set.
	Problem string `json:"problem,omitempty"`
}

// FormatVersion is the version of the workspace's files this build reads and
// writes. Raise it when a change to them would confuse an older build: with
// GitHub sync, two computers can run different versions on the same files,
// and Open refuses a workspace whose version is newer.
const FormatVersion = 1

type Meta struct {
	// Version is the format of the workspace's files (FormatVersion); 0, from
	// before it was kept, means 1.
	Version int    `json:"version"`
	Title   string `json:"title"`
	// Icon names the workspace's picture, one of Icons; "" until one is picked.
	Icon string `json:"icon,omitempty"`
	// NextLesson and NextTask are monotonic counters so deleted lessons or
	// tasks never have their IDs reused (avoiding stale quiz answers, hints
	// and chat history).
	NextLesson int       `json:"nextLesson,omitempty"`
	NextTask   int       `json:"nextTask,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
}

// localState holds machine-local agent session ids in .tutortop/local.json.
// Keeping them out of git lets workspaces sync across laptops without resume
// failures or merge conflicts on workspace.json.
type localState struct {
	Provider  string            `json:"provider,omitempty"`
	ResumeIDs map[string]string `json:"sessions,omitempty"`
}

type Workspace struct {
	ID   string
	Dir  string
	Meta Meta

	// mu serialises changes that read-then-write (task numbering, plan
	// revisions) and git commits. It's shared by every Workspace value with
	// the same id, since Store.Open returns a fresh value each time.
	mu    *sync.Mutex
	state *wsState
	store *Store
}

// ErrStaleWriter is returned when a writer stopped during regeneration tries
// to publish a lesson or task from before the learner's updated feedback.
var ErrStaleWriter = errors.New("this writer was replaced after feedback; stop without saving")

// WriterGen returns the workspace's current writer generation. Writers capture
// it when started and pass it to SaveLessonForGen / SaveTaskForGen so saves
// from stopped writers are rejected under the workspace lock.
func (w *Workspace) WriterGen() uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state.gen
}

// UseProvider switches the workspace to another agent. Resume ids belong to
// one agent, so switching forgets them: threads start fresh conversations,
// and the tutor catches up from the workspace files, as it does for new
// tasks. It returns the resume ids by thread.
func (w *Workspace) UseProvider(provider string) (map[string]string, error) {
	var ids map[string]string
	err := w.updateLocal(func(ls *localState) bool {
		switched := ls.Provider != provider
		if switched {
			ls.Provider, ls.ResumeIDs = provider, nil
		}
		ids = maps.Clone(ls.ResumeIDs)
		return switched
	})
	return ids, err
}

// SetResumeID records the id a thread's conversation resumes from. An id
// from an agent the workspace has since switched away from is dropped.
func (w *Workspace) SetResumeID(provider string, t Thread, id string) error {
	thread := t.String()
	return w.updateLocal(func(ls *localState) bool {
		if ls.Provider != provider || ls.ResumeIDs[thread] == id {
			return false
		}
		if ls.ResumeIDs == nil {
			ls.ResumeIDs = map[string]string{}
		}
		ls.ResumeIDs[thread] = id
		return true
	})
}

// ReadDoc returns a top-level markdown file like MISSION.md, or "" if missing.
func (w *Workspace) ReadDoc(name string) string {
	b, _ := os.ReadFile(w.path(filepath.Base(name)))
	return string(b)
}

// SaveMission stores the learner's own edit of their mission. The curriculum
// isn't edited by hand: the tutor proposes changes to it, which the learner
// reviews. It reports whether the mission changed.
func (w *Workspace) SaveMission(mission string) (bool, error) {
	return w.saveDoc("MISSION.md", mission, "Edit mission by hand")
}

// SaveNotes stores the learner's own edit of NOTES.md, how they like to
// learn. It reports whether the notes changed.
func (w *Workspace) SaveNotes(notes string) (bool, error) {
	return w.saveDoc("NOTES.md", notes, "Edit notes by hand")
}

// PriorKnowledge is what the mission's "You already know" section names,
// such as "Python", or "" if it has none.
func (w *Workspace) PriorKnowledge() string {
	var known []string
	in := false
	for line := range strings.Lines(w.ReadDoc("MISSION.md")) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") {
			in = strings.EqualFold(strings.TrimSpace(strings.TrimLeft(line, "#")), "You already know")
			continue
		}
		if in && line != "" {
			known = append(known, strings.TrimSpace(strings.TrimLeft(line, "-* ")))
		}
	}
	return strings.TrimSuffix(strings.Join(known, " "), ".")
}

// Commit snapshots the workspace so every change to the plan has history.
func (w *Workspace) Commit(msg string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.commit(msg)
}

// ensureSyncFilesLocked writes the gitignore and gitattributes rules needed
// for clean cross-machine sync, and moves any legacy sessions out of tracked
// workspace.json into gitignored .tutortop/local.json. Call with w.mu held.
func (w *Workspace) ensureSyncFilesLocked() error {
	if err := w.ensureLocalGitignore(); err != nil {
		return err
	}
	if err := w.ensurePrivateGitignore(); err != nil {
		return err
	}
	if err := w.ensureGitAttributes(); err != nil {
		return err
	}
	return w.migrateLegacyLocal()
}

// path is a file in the public workspace.
func (w *Workspace) path(parts ...string) string {
	return filepath.Join(append([]string{w.Dir}, parts...)...)
}

// private is an app-managed file under .tutortop/private/ inside the workspace.
func (w *Workspace) private(parts ...string) string {
	return w.path(append([]string{".tutortop", "private"}, parts...)...)
}

func (w *Workspace) ensureLocalGitignore() error {
	return ensureLines(w.path(".tutortop", ".gitignore"), localGitignore)
}

// ensurePrivateGitignore writes .tutortop/private/.gitignore atomically
// whenever the private directory exists. Caller holds w.mu.
func (w *Workspace) ensurePrivateGitignore() error {
	if _, err := os.Stat(w.private()); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return ensureLines(w.private(".gitignore"), privateGitignore)
}

func (w *Workspace) ensureGitAttributes() error {
	return ensureLines(w.path(".gitattributes"), gitAttributes)
}

// ensureLines checks that every required line is present in path (tolerating
// Windows CRLF endings and preserving extra user lines), appending any missing
// lines atomically.
func ensureLines(path string, required ...string) error {
	existing, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	normalized := strings.ReplaceAll(string(existing), "\r\n", "\n")
	present := map[string]bool{}
	for line := range strings.Lines(normalized) {
		present[strings.TrimSpace(line)] = true
	}
	var missing []string
	for _, want := range required {
		if !present[want] {
			missing = append(missing, want)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	var b strings.Builder
	b.WriteString(normalized)
	if len(normalized) > 0 && !strings.HasSuffix(normalized, "\n") {
		b.WriteByte('\n')
	}
	for _, line := range missing {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return atomicfile.Write(path, []byte(b.String()))
}

// loadLocal reads machine-local provider and resume ids from .tutortop/local.json,
// falling back to legacy fields in workspace.json for older workspaces. Caller
// holds w.mu.
func (w *Workspace) loadLocal() localState {
	ls, err := readJSON[localState](w.path(".tutortop", "local.json"))
	if err == nil {
		return ls
	}
	if !errors.Is(err, os.ErrNotExist) {
		return localState{}
	}
	legacy, err := readJSON[localState](w.path(".tutortop", "workspace.json"))
	if err != nil {
		return localState{} // missing or unreadable workspace.json leaves local state empty
	}
	return legacy
}

func (w *Workspace) saveLocal(ls localState) error {
	if err := w.ensureLocalGitignore(); err != nil {
		return err
	}
	return writeJSON(w.path(".tutortop", "local.json"), ls)
}

func (w *Workspace) updateLocal(change func(ls *localState) bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	ls := w.loadLocal()
	if !change(&ls) {
		return nil
	}
	return w.saveLocal(ls)
}

// preserveLegacyLocal copies provider/sessions from an older workspace.json
// into .tutortop/local.json if local.json does not exist yet. Caller holds w.mu.
func (w *Workspace) preserveLegacyLocal() (hadLegacy bool, err error) {
	legacy, err := readJSON[localState](w.path(".tutortop", "workspace.json"))
	if err != nil || (legacy.Provider == "" && len(legacy.ResumeIDs) == 0) {
		return false, nil
	}
	if _, err := os.Stat(w.path(".tutortop", "local.json")); errors.Is(err, os.ErrNotExist) {
		if err := w.saveLocal(legacy); err != nil {
			return true, err
		}
	}
	return true, nil
}

// migrateLegacyLocal moves provider/sessions from an older workspace.json into
// .tutortop/local.json and rewrites workspace.json without them. Caller holds w.mu.
func (w *Workspace) migrateLegacyLocal() error {
	hadLegacy, err := w.preserveLegacyLocal()
	if err != nil || !hadLegacy {
		return err
	}
	meta, err := readJSON[Meta](w.path(".tutortop", "workspace.json"))
	if err != nil {
		return err
	}
	w.Meta = meta
	w.Meta.Version = FormatVersion
	return writeJSON(w.path(".tutortop", "workspace.json"), w.Meta)
}

func (w *Workspace) saveMeta() error {
	if _, err := w.preserveLegacyLocal(); err != nil {
		return err
	}
	w.Meta.Version = FormatVersion
	return writeJSON(w.path(".tutortop", "workspace.json"), w.Meta)
}

// updateMeta re-reads the metadata under the workspace lock, since several
// threads change it at once, and saves it if change reports a change.
func (w *Workspace) updateMeta(change func(m *Meta) bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	meta, err := readJSON[Meta](w.path(".tutortop", "workspace.json"))
	if err != nil {
		return err
	}
	changed := change(&meta)
	w.Meta = meta
	if !changed {
		return nil
	}
	return w.saveMeta()
}

// commit is Commit for callers that already hold w.mu.
func (w *Workspace) commit(msg string) {
	_ = w.commitSilent(context.Background(), msg) // git is a convenience; the app works without it
	w.notify(ChangeCommitted)
}

// commitSilent commits without notifying Store.OnChange (used by remote sync
// so committing before a push does not schedule another sync). Caller holds w.mu.
func (w *Workspace) commitSilent(ctx context.Context, msg string) error {
	if err := w.ensureLocalGitignore(); err != nil {
		return err
	}
	if err := w.ensurePrivateGitignore(); err != nil {
		return err // don't risk staging last_run.json without its ignore rule
	}
	if _, err := runGit(ctx, w.Dir, "add", "-A"); err != nil {
		return err
	}
	_, err := runGit(ctx, w.Dir, "commit", "-q", "-m", msg)
	return err
}

func (w *Workspace) notify(kind ChangeKind) {
	if w.store != nil {
		w.store.notify(w.ID, kind)
	}
}

// saveDoc stores the learner's own edit of a top-level markdown file and
// commits it with msg. It reports whether the file changed.
func (w *Workspace) saveDoc(name, text, msg string) (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	text = strings.TrimSpace(text)
	if text == strings.TrimSpace(w.ReadDoc(name)) {
		return false, nil
	}
	if err := atomicfile.Write(w.path(name), []byte(text+"\n")); err != nil {
		return false, err
	}
	w.commit(msg)
	return true, nil
}

// ValidName reports whether s can name a workspace, task or chat thread: a
// single path element that isn't "." or "..".
func ValidName(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, `/\`)
}

// slugify turns a title into a file-name-safe slug for an id.
func slugify(s string) string {
	s = strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if len(s) > 40 {
		s = strings.TrimRight(s[:40], "-")
	}
	if s == "" {
		s = "topic"
	}
	return s
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)
