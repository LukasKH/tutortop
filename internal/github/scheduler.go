package github

import (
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
	s.goRun(func() {
		ctx, cancel := context.WithTimeout(s.runCtx, 2*time.Minute)
		defer cancel()
		s.validateToken(ctx)
		if err := s.SyncAll(ctx); err != nil && !errors.Is(err, ErrNotSignedIn) {
			log.Printf("startup github sync: %v", err)
		}
	})
	s.goRun(s.idleLoop)
}

// HandleWorkspaceChange reacts to workspace.Store.OnChange notifications.
func HandleWorkspaceChange(s *Service, wsID string, kind workspace.ChangeKind) {
	switch kind {
	case workspace.ChangeCommitted:
		s.scheduleSync(wsID, s.milestoneDelay)
	case workspace.ChangeEdited:
		s.scheduleSync(wsID, s.inactivityDelay)
	case workspace.ChangeDeleted:
		s.onWorkspaceDeleted(wsID)
	}
}

// NotifyIdle re-triggers any workspace sync that was deferred while a tutor or
// writer thread was busy.
func NotifyIdle(s *Service, wsID string) {
	s.mu.Lock()
	pending := s.pendingBusy[wsID]
	delete(s.pendingBusy, wsID)
	s.mu.Unlock()
	if !pending {
		return
	}
	s.scheduleSync(wsID, s.milestoneDelay)
}

// NotifySettingsChanged informs the frontend when SyncMode changes in Settings
// and kicks off SyncAll when switching into automatic mode.
func NotifySettingsChanged(s *Service) {
	events.Emit(events.SyncChanged, events.Sync{})
	if s.settings.Load().SyncMode != settings.SyncAll {
		return
	}
	s.goRun(func() {
		ctx, cancel := context.WithTimeout(s.runCtx, 2*time.Minute)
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
	s.stopAllTimers()
	s.stopOnce.Do(s.stopRun)

	ctx, cancel := context.WithTimeout(context.Background(), s.shutdownTimeout)
	defer cancel()

	// Wait for background goroutines up to shutdownTimeout so quit never hangs
	// Wails' main thread.
	bgDone := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(bgDone)
	}()
	select {
	case <-bgDone:
	case <-ctx.Done():
		return nil
	}

	if s.settings.Load().SyncMode == settings.SyncOff || !workspace.GitAvailable() {
		return nil
	}
	rec, _, err := s.tokens.load()
	if err != nil || rec.Token == "" {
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

// goRun starts fn tracked by s.wg only if the service has not stopped. Holding
// s.mu across the stopped check and wg.Add(1) prevents racing wg.Wait().
func (s *Service) goRun(fn func()) {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		fn()
	}()
}

func (s *Service) idleLoop() {
	ticker := time.NewTicker(s.idlePullEvery)
	defer ticker.Stop()
	for {
		select {
		case <-s.runCtx.Done():
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(s.runCtx, 2*time.Minute)
			_ = s.SyncAll(ctx) // individual workspace errors are surfaced via status events
			cancel()
		}
	}
}

func (s *Service) scheduleSync(wsID string, delay time.Duration) {
	if s.settings.Load().SyncMode == settings.SyncOff {
		return
	}
	due := time.Now().Add(delay)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}
	// Never let a longer inactivity timer (5m) push back an already-pending
	// shorter milestone timer (5s).
	if prevDue, ok := s.timerDue[wsID]; ok && prevDue.Before(due) {
		return
	}
	if prev := s.timers[wsID]; prev != nil {
		prev.Stop()
	}
	s.timerDue[wsID] = due
	s.timers[wsID] = time.AfterFunc(delay, func() {
		s.mu.Lock()
		delete(s.timerDue, wsID)
		delete(s.timers, wsID)
		s.mu.Unlock()
		s.goRun(func() {
			ctx, cancel := context.WithTimeout(s.runCtx, 45*time.Second)
			defer cancel()
			s.syncIfIdle(ctx, wsID)
		})
	})
}

func (s *Service) stopAllTimers() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	for id, t := range s.timers {
		t.Stop()
		delete(s.timers, id)
	}
	clear(s.timerDue)
	clear(s.pendingBusy)
	if s.cancelSignIn != nil {
		s.cancelSignIn()
		s.cancelSignIn = nil
	}
}

func (s *Service) syncIfIdle(ctx context.Context, wsID string) {
	mode := s.settings.Load().SyncMode
	if mode == settings.SyncOff || !workspace.GitAvailable() {
		return
	}
	if s.isBusy(wsID) {
		s.markPendingBusy(wsID)
		return
	}
	rec, _, err := s.tokens.load()
	if err != nil || rec.Token == "" {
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
	s.mu.Lock()
	prev := s.statuses[wsID]
	if t := s.timers[wsID]; t != nil {
		t.Stop()
		delete(s.timers, wsID)
	}
	delete(s.timerDue, wsID)
	delete(s.pendingBusy, wsID)
	delete(s.statuses, wsID)
	s.mu.Unlock()

	if repo := repoFullName(origin); repo != "" {
		_ = s.deleted.add(repo) // best effort; prevents immediate SyncAll resurrection
	} else if repo := repoFullName(prev.RepoURL); repo != "" {
		_ = s.deleted.add(repo) // best effort; covers remotes whose origin isn't https://github.com/
	}
	events.Emit(events.SyncChanged, events.Sync{Workspace: wsID, Deleted: true})
}

func (s *Service) markPendingBusy(wsID string) {
	s.mu.Lock()
	if !s.stopped {
		s.pendingBusy[wsID] = true
	}
	s.mu.Unlock()
}

func (s *Service) isBusy(wsID string) bool {
	return s.busy != nil && s.busy.IsBusy(wsID)
}
