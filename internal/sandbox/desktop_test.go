package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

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

func newDesktopTestRunner(t *testing.T, script string, launcher desktopLauncher, timeout time.Duration) *Runner {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake engine is a shell script")
	}
	engine := filepath.Join(t.TempDir(), "engine")
	if err := os.WriteFile(engine, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &Runner{Engine: Engine(engine), prepared: map[string]uint64{}}
	d := newDesktopStarter(r, launcher)
	d.pollInterval = 10 * time.Millisecond
	d.startTimeout = timeout
	r.desktop = d
	return r
}

// Concurrent callers share one Docker Desktop boot, an already-canceled or
// mid-boot canceling caller doesn't disrupt it, OnStartingChange fires on start
// and finish, and once ready EnsureRunning skips launching.
func TestEnsureRunningSharesStartup(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "ready")
	script := "#!/bin/sh\nif [ \"$1\" = version ] && [ -f '" + ready + "' ]; then echo 27.0; exit 0; fi\necho stopped >&2; exit 1\n"

	launched, release := make(chan struct{}), make(chan struct{})
	launcher := &fakeDesktopLauncher{
		canStart: func(context.Context, Engine) desktopLaunchMode { return launchDetached },
		launch: func(context.Context, Engine, desktopLaunchMode) error {
			close(launched)
			go func() { <-release; _ = os.WriteFile(ready, nil, 0o644) }()
			return nil
		},
	}
	r := newDesktopTestRunner(t, script, launcher, 5*time.Second)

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
	r := newDesktopTestRunner(t, "#!/bin/sh\necho stopped >&2; exit 1\n", launcher, 5*time.Second)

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
	time.Sleep(20 * time.Millisecond) // let Prepare join waitIfBooting

	close(failBoot)
	_ = wait()
	if err := <-prepErr; err == nil || !strings.Contains(err.Error(), "boot failed") {
		t.Fatalf("Prepare = %v, want boot failure", err)
	}
	if launcher.launches.Load() != 1 || r.WaitStarting(t.Context()) {
		t.Errorf("launches=%d starting=%v, want 1 and false", launcher.launches.Load(), r.WaitStarting(t.Context()))
	}
}

func TestEnsureRunningModes(t *testing.T) {
	const stopped = "#!/bin/sh\necho stopped >&2; exit 1\n"

	t.Run("not installed fails fast", func(t *testing.T) {
		r := newDesktopTestRunner(t, stopped, &fakeDesktopLauncher{}, 10*time.Second)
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
		r := newDesktopTestRunner(t, stopped, launcher, 10*time.Second)
		start := time.Now()
		err := r.EnsureRunning(t.Context())
		if err == nil || !strings.Contains(err.Error(), "WSL crashed") || time.Since(start) > 2*time.Second {
			t.Fatalf("err=%v elapsed=%s", err, time.Since(start))
		}
	})

	t.Run("blocking CLI returns when ping succeeds first", func(t *testing.T) {
		ready := filepath.Join(t.TempDir(), "ready")
		script := "#!/bin/sh\nif [ \"$1\" = version ] && [ -f '" + ready + "' ]; then echo 27.0; exit 0; fi\nexit 1\n"
		canceled := make(chan struct{})
		launcher := &fakeDesktopLauncher{
			canStart: func(context.Context, Engine) desktopLaunchMode { return launchBlocking },
			launch: func(ctx context.Context, _ Engine, _ desktopLaunchMode) error {
				_ = os.WriteFile(ready, nil, 0o644)
				<-ctx.Done()
				close(canceled)
				return ctx.Err()
			},
		}
		r := newDesktopTestRunner(t, script, launcher, 5*time.Second)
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
		r := newDesktopTestRunner(t, stopped, launcher, 60*time.Millisecond)
		if err := r.EnsureRunning(t.Context()); err == nil || r.WaitStarting(t.Context()) {
			t.Fatalf("err=%v starting=%v", err, r.WaitStarting(t.Context()))
		}
	})
}

// If Docker Desktop closes after an image was prepared, Run restarts it, finds
// the image still present without rebuilding, and retries the check.
func TestRunAutoStartsStoppedDesktop(t *testing.T) {
	dir := t.TempDir()
	log, running := filepath.Join(dir, "calls"), filepath.Join(dir, "running")
	script := `#!/bin/sh
echo "$1 $2" >> '` + log + `'
if [ ! -f '` + running + `' ]; then [ "$1" = run ] && cat >/dev/null; exit 1; fi
case "$1" in
version) echo 27.0 ;;
image)   exit 0 ;;
run)     cat >/dev/null; printf '{"Action":"pass","Package":"task","Test":"TestOK"}\n' ;;
esac
`
	if err := os.WriteFile(running, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	launcher := &fakeDesktopLauncher{
		canStart: func(context.Context, Engine) desktopLaunchMode { return launchDetached },
		launch: func(context.Context, Engine, desktopLaunchMode) error {
			go func() { time.Sleep(20 * time.Millisecond); _ = os.WriteFile(running, nil, 0o644) }()
			return nil
		},
	}
	r := newDesktopTestRunner(t, script, launcher, 5*time.Second)
	tc := builtins["go"]
	if err := r.Prepare(t.Context(), tc); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(running); err != nil {
		t.Fatal(err)
	}
	res, err := r.Run(t.Context(), Job{Toolchain: tc})
	if err != nil || res.Status != StatusPassed {
		t.Fatalf("Run after stop: res=%+v err=%v", res, err)
	}
	b, _ := os.ReadFile(log)
	if launcher.launches.Load() != 1 || strings.Contains(string(b), "build -t") {
		t.Errorf("launches=%d log:\n%s", launcher.launches.Load(), b)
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
