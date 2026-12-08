package github

import (
	"cmp"
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/LukasKH/tutortop/internal/events"
	"github.com/LukasKH/tutortop/internal/settings"
	"github.com/LukasKH/tutortop/internal/workspace"
)

const (
	defaultMilestoneDelay  = 5 * time.Second
	defaultInactivityDelay = 5 * time.Minute
	defaultIdlePullEvery   = 10 * time.Minute
	defaultShutdownTimeout = 10 * time.Second
)

// syncKind is why a background sync was scheduled.
type syncKind int

const (
	syncMilestone  syncKind = iota // a commit: sync soon
	syncInactivity                 // an edit: sync once the learner pauses
)

// Start launches startup sync and the background idle-pull loop.
func (s *Syncer) Start() {
	s.sched.goRun(func() {
		ctx, cancel := context.WithTimeout(s.sched.runCtx, 2*time.Minute)
		defer cancel()
		s.auth.validate(ctx)
		if err := s.syncAll(ctx); err != nil && !errors.Is(err, ErrNotSignedIn) {
			log.Printf("startup github sync: %v", err)
		}
	})
	s.sched.goRun(s.idleLoop)
}

// HandleWorkspaceChange reacts to workspace.Store.OnChange notifications.
func (s *Syncer) HandleWorkspaceChange(wsID string, kind workspace.ChangeKind) {
	switch kind {
	case workspace.ChangeCommitted:
		s.scheduleSync(wsID, syncMilestone)
	case workspace.ChangeEdited:
		s.scheduleSync(wsID, syncInactivity)
	case workspace.ChangeDeleted:
		s.onWorkspaceDeleted(wsID)
	}
}

// NotifyIdle re-triggers any workspace sync that was deferred while a tutor or
// writer thread was busy.
func (s *Syncer) NotifyIdle(wsID string) {
	if !s.sched.takePendingBusy(wsID) {
		return
	}
	s.scheduleSync(wsID, syncMilestone)
}

// NotifySettingsChanged informs the frontend when SyncMode changes in Settings
// and kicks off SyncAll when switching into automatic mode.
func (s *Syncer) NotifySettingsChanged() {
	events.Emit(events.SyncChanged, events.Sync{})
	if s.settings.Load().SyncMode != settings.SyncAll {
		return
	}
	s.sched.goRun(func() {
		ctx, cancel := context.WithTimeout(s.sched.runCtx, 2*time.Minute)
		defer cancel()
		if err := s.syncAll(ctx); err != nil && !errors.Is(err, ErrNotSignedIn) {
			log.Printf("github sync after mode switch: %v", err)
		}
	})
}

// shutdown stops the background syncs, waits for running ones to end, then
// pushes the linked workspaces without pulling or cloning, all within
// shutdownTimeout.
func (s *Syncer) shutdown() {
	s.auth.cancelSignIn()
	s.sched.stop()

	ctx, cancel := context.WithTimeout(context.Background(), s.sched.shutdownTimeout)
	defer cancel()

	// Wait for background goroutines up to shutdownTimeout so quit never hangs
	// Wails' main thread.
	if !s.sched.wait(ctx) {
		return
	}

	if s.settings.Load().SyncMode == settings.SyncOff || !workspace.GitAvailable() {
		return
	}
	rec, ok := s.auth.token()
	if !ok {
		return
	}
	flushDone := make(chan struct{})
	go func() {
		s.flushOnShutdown(ctx, rec)
		close(flushDone)
	}()
	select {
	case <-flushDone:
	case <-ctx.Done():
	}
}

func (s *Syncer) idleLoop() {
	ticker := time.NewTicker(s.sched.idlePullEvery)
	defer ticker.Stop()
	for {
		select {
		case <-s.sched.runCtx.Done():
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(s.sched.runCtx, 2*time.Minute)
			_ = s.syncAll(ctx) // individual workspace errors are surfaced via status events
			cancel()
		}
	}
}

func (s *Syncer) scheduleSync(wsID string, kind syncKind) {
	if s.settings.Load().SyncMode == settings.SyncOff {
		return
	}
	s.sched.schedule(wsID, kind, func(ctx context.Context) {
		s.syncIfIdle(ctx, wsID)
	})
}

func (s *Syncer) syncIfIdle(ctx context.Context, wsID string) {
	mode := s.settings.Load().SyncMode
	if mode == settings.SyncOff || !workspace.GitAvailable() {
		return
	}
	if s.isBusy(wsID) {
		s.sched.markPendingBusy(wsID)
		return
	}
	rec, err := s.auth.require(ctx)
	if err != nil {
		return
	}
	w, err := s.store.Open(wsID)
	if err != nil {
		return
	}
	_, _ = s.syncWorkspace(ctx, w, rec, mode, backgroundSync) // status event reports any failure
}

func (s *Syncer) flushOnShutdown(ctx context.Context, rec tokenRecord) {
	list, err := s.store.List()
	if err != nil {
		return
	}
	var wg sync.WaitGroup
	for _, sum := range list {
		if s.isBusy(sum.ID) {
			continue
		}
		id := sum.ID
		wg.Go(func() {
			w, err := s.store.Open(id)
			if err != nil || w.OriginURL(ctx) == "" {
				return
			}
			if _, err := s.verifyOrigin(ctx, w, rec); err != nil {
				log.Printf("shutdown github flush %s: %v", id, err)
				return
			}
			if err := w.PushOnly(ctx, s.gitCredentials(rec.Token)); err != nil {
				log.Printf("shutdown github flush %s: %v", id, err)
			}
		})
	}
	wg.Wait()
}

func (s *Syncer) onWorkspaceDeleted(wsID string) {
	var origin string
	if w, err := s.store.Open(wsID); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		origin = w.OriginURL(ctx)
		cancel()
	}
	s.sched.cancel(wsID)
	s.mu.Lock()
	prev := s.statuses[wsID]
	delete(s.statuses, wsID)
	s.mu.Unlock()

	if repo := cmp.Or(s.api.repoFullName(origin), repoHTMLFullName(prev.RepoURL)); repo != "" {
		_ = s.deleted.add(repo) // best effort; prevents immediate SyncAll resurrection
	}
	events.Emit(events.SyncChanged, events.Sync{Workspace: wsID, Deleted: true})
}

// pendingSync is a scheduled background sync waiting on its timer.
type pendingSync struct {
	timer *time.Timer
	due   time.Time
	kind  syncKind
}

// scheduler owns debounce timers, busy-retry flags, and the lifecycle of
// background sync goroutines under its own lock.
type scheduler struct {
	// Scheduler durations; overridable in tests.
	milestoneDelay  time.Duration
	inactivityDelay time.Duration
	idlePullEvery   time.Duration
	shutdownTimeout time.Duration

	mu          sync.Mutex
	timers      map[string]*pendingSync
	pendingBusy map[string]bool
	stopped     bool

	stopOnce sync.Once
	runCtx   context.Context
	stopRun  context.CancelFunc
	wg       sync.WaitGroup
}

func newScheduler() *scheduler {
	runCtx, stopRun := context.WithCancel(context.Background())
	return &scheduler{
		milestoneDelay:  defaultMilestoneDelay,
		inactivityDelay: defaultInactivityDelay,
		idlePullEvery:   defaultIdlePullEvery,
		shutdownTimeout: defaultShutdownTimeout,
		timers:          map[string]*pendingSync{},
		pendingBusy:     map[string]bool{},
		runCtx:          runCtx,
		stopRun:         stopRun,
	}
}

// goRun starts fn tracked by wg only if the scheduler has not stopped. Holding
// mu across the stopped check and wg.Add(1) prevents racing wg.Wait().
func (sc *scheduler) goRun(fn func()) {
	sc.mu.Lock()
	if sc.stopped {
		sc.mu.Unlock()
		return
	}
	sc.wg.Add(1)
	sc.mu.Unlock()
	go func() {
		defer sc.wg.Done()
		fn()
	}()
}

// schedule debounces a background sync of wsID. Each edit restarts the
// inactivity wait, but nothing pushes back a pending milestone sync, and a
// milestone replaces a pending inactivity sync.
func (sc *scheduler) schedule(wsID string, kind syncKind, run func(ctx context.Context)) {
	delay := sc.inactivityDelay
	if kind == syncMilestone {
		delay = sc.milestoneDelay
	}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if sc.stopped {
		return
	}
	if prev := sc.timers[wsID]; prev != nil {
		if prev.kind == syncMilestone {
			return
		}
		prev.timer.Stop()
	}
	p := &pendingSync{due: time.Now().Add(delay), kind: kind}
	sc.timers[wsID] = p
	p.timer = time.AfterFunc(delay, func() {
		sc.mu.Lock()
		if sc.timers[wsID] == p { // a timer that fired while being replaced must not drop its successor
			delete(sc.timers, wsID)
		}
		sc.mu.Unlock()
		sc.goRun(func() {
			ctx, cancel := context.WithTimeout(sc.runCtx, 45*time.Second)
			defer cancel()
			run(ctx)
		})
	})
}

func (sc *scheduler) cancel(wsID string) {
	sc.mu.Lock()
	if p := sc.timers[wsID]; p != nil {
		p.timer.Stop()
		delete(sc.timers, wsID)
	}
	delete(sc.pendingBusy, wsID)
	sc.mu.Unlock()
}

func (sc *scheduler) reset() {
	sc.mu.Lock()
	sc.resetLocked()
	sc.mu.Unlock()
}

func (sc *scheduler) stop() {
	sc.mu.Lock()
	sc.stopped = true
	sc.resetLocked()
	sc.mu.Unlock()
	sc.stopOnce.Do(sc.stopRun)
}

func (sc *scheduler) wait(ctx context.Context) bool {
	done := make(chan struct{})
	go func() {
		sc.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

func (sc *scheduler) markPendingBusy(wsID string) {
	sc.mu.Lock()
	if !sc.stopped {
		sc.pendingBusy[wsID] = true
	}
	sc.mu.Unlock()
}

func (sc *scheduler) takePendingBusy(wsID string) bool {
	sc.mu.Lock()
	pending := sc.pendingBusy[wsID]
	delete(sc.pendingBusy, wsID)
	sc.mu.Unlock()
	return pending
}

func (sc *scheduler) deadline(wsID string) time.Time {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if p := sc.timers[wsID]; p != nil {
		return p.due
	}
	return time.Time{}
}

func (sc *scheduler) resetLocked() {
	for id, p := range sc.timers {
		p.timer.Stop()
		delete(sc.timers, id)
	}
	clear(sc.pendingBusy)
}
