package sandbox

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/LukasKH/tutortop/internal/subproc"
)

const (
	pingTimeout         = 5 * time.Second
	cmdWaitDelay        = 5 * time.Second
	defaultStartPoll    = 1500 * time.Millisecond
	defaultStartTimeout = 2 * time.Minute
)

// desktopLaunchMode says whether Launch blocks until Docker Desktop is ready
// or returns immediately after triggering launch.
type desktopLaunchMode int

const (
	launchNone     desktopLaunchMode = iota // Docker Desktop isn't installed or isn't the active context
	launchDetached                          // OS app launch; poll ping until ready
	launchBlocking                          // `docker desktop start --timeout`; fails fast on error
)

// desktopLauncher detects whether Docker Desktop can be started for engine and
// launches it. Tests pass a fake.
type desktopLauncher interface {
	CanStart(ctx context.Context, engine Engine) desktopLaunchMode
	Launch(ctx context.Context, engine Engine, mode desktopLaunchMode) error
}

// EnsureRunning makes sure the container engine is reachable. When Docker
// Desktop is installed and stopped, it launches it in the background and waits
// until the daemon answers. Concurrent callers share one startup attempt.
func (r *Runner) EnsureRunning(ctx context.Context) error {
	if r.desktop == nil {
		return r.Available(ctx)
	}
	_, err := r.desktop.ensure(ctx)
	return err
}

// StartBackground kicks off the startup preflight and Docker Desktop boot in a
// goroutine, marking preflight active before returning so WaitStarting waits
// for preflight rather than reporting a transient failure. The returned
// function blocks until startup finishes.
func (r *Runner) StartBackground() func() error {
	if r.desktop == nil {
		return func() error { return r.Available(context.Background()) }
	}
	b := r.desktop.joinOrStart()
	return func() error {
		_, err := waitBoot(context.Background(), b)
		return err
	}
}

// WaitStarting waits for any in-flight startup preflight to finish, then
// reports whether Docker Desktop is currently booting.
func (r *Runner) WaitStarting(ctx context.Context) bool {
	if r.desktop == nil {
		return false
	}
	return r.desktop.waitStarting(ctx)
}

// OnStartingChange registers a callback invoked whenever Docker Desktop begins
// or finishes booting.
func (r *Runner) OnStartingChange(fn func()) {
	if r.desktop == nil {
		return
	}
	r.desktop.setOnChange(fn)
}

func (r *Runner) waitIfBooting(ctx context.Context) error {
	if r.desktop == nil {
		return nil
	}
	return r.desktop.waitIfActive(ctx)
}

func (r *Runner) ping(ctx context.Context) (string, error) {
	probeCtx, cancel := context.WithTimeout(ctx, pingTimeout)
	defer cancel()
	cmd := r.command(probeCtx, "version", "--format", "{{.Server.Version}}")
	cmd.WaitDelay = cmdWaitDelay
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// desktopStarter coordinates Docker Desktop preflight, launch, readiness
// polling, and status notifications across concurrent callers.
type desktopStarter struct {
	runner       *Runner
	launcher     desktopLauncher
	pollInterval time.Duration
	startTimeout time.Duration

	mu       sync.Mutex
	active   *bootAttempt
	starting bool
	onChange func()
	onWait   func() // test hook invoked once waitIfActive joins an active attempt
}

type bootAttempt struct {
	preflightDone chan struct{}
	done          chan struct{}

	reportedStarting bool // waitStarting timed out during preflight and reported starting
	started          bool
	err              error
}

func newDesktopStarter(r *Runner, launcher desktopLauncher) *desktopStarter {
	return &desktopStarter{runner: r, launcher: launcher}
}

func (d *desktopStarter) ensure(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return waitBoot(ctx, d.joinOrStart())
}

func (d *desktopStarter) waitStarting(ctx context.Context) bool {
	d.mu.Lock()
	b := d.active
	d.mu.Unlock()
	if b == nil {
		return false
	}
	select {
	case <-b.preflightDone:
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.starting
	case <-ctx.Done():
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.active != b {
			return false
		}
		// Preflight is still running; keep reporting starting so callers don't
		// flash a setup warning, and notify when this attempt finishes.
		if !d.starting {
			b.reportedStarting = true
		}
		return true
	}
}

func (d *desktopStarter) waitIfActive(ctx context.Context) error {
	d.mu.Lock()
	b := d.active
	onWait := d.onWait
	d.mu.Unlock()
	if b == nil {
		return nil
	}
	if onWait != nil {
		onWait()
	}
	_, err := waitBoot(ctx, b)
	return err
}

func (d *desktopStarter) setOnChange(fn func()) {
	d.mu.Lock()
	d.onChange = fn
	d.mu.Unlock()
}

func (d *desktopStarter) joinOrStart() *bootAttempt {
	d.mu.Lock()
	if d.active != nil {
		b := d.active
		d.mu.Unlock()
		return b
	}
	b := &bootAttempt{
		preflightDone: make(chan struct{}),
		done:          make(chan struct{}),
	}
	d.active = b
	d.mu.Unlock()
	go d.run(b)
	return b
}

func (d *desktopStarter) run(b *bootAttempt) {
	// Detached from any single caller so one caller giving up doesn't cut short
	// a Docker Desktop boot other callers wait on; bounded by startTimeout.
	ctx, cancel := context.WithTimeout(context.Background(), cmp.Or(d.startTimeout, defaultStartTimeout))
	defer cancel()

	out, err := d.runner.ping(ctx)
	if err == nil {
		d.finish(b, nil)
		return
	}
	if errors.Is(err, exec.ErrNotFound) {
		d.finish(b, engineNotFoundHint())
		return
	}
	mode := d.launcher.CanStart(ctx, d.runner.Engine)
	if mode == launchNone {
		d.finish(b, engineUnreachableHint(d.runner.Engine, out))
		return
	}

	d.enterStarting(b)
	d.finish(b, d.boot(ctx, mode, out))
}

func (d *desktopStarter) enterStarting(b *bootAttempt) {
	d.mu.Lock()
	d.starting = true
	close(b.preflightDone)
	fn := d.onChange
	d.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (d *desktopStarter) finish(b *bootAttempt, err error) {
	d.mu.Lock()
	wasStarting := d.starting
	shouldNotify := wasStarting || b.reportedStarting
	b.started = wasStarting && err == nil
	b.err = err
	d.starting = false
	if d.active == b {
		d.active = nil
	}
	if !wasStarting {
		close(b.preflightDone)
	}
	close(b.done)
	fn := d.onChange
	d.mu.Unlock()
	if shouldNotify && fn != nil {
		fn()
	}
}

func (d *desktopStarter) boot(ctx context.Context, mode desktopLaunchMode, initialOut string) error {
	switch mode {
	case launchNone:
		return engineUnreachableHint(d.runner.Engine, initialOut)
	case launchBlocking:
		return d.bootBlocking(ctx, initialOut)
	case launchDetached:
		if err := d.launcher.Launch(ctx, d.runner.Engine, mode); err != nil {
			return fmt.Errorf("starting Docker Desktop: %w", err)
		}
		return d.pollUntilReady(ctx, initialOut)
	}
	return engineUnreachableHint(d.runner.Engine, initialOut)
}

// bootBlocking runs `docker desktop start` while polling ping in parallel:
// CLI errors fail fast instead of waiting out startTimeout, and if the daemon
// answers before the CLI exits (a known Windows Containers quirk), we return
// as soon as ping succeeds.
func (d *desktopStarter) bootBlocking(ctx context.Context, initialOut string) error {
	bootCtx, cancel := context.WithCancel(ctx)
	cliDone := make(chan error, 1)
	var cliWG sync.WaitGroup
	cliWG.Go(func() {
		cliDone <- d.launcher.Launch(bootCtx, d.runner.Engine, launchBlocking)
	})
	defer func() {
		cancel()
		cliWG.Wait()
	}()

	lastOut := initialOut
	ticker := time.NewTicker(cmp.Or(d.pollInterval, defaultStartPoll))
	defer ticker.Stop()
	for {
		select {
		case err := <-cliDone:
			cliDone = nil
			if err != nil {
				return fmt.Errorf("starting Docker Desktop: %w", err)
			}
			if _, pingErr := d.runner.ping(bootCtx); pingErr == nil {
				return nil
			}
		case <-ticker.C:
			out, err := d.runner.ping(bootCtx)
			if err == nil {
				return nil
			}
			if out != "" {
				lastOut = out
			}
		case <-bootCtx.Done():
			return engineUnreachableHint(d.runner.Engine, lastOut)
		}
	}
}

func (d *desktopStarter) pollUntilReady(ctx context.Context, initialOut string) error {
	lastOut := initialOut
	ticker := time.NewTicker(cmp.Or(d.pollInterval, defaultStartPoll))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return engineUnreachableHint(d.runner.Engine, lastOut)
		case <-ticker.C:
			out, err := d.runner.ping(ctx)
			if err == nil {
				return nil
			}
			if out != "" {
				lastOut = out
			}
		}
	}
}

type defaultDesktopLauncher struct{}

func (defaultDesktopLauncher) CanStart(ctx context.Context, engine Engine) desktopLaunchMode {
	if !shouldStartDesktop(ctx, engine) {
		return launchNone
	}
	if hasDesktopCLI(ctx, engine) {
		return launchBlocking
	}
	if hasDesktopApp(ctx, engine) {
		return launchDetached
	}
	return launchNone
}

func (defaultDesktopLauncher) Launch(ctx context.Context, engine Engine, mode desktopLaunchMode) error {
	switch mode {
	case launchNone:
		return errors.New("docker desktop isn't available")
	case launchBlocking:
		return runDesktopCLIStart(ctx, engine)
	case launchDetached:
		return launchDesktopApp(ctx, engine)
	}
	return errors.New("unknown desktop launch mode")
}

func waitBoot(ctx context.Context, b *bootAttempt) (bool, error) {
	select {
	case <-b.done:
		return b.started, b.err
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// shouldStartDesktop reports whether the Docker CLI is pointed at Docker
// Desktop rather than a remote host, native Linux dockerd, or an alternative
// like Colima or OrbStack.
func shouldStartDesktop(ctx context.Context, engine Engine) bool {
	if os.Getenv("DOCKER_HOST") != "" {
		return false
	}
	return isDesktopContext(runtime.GOOS, dockerContext(ctx, engine))
}

func dockerContext(ctx context.Context, engine Engine) string {
	ctx, cancel := context.WithTimeout(ctx, pingTimeout)
	defer cancel()
	out, err := desktopCommand(ctx, string(engine), "context", "show").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func isDesktopContext(goos, name string) bool {
	if strings.HasPrefix(name, "desktop-") {
		return true
	}
	// On macOS and Windows, Docker Desktop also serves the "default" context
	// (and an older CLI without `context show` yields ""). On Linux, "default"
	// is native dockerd, while Docker Desktop uses "desktop-linux".
	return (goos == "windows" || goos == "darwin") && (name == "" || name == "default")
}

// hasDesktopCLI reports whether the `docker desktop` CLI plugin (Docker
// Desktop 4.37+) is installed. Reading ClientInfo.Plugins works offline.
func hasDesktopCLI(ctx context.Context, engine Engine) bool {
	ctx, cancel := context.WithTimeout(ctx, pingTimeout)
	defer cancel()
	out, _ := desktopCommand(ctx, string(engine), "info", "--format", "{{range .ClientInfo.Plugins}}{{.Name}}\n{{end}}").Output() // ignore exit code: older CLIs may still print ClientInfo when the daemon is down
	return slices.Contains(strings.Fields(string(out)), "desktop")
}

func runDesktopCLIStart(ctx context.Context, engine Engine) error {
	args := []string{"desktop", "start"}
	if deadline, ok := ctx.Deadline(); ok {
		secs := max(1, int(time.Until(deadline).Seconds()))
		// `--timeout` takes plain integer seconds (strconv.Atoi), not a duration string.
		args = append(args, "--timeout", strconv.Itoa(secs))
	}
	out, err := desktopCommand(ctx, string(engine), args...).CombinedOutput()
	if err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("%s: %w", msg, err)
		}
		return err
	}
	return nil
}

func hasDesktopApp(ctx context.Context, engine Engine) bool {
	switch runtime.GOOS {
	case "windows":
		return findDockerDesktopExe(engine) != ""
	case "darwin":
		return findDockerApp() != ""
	case "linux":
		return hasDesktopSystemdUnit(ctx)
	default:
		return false
	}
}

func launchDesktopApp(ctx context.Context, engine Engine) error {
	switch runtime.GOOS {
	case "windows":
		exe := findDockerDesktopExe(engine)
		if exe == "" {
			return errors.New("could not find Docker Desktop.exe")
		}
		// Detached without CommandContext so canceling a wait or quitting
		// Tutortop never kills Docker Desktop.
		cmd := exec.Command(exe)
		if err := cmd.Start(); err != nil {
			return err
		}
		// Release the handle; Docker Desktop runs independently.
		_ = cmd.Process.Release()
		return nil
	case "darwin":
		app := findDockerApp()
		if app == "" {
			return errors.New("could not find Docker.app")
		}
		launchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		// -g keeps Tutortop in front; -j starts Docker Desktop hidden.
		return desktopCommand(launchCtx, "open", "-j", "-g", "-a", app).Run()
	case "linux":
		launchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		// --no-block queues activation and returns at once; readiness is
		// tracked by the bounded ping loop so startup can never hang.
		return desktopCommand(launchCtx, "systemctl", "--user", "start", "--no-block", "docker-desktop.service").Run()
	default:
		return errors.New("auto-starting Docker Desktop isn't supported on this OS")
	}
}

func hasDesktopSystemdUnit(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, pingTimeout)
	defer cancel()
	return desktopCommand(ctx, "systemctl", "--user", "cat", "docker-desktop.service").Run() == nil
}

// desktopCommand builds a subprocess bounded by WaitDelay so a spawned child
// that inherits stdout/stderr pipes can't hang Output/CombinedOutput forever
// after ctx cancels.
func desktopCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = cmdWaitDelay
	subproc.HideWindow(cmd)
	return cmd
}

func findDockerDesktopExe(engine Engine) string {
	// Ignore LookPath errors: fall back to standard install locations when the CLI isn't on PATH.
	dockerPath, _ := exec.LookPath(string(engine))
	return firstExistingFile(dockerDesktopExeCandidates(dockerPath, os.Getenv("ProgramFiles"), os.Getenv("LOCALAPPDATA")))
}

func dockerDesktopExeCandidates(dockerPath, programFiles, localAppData string) []string {
	var out []string
	if dockerPath != "" {
		// Standard layout: <root>\resources\bin\docker.exe -> <root>\Docker Desktop.exe.
		root := filepath.Dir(filepath.Dir(filepath.Dir(dockerPath)))
		out = append(out, filepath.Join(root, "Docker Desktop.exe"))
	}
	if programFiles != "" {
		out = append(out, filepath.Join(programFiles, "Docker", "Docker", "Docker Desktop.exe"))
	}
	if localAppData != "" {
		out = append(out, filepath.Join(localAppData, "Programs", "DockerDesktop", "Docker Desktop.exe"))
	}
	return out
}

func findDockerApp() string {
	// Ignore UserHomeDir errors: still check /Applications when home can't be resolved.
	home, _ := os.UserHomeDir()
	return firstExistingDir(dockerAppCandidates(home))
}

func dockerAppCandidates(home string) []string {
	out := []string{"/Applications/Docker.app"}
	if home != "" {
		out = append(out, filepath.Join(home, "Applications", "Docker.app"))
	}
	return out
}

func firstExistingFile(paths []string) string {
	for _, p := range paths {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	return ""
}

func firstExistingDir(paths []string) string {
	for _, p := range paths {
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			return p
		}
	}
	return ""
}
