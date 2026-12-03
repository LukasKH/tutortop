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

// Start launches startup sync and the background idle-pull loop. Defined as a
// package function (not a method on Service) so Wails does not bind it as a
// frontend RPC.
func Start(s *Service) {
	s.sched.goRun(func() {
		ctx, cancel := context.WithTimeout(s.sched.runCtx, 2*time.Minute)
		defer cancel()
		s.auth.validate(ctx)
		if err := s.SyncAll(ctx); err != nil && !errors.Is(err, ErrNotSignedIn) {
			log.Printf("startup github sync: %v", err)
		}
	})
	s.sched.goRun(s.idleLoop)
}

// HandleWorkspaceChange reacts to workspace.Store.OnChange notifications.
func HandleWorkspaceChange(s *Service, wsID string, kind workspace.ChangeKind) {
	switch kind {
	case workspace.ChangeCommitted:
		s.scheduleSync(wsID, s.sched.milestoneDelay)
	case workspace.ChangeEdited:
		s.scheduleSync(wsID, s.sched.inactivityDelay)
	case workspace.ChangeDeleted:
		s.onWorkspaceDeleted(wsID)
	}
}

// NotifyIdle re-triggers any workspace sync that was deferred while a tutor or
// writer thread was busy.
func NotifyIdle(s *Service, wsID string) {
	if !s.sched.takePendingBusy(wsID) {
		return
	}
	s.scheduleSync(wsID, s.sched.milestoneDelay)
}

// NotifySettingsChanged informs the frontend when SyncMode changes in Settings
// and kicks off SyncAll when switching into automatic mode.
func NotifySettingsChanged(s *Service) {
	events.Emit(events.SyncChanged, events.Sync{})
	if s.settings.Load().SyncMode != settings.SyncAll {
		return
	}
	s.sched.goRun(func() {
		ctx, cancel := context.WithTimeout(s.sched.runCtx, 2*time.Minute)
		defer cancel()
		if err := s.SyncAll(ctx); err != nil && !errors.Is(err, ErrNotSignedIn) {
			log.Printf("github sync after mode switch: %v", err)
		}
	})
}

// ServiceShutdown is called by Wails after agents stop on quit. It waits for
// background sync goroutines to exit cleanly, then performs a strictly bounded
// push-only flush of linked workspaces without cloning new repos.
func (s *Service) ServiceShutdown() error {
	s.auth.cancelSignIn()
	s.sched.stop()

	ctx, cancel := context.WithTimeout(context.Background(), s.sched.shutdownTimeout)
	defer cancel()

	// Wait for background goroutines up to shutdownTimeout so quit never hangs
	// Wails' main thread.
	if !s.sched.wait(ctx) {
		return nil
	}

	if s.settings.Load().SyncMode == settings.SyncOff || !workspace.GitAvailable() {
		return nil
	}
	rec, ok := s.auth.token()
	if !ok {
		return nil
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
	return nil
}

func (s *Service) idleLoop() {
	ticker := time.NewTicker(s.sched.idlePullEvery)
	defer ticker.Stop()
	for {
		select {
		case <-s.sched.runCtx.Done():
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(s.sched.runCtx, 2*time.Minute)
			_ = s.SyncAll(ctx) // individual workspace errors are surfaced via status events
			cancel()
		}
	}
}

func (s *Service) scheduleSync(wsID string, delay time.Duration) {
	if s.settings.Load().SyncMode == settings.SyncOff {
		return
	}
	s.sched.schedule(wsID, delay, func(ctx context.Context) {
		s.syncIfIdle(ctx, wsID)
	})
}

func (s *Service) syncIfIdle(ctx context.Context, wsID string) {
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
	_, _ = s.syncWorkspace(ctx, w, rec, mode, checkBusy) // status event reports any failure
}

func (s *Service) flushOnShutdown(ctx context.Context, rec tokenRecord) {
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
			if err := w.PushOnly(ctx, rec.Token); err != nil {
				log.Printf("shutdown github flush %s: %v", id, err)
			}
		})
	}
	wg.Wait()
}

func (s *Service) onWorkspaceDeleted(wsID string) {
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

	if repo := cmp.Or(repoFullName(origin), repoFullName(prev.RepoURL)); repo != "" {
		_ = s.deleted.add(repo) // best effort; prevents immediate SyncAll resurrection
	}
	events.Emit(events.SyncChanged, events.Sync{Workspace: wsID, Deleted: true})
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
	timers      map[string]*time.Timer
	timerDue    map[string]time.Time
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
		timers:          map[string]*time.Timer{},
		timerDue:        map[string]time.Time{},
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

func (sc *scheduler) schedule(wsID string, delay time.Duration, run func(ctx context.Context)) {
	due := time.Now().Add(delay)
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if sc.stopped {
		return
	}
	// Never let a longer inactivity timer (5m) push back an already-pending
	// shorter milestone timer (5s).
	if prevDue, ok := sc.timerDue[wsID]; ok && prevDue.Before(due) {
		return
	}
	if prev := sc.timers[wsID]; prev != nil {
		prev.Stop()
	}
	sc.timerDue[wsID] = due
	sc.timers[wsID] = time.AfterFunc(delay, func() {
		sc.mu.Lock()
		delete(sc.timerDue, wsID)
		delete(sc.timers, wsID)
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
	if t := sc.timers[wsID]; t != nil {
		t.Stop()
		delete(sc.timers, wsID)
	}
	delete(sc.timerDue, wsID)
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
	return sc.timerDue[wsID]
}

func (sc *scheduler) resetLocked() {
	for id, t := range sc.timers {
		t.Stop()
		delete(sc.timers, id)
	}
	clear(sc.timerDue)
	clear(sc.pendingBusy)
}
