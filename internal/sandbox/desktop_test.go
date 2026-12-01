package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const fakeEngineEnv = "TUTORTOP_FAKE_ENGINE_DIR"

func TestMain(m *testing.M) {
	if dir := os.Getenv(fakeEngineEnv); dir != "" {
		os.Exit(runFakeEngine(dir, os.Args[1:]))
	}
	os.Exit(m.Run())
}

// Concurrent callers share one Docker Desktop boot, an already-canceled or
// mid-boot canceling caller doesn't disrupt it, OnStartingChange fires on start
// and finish, and once ready EnsureRunning skips launching.
func TestEnsureRunningSharesStartup(t *testing.T) {
	launched, release := make(chan struct{}), make(chan struct{})
	var eng *fakeDesktopEngine
	launcher := &fakeDesktopLauncher{
		canStart: func(context.Context, Engine) desktopLaunchMode { return launchDetached },
		launch: func(context.Context, Engine, desktopLaunchMode) error {
			close(launched)
			go func() {
				<-release
				// Ready signal failure would surface as EnsureRunning timing out.
				_ = eng.markReady()
			}()
			return nil
		},
	}
	r, e := newDesktopTestRunner(t, launcher, 5*time.Second)
	eng = e

	// An already-canceled context returns at once without touching the launcher.
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := r.EnsureRunning(canceled); !errors.Is(err, context.Canceled) || launcher.launches.Load() != 0 {
		t.Fatalf("canceled EnsureRunning: err=%v launches=%d", err, launcher.launches.Load())
	}

	var changes atomic.Int32
	r.OnStartingChange(func() { changes.Add(1) })

	quitter, quit := context.WithCancel(t.Context())
	quitErr := make(chan error, 1)
	go func() { quitErr <- r.EnsureRunning(quitter) }()
	<-launched
	if !r.WaitStarting(t.Context()) {
		t.Fatal("WaitStarting = false while booting")
	}

	joined := make(chan struct{}, 2)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Go(func() { joined <- struct{}{}; errs[i] = r.EnsureRunning(t.Context()) })
	}
	<-joined
	<-joined
	quit()
	if err := <-quitErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled caller got %v, want context.Canceled", err)
	}

	close(release)
	wg.Wait()
	if errs[0] != nil || errs[1] != nil || r.WaitStarting(t.Context()) {
		t.Fatalf("after boot: errs=%v starting=%v", errs, r.WaitStarting(t.Context()))
	}
	if err := r.EnsureRunning(t.Context()); err != nil {
		t.Fatalf("second EnsureRunning: %v", err)
	}
	if launcher.launches.Load() != 1 || changes.Load() != 2 {
		t.Errorf("launches=%d changes=%d, want 1 and 2", launcher.launches.Load(), changes.Load())
	}
}

// StartBackground marks preflight active before returning so WaitStarting waits
// for preflight (avoiding a setup-error flash), and when that boot fails, a
// waiting Prepare observes the error instead of starting a second boot.
func TestBackgroundBootPreflightAndFailure(t *testing.T) {
	inPreflight, allowPreflight := make(chan struct{}), make(chan struct{})
	inBoot, failBoot := make(chan struct{}), make(chan struct{})
	launcher := &fakeDesktopLauncher{
		canStart: func(context.Context, Engine) desktopLaunchMode {
			close(inPreflight)
			<-allowPreflight
			return launchBlocking
		},
		launch: func(context.Context, Engine, desktopLaunchMode) error {
			close(inBoot)
			<-failBoot
			return errors.New("boot failed")
		},
	}
	r, _ := newDesktopTestRunner(t, launcher, 5*time.Second)

	prepareJoined := make(chan struct{})
	r.desktop.onWait = func() { close(prepareJoined) }

	wait := r.StartBackground()
	<-inPreflight

	gotStarting := make(chan bool, 1)
	go func() { gotStarting <- r.WaitStarting(t.Context()) }()
	select {
	case got := <-gotStarting:
		t.Fatalf("WaitStarting returned %v before preflight finished", got)
	case <-time.After(25 * time.Millisecond):
	}
	close(allowPreflight)
	if !<-gotStarting {
		t.Fatal("WaitStarting = false after preflight started boot")
	}

	<-inBoot
	prepErr := make(chan error, 1)
	go func() { prepErr <- r.Prepare(t.Context(), builtins["go"]) }()
	<-prepareJoined

	close(failBoot)
	_ = wait() // boot failure is asserted via the waiting Prepare call below
	if err := <-prepErr; err == nil || !strings.Contains(err.Error(), "boot failed") {
		t.Fatalf("Prepare = %v, want boot failure", err)
	}
	if launcher.launches.Load() != 1 || r.WaitStarting(t.Context()) {
		t.Errorf("launches=%d starting=%v, want 1 and false", launcher.launches.Load(), r.WaitStarting(t.Context()))
	}
}

func TestEnsureRunningModes(t *testing.T) {
	t.Run("not installed fails fast", func(t *testing.T) {
		r, _ := newDesktopTestRunner(t, &fakeDesktopLauncher{}, 10*time.Second)
		changed := false
		r.OnStartingChange(func() { changed = true })
		start := time.Now()
		if err := r.EnsureRunning(t.Context()); err == nil || time.Since(start) > 2*time.Second || changed {
			t.Fatalf("err=%v elapsed=%s changed=%v", err, time.Since(start), changed)
		}
	})

	t.Run("blocking CLI fails fast", func(t *testing.T) {
		launcher := &fakeDesktopLauncher{
			canStart: func(context.Context, Engine) desktopLaunchMode { return launchBlocking },
			launch:   func(context.Context, Engine, desktopLaunchMode) error { return errors.New("WSL crashed") },
		}
		r, _ := newDesktopTestRunner(t, launcher, 10*time.Second)
		start := time.Now()
		err := r.EnsureRunning(t.Context())
		if err == nil || !strings.Contains(err.Error(), "WSL crashed") || time.Since(start) > 2*time.Second {
			t.Fatalf("err=%v elapsed=%s", err, time.Since(start))
		}
	})

	t.Run("blocking CLI returns when ping succeeds first", func(t *testing.T) {
		canceled := make(chan struct{})
		var eng *fakeDesktopEngine
		launcher := &fakeDesktopLauncher{
			canStart: func(context.Context, Engine) desktopLaunchMode { return launchBlocking },
			launch: func(ctx context.Context, _ Engine, _ desktopLaunchMode) error {
				// Ready signal failure would surface as EnsureRunning timing out.
				_ = eng.markReady()
				<-ctx.Done()
				close(canceled)
				return ctx.Err()
			},
		}
		r, e := newDesktopTestRunner(t, launcher, 5*time.Second)
		eng = e
		if err := r.EnsureRunning(t.Context()); err != nil {
			t.Fatalf("EnsureRunning: %v", err)
		}
		select {
		case <-canceled:
		default:
			t.Error("blocking CLI goroutine was not canceled and awaited")
		}
	})

	t.Run("detached timeout clears starting", func(t *testing.T) {
		launcher := &fakeDesktopLauncher{
			canStart: func(context.Context, Engine) desktopLaunchMode { return launchDetached },
		}
		r, _ := newDesktopTestRunner(t, launcher, 60*time.Millisecond)
		if err := r.EnsureRunning(t.Context()); err == nil || r.WaitStarting(t.Context()) {
			t.Fatalf("err=%v starting=%v", err, r.WaitStarting(t.Context()))
		}
	})

	t.Run("preflight timeout reports starting and notifies on finish", func(t *testing.T) {
		inPreflight, allowPreflight := make(chan struct{}), make(chan struct{})
		launcher := &fakeDesktopLauncher{
			canStart: func(context.Context, Engine) desktopLaunchMode {
				close(inPreflight)
				<-allowPreflight
				return launchNone
			},
		}
		r, _ := newDesktopTestRunner(t, launcher, 5*time.Second)
		notified := make(chan struct{}, 1)
		r.OnStartingChange(func() { notified <- struct{}{} })

		wait := r.StartBackground()
		<-inPreflight

		waitCtx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		if !r.WaitStarting(waitCtx) {
			t.Fatal("WaitStarting = false when context expired during preflight, want true")
		}

		close(allowPreflight)
		_ = wait() // launchNone always returns an unreachable hint
		select {
		case <-notified:
		case <-time.After(time.Second):
			t.Fatal("OnStartingChange was not called when preflight finished")
		}
		if r.WaitStarting(t.Context()) {
			t.Fatal("WaitStarting = true after preflight finished")
		}
	})
}

func TestRunDesktopCLIStart(t *testing.T) {
	r, eng := newDesktopTestRunner(t, nil, 5*time.Second)

	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	if err := runDesktopCLIStart(ctx, r.Engine); err != nil {
		t.Fatalf("runDesktopCLIStart with deadline: %v", err)
	}
	if err := runDesktopCLIStart(t.Context(), r.Engine); err != nil {
		t.Fatalf("runDesktopCLIStart without deadline: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(eng.calls(t)), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d calls %q, want 2", len(lines), lines)
	}
	fields := strings.Fields(lines[0])
	if len(fields) != 4 || !slices.Equal(fields[:3], []string{"desktop", "start", "--timeout"}) {
		t.Fatalf("with deadline args = %q, want [desktop start --timeout <secs>]", fields)
	}
	if secs, err := strconv.Atoi(fields[3]); err != nil || secs < 1 || secs > 45 {
		t.Fatalf("--timeout = %q (err=%v), want integer seconds in [1, 45]", fields[3], err)
	}
	if lines[1] != "desktop start" {
		t.Fatalf("without deadline args = %q, want %q", lines[1], "desktop start")
	}

	if err := os.WriteFile(filepath.Join(eng.dir, "desktop-fail"), []byte("WSL not ready\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runDesktopCLIStart(t.Context(), r.Engine); err == nil || !strings.Contains(err.Error(), "WSL not ready") {
		t.Fatalf("failed CLI err = %v, want stderr message", err)
	}
}

// If Docker Desktop closes after an image was prepared, Run restarts it, finds
// the image still present without rebuilding, and retries the check.
func TestRunAutoStartsStoppedDesktop(t *testing.T) {
	var eng *fakeDesktopEngine
	launcher := &fakeDesktopLauncher{
		canStart: func(context.Context, Engine) desktopLaunchMode { return launchDetached },
		launch: func(context.Context, Engine, desktopLaunchMode) error {
			go func() {
				time.Sleep(20 * time.Millisecond)
				// Ready signal failure would surface as Run failing.
				_ = eng.markReady()
			}()
			return nil
		},
	}
	r, e := newDesktopTestRunner(t, launcher, 5*time.Second)
	eng = e
	if err := eng.markReady(); err != nil {
		t.Fatal(err)
	}
	tc := builtins["go"]
	if err := r.Prepare(t.Context(), tc); err != nil {
		t.Fatal(err)
	}
	if err := eng.markStopped(); err != nil {
		t.Fatal(err)
	}
	res, err := r.Run(t.Context(), Job{Toolchain: tc})
	if err != nil || res.Status != StatusPassed {
		t.Fatalf("Run after stop: res=%+v err=%v", res, err)
	}
	calls := eng.calls(t)
	if launcher.launches.Load() != 1 || strings.Contains(calls, "build -t") {
		t.Errorf("launches=%d calls:\n%s", launcher.launches.Load(), calls)
	}
}

func TestIsDesktopContext(t *testing.T) {
	cases := []struct {
		goos, name string
		want       bool
	}{
		{"windows", "desktop-linux", true},
		{"windows", "desktop-windows", true},
		{"windows", "default", true},
		{"windows", "", true},
		{"windows", "rancher-desktop", false},
		{"darwin", "desktop-linux", true},
		{"darwin", "default", true},
		{"darwin", "colima", false},
		{"darwin", "orbstack", false},
		{"linux", "desktop-linux", true},
		{"linux", "default", false},
		{"linux", "", false},
	}
	for _, c := range cases {
		if got := isDesktopContext(c.goos, c.name); got != c.want {
			t.Errorf("isDesktopContext(%q, %q) = %v, want %v", c.goos, c.name, got, c.want)
		}
	}
}

type fakeDesktopLauncher struct {
	canStart func(context.Context, Engine) desktopLaunchMode
	launch   func(context.Context, Engine, desktopLaunchMode) error
	launches atomic.Int32
}

func (f *fakeDesktopLauncher) CanStart(ctx context.Context, engine Engine) desktopLaunchMode {
	if f.canStart == nil {
		return launchNone
	}
	return f.canStart(ctx, engine)
}

func (f *fakeDesktopLauncher) Launch(ctx context.Context, engine Engine, mode desktopLaunchMode) error {
	f.launches.Add(1)
	if f.launch == nil {
		return nil
	}
	return f.launch(ctx, engine, mode)
}

type fakeDesktopEngine struct {
	dir string
}

func (e *fakeDesktopEngine) markReady() error {
	return os.WriteFile(filepath.Join(e.dir, "ready"), nil, 0o644)
}

func (e *fakeDesktopEngine) markStopped() error {
	err := os.Remove(filepath.Join(e.dir, "ready"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (e *fakeDesktopEngine) calls(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(e.dir, "calls"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func newDesktopTestRunner(t *testing.T, launcher desktopLauncher, timeout time.Duration) (*Runner, *fakeDesktopEngine) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Setenv(fakeEngineEnv, dir)
	r := &Runner{Engine: Engine(self), prepared: map[string]uint64{}}
	d := newDesktopStarter(r, launcher)
	d.pollInterval = 10 * time.Millisecond
	d.startTimeout = timeout
	r.desktop = d
	return r, &fakeDesktopEngine{dir: dir}
}

func runFakeEngine(dir string, args []string) int {
	if f, err := os.OpenFile(filepath.Join(dir, "calls"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
		// Best-effort log; tests that inspect calls assert on its contents.
		_, _ = fmt.Fprintln(f, strings.Join(args, " "))
		_ = f.Close()
	}
	if len(args) == 0 {
		return 1
	}
	if args[0] == "desktop" {
		return runFakeDesktopCommand(dir, args[1:])
	}
	_, err := os.Stat(filepath.Join(dir, "ready"))
	ready := err == nil
	switch args[0] {
	case "version":
		if ready {
			fmt.Println("27.0")
			return 0
		}
		fmt.Fprintln(os.Stderr, "stopped")
		return 1
	case "image":
		if ready {
			return 0
		}
		return 1
	case "run":
		// Drain the tar archive so the caller doesn't hit a broken pipe.
		_, _ = io.Copy(io.Discard, os.Stdin)
		if ready {
			fmt.Println(`{"Action":"pass","Package":"task","Test":"TestOK"}`)
			return 0
		}
		return 1
	default:
		fmt.Fprintln(os.Stderr, "stopped")
		return 1
	}
}

func runFakeDesktopCommand(dir string, args []string) int {
	if len(args) == 0 || args[0] != "start" {
		return 1
	}
	for i := 1; i < len(args); i++ {
		if args[i] == "--timeout" {
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, `flag needs an argument: --timeout`)
				return 1
			}
			// Match real `docker desktop start`: --timeout parses integer seconds with strconv.Atoi.
			if _, err := strconv.Atoi(args[i+1]); err != nil {
				fmt.Fprintf(os.Stderr, "invalid argument %q for \"--timeout\" flag: %v\n", args[i+1], err)
				return 1
			}
			i++
		}
	}
	if msg, err := os.ReadFile(filepath.Join(dir, "desktop-fail")); err == nil {
		fmt.Fprint(os.Stderr, string(msg))
		return 1
	}
	return 0
}
