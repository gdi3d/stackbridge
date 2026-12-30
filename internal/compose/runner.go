package compose

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"stackbridge/internal/config"
	"stackbridge/internal/state"
)

type Runner struct {
	Settings     config.Settings
	Audit        state.Audit
	Provider     string
	ProjectRoots []string
	podmanSocket string
	Trace        func(project string, argv []string, output *Output, duration time.Duration)
}

type Output struct {
	Text, Stdout       string
	Code               int
	Timeout, Truncated bool
}

type outputBuffer struct {
	mu               sync.Mutex
	combined, stdout []byte
	limit            int
	truncated        bool
	log              io.Writer
}

type stream struct {
	buffer *outputBuffer
	stdout bool
}

func (s stream) Write(data []byte) (int, error) {
	b := s.buffer
	b.mu.Lock()
	defer b.mu.Unlock()
	remain := b.limit - len(b.combined)
	b.combined = append(b.combined, data[:min(len(data), remain)]...)
	if s.stdout {
		b.stdout = append(b.stdout, data[:min(len(data), b.limit-len(b.stdout))]...)
	}
	b.truncated = b.truncated || len(data) > remain
	if b.log != nil {
		_, _ = b.log.Write(data)
	}
	return len(data), nil
}

func withinAny(path string, roots []string) bool {
	return slices.ContainsFunc(roots, func(root string) bool { return root != "" && config.Within(root, path) })
}

func commandDirs(path string, blocked []string, commands ...string) []string {
	var dirs []string
	entries := filepath.SplitList(path)
	if runtime.GOOS == "darwin" {
		entries = append(entries, "/opt/homebrew/bin", "/usr/local/bin", "/opt/local/bin", "/opt/bin", "/usr/bin", "/bin")
	}
	for _, entry := range entries {
		if !filepath.IsAbs(entry) {
			continue
		}
		dir, err := filepath.EvalSymlinks(entry)
		if err != nil || withinAny(dir, blocked) || strings.ContainsRune(dir, os.PathListSeparator) {
			continue
		}
		// Compose providers can look up the engine again through their inherited PATH.
		if slices.ContainsFunc(commands, func(name string) bool {
			target, err := filepath.EvalSymlinks(filepath.Join(dir, filepath.Base(name)))
			return err == nil && withinAny(target, blocked)
		}) {
			continue
		}
		if info, err := os.Stat(dir); err == nil && info.IsDir() && info.Mode().Perm()&0022 == 0 && !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

func executable(name string, dirs, blocked []string) (string, error) {
	if filepath.IsAbs(name) {
		path, err := filepath.EvalSymlinks(name)
		if err != nil {
			return "", err
		}
		if withinAny(path, blocked) {
			return "", fmt.Errorf("executable %q resolves inside a shared folder or project", name)
		}
		return name, nil
	}
	if filepath.Base(name) != name || name == "." {
		return "", errors.New("command must be an absolute path or a name on the host PATH")
	}
	for _, dir := range dirs {
		path := filepath.Join(dir, name)
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil || withinAny(resolved, blocked) {
			continue
		}
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
			return path, nil
		}
	}
	return "", fmt.Errorf("executable %q not found on the usable host PATH; check its location with command -v %s", name, name)
}

func (r Runner) executable(name string, blocked []string) (string, []string, error) {
	dirs := commandDirs(os.Getenv("PATH"), blocked, r.Settings.Engine, name, "docker", "podman", "docker-compose", "podman-compose")
	target, err := executable(name, dirs, blocked)
	return target, dirs, err
}

// ComposeCommand returns the selected command with the executable's absolute path.
func (r Runner) ComposeCommand() ([]string, error) {
	command := slices.Clone(r.Settings.Compose)
	if len(command) == 0 {
		return nil, errors.New("no Compose command selected")
	}
	target, _, err := r.executable(command[0], append(slices.Clone(r.ProjectRoots), r.Settings.Shared))
	if err != nil {
		return nil, err
	}
	command[0] = target
	return command, nil
}

func (r Runner) run(ctx context.Context, dir, project string, argv, extra []string, limit int) (Output, error) {
	return r.runLogged(ctx, dir, project, argv, extra, limit, nil)
}

func (r Runner) runLogged(ctx context.Context, dir, project string, argv, extra []string, limit int, log io.Writer) (Output, error) {
	lock, err := r.commandLock(ctx)
	if err != nil {
		return Output{Code: -1, Timeout: errors.Is(err, context.DeadlineExceeded)}, err
	}
	defer lock.Close()
	started := time.Now()
	if err := r.Audit.Log("command-start", project, map[string]any{"argv": argv}); err != nil {
		return Output{Code: -1}, err
	}
	if r.Trace != nil {
		r.Trace(project, argv, nil, 0)
	}
	blocked := append(slices.Clone(r.ProjectRoots), r.Settings.Shared)
	if project != "" {
		blocked = append(blocked, dir)
	}
	target, dirs, err := r.executable(argv[0], blocked)
	output := Output{Code: -1}
	if err == nil {
		cmd := exec.CommandContext(ctx, target, argv[1:]...)
		cmd.Dir = dir
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error {
			if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			} else {
				return err
			}
		}
		cmd.WaitDelay = 2 * time.Second
		if len(dirs) == 0 {
			// An empty PATH entry may cause a subprocess to search its working directory.
			dirs = []string{os.DevNull}
		}
		cmd.Env = []string{"PATH=" + strings.Join(dirs, string(os.PathListSeparator))}
		// Podman on macOS uses the host's TMPDIR to find its forwarded API socket.
		for _, name := range []string{"HOME", "USER", "LANG", "TMPDIR", "XDG_RUNTIME_DIR", "CONTAINER_HOST", "DOCKER_HOST"} {
			if value, ok := os.LookupEnv(name); ok {
				cmd.Env = append(cmd.Env, name+"="+value)
			}
		}
		cmd.Env = append(cmd.Env, extra...)
		buffer := outputBuffer{limit: limit, log: log}
		cmd.Stdout, cmd.Stderr = stream{&buffer, true}, stream{&buffer, false}
		err = cmd.Run()
		output.Text, output.Stdout = string(buffer.combined), string(buffer.stdout)
		output.Truncated = buffer.truncated
		output.Timeout = errors.Is(ctx.Err(), context.DeadlineExceeded)
		if cmd.ProcessState != nil {
			output.Code = cmd.ProcessState.ExitCode()
		}
		if output.Truncated {
			const note = "\n[output truncated]"
			output.Text = output.Text[:max(0, len(output.Text)-len(note))] + note
		}
	}
	if auditErr := r.Audit.Log("command", project, map[string]any{
		"argv": argv, "exit_code": output.Code, "duration_ms": time.Since(started).Milliseconds(), "timeout": output.Timeout,
	}); auditErr != nil {
		err = errors.Join(err, auditErr)
	}
	if r.Trace != nil {
		r.Trace(project, argv, &output, time.Since(started))
	}
	return output, err
}

func (r Runner) commandLock(ctx context.Context) (*os.File, error) {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		lock, err := state.Lock(filepath.Join(r.Settings.State, "command.lock"), true)
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return lock, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

func (r Runner) Engine(ctx context.Context, project config.Project, args ...string) (Output, error) {
	return r.run(ctx, project.Dir, project.Name, r.engineArgs(args...), nil, r.Settings.MaxOutput)
}

func (r Runner) Inspect(ctx context.Context, project config.Project, args ...string) (Output, error) {
	return r.run(ctx, project.Dir, project.Name, r.engineArgs(args...), nil, 32<<20)
}

func (r Runner) engineArgs(args ...string) []string {
	command := []string{r.Settings.Engine}
	if r.podmanSocket != "" {
		command = append(command, "--url="+r.podmanSocket)
	}
	return append(command, args...)
}

func (r Runner) composeEnv() []string {
	env := []string{"COMPOSE_PROFILES="}
	if r.podmanSocket != "" {
		env = append(env, "DOCKER_HOST="+r.podmanSocket, "DOCKER_BUILDKIT=0")
	}
	return env
}

func (r Runner) Detect(ctx context.Context) (Runner, error) {
	if len(r.Settings.Compose) > 0 {
		command := r.Settings.Compose
		name := filepath.Base(command[0])
		if r.Settings.Engine == "podman" && (name == "docker-compose" ||
			name == "docker" && len(command) > 1 && command[1] == "compose") {
			socket, err := r.findPodmanSocket(ctx)
			if err != nil {
				return r, err
			}
			r.podmanSocket = socket
		}
		return r.detectProvider(ctx)
	}

	candidates := []struct {
		engine       string
		command      []string
		directPodman bool
	}{
		{"docker", []string{"docker-compose"}, false},
		{"podman", []string{"docker-compose"}, true},
		{"docker", []string{"docker", "compose"}, false},
		{"podman", []string{"docker", "compose"}, true},
		{"podman", []string{"podman", "compose"}, false},
	}
	var failures []error
	engineErrors := make(map[string]error)
	getPodmanSocket := sync.OnceValues(func() (string, error) {
		return r.findPodmanSocket(ctx)
	})
	for _, candidate := range candidates {
		if configured := r.Settings.Engine; configured != "" && configured != "auto" && configured != candidate.engine {
			continue
		}
		attempt := r
		attempt.Settings.Engine, attempt.Settings.Compose = candidate.engine, candidate.command
		detected, err := attempt.detectProvider(ctx)
		if err == nil {
			err = detected.verifyComposeConfig(ctx)
		}
		if err == nil && candidate.directPodman {
			detected.podmanSocket, err = getPodmanSocket()
		} else if err == nil {
			var probed bool
			err, probed = engineErrors[candidate.engine]
			if !probed {
				_, err = detected.run(ctx, "/", "", []string{candidate.engine, "info"}, nil, 64<<10)
				if err != nil {
					err = fmt.Errorf("%s engine is not reachable: %w", candidate.engine, err)
				}
				engineErrors[candidate.engine] = err
			}
		}
		if err == nil {
			err = detected.verifyComposeConnection(ctx)
		}
		if err == nil {
			return detected, nil
		}
		failures = append(failures, fmt.Errorf("%s with %s: %w", strings.Join(candidate.command, " "), candidate.engine, err))
	}
	return r, fmt.Errorf("no usable Compose command: %w", errors.Join(failures...))
}

// Verify tests an explicitly selected command before a developer saves it.
func (r Runner) Verify(ctx context.Context) error {
	if err := r.verifyComposeConfig(ctx); err != nil {
		return err
	}
	_, err := r.run(ctx, "/", "", r.engineArgs("info"), nil, 64<<10)
	if err != nil {
		return fmt.Errorf("%s engine is not reachable: %w", r.Settings.Engine, err)
	}
	return r.verifyComposeConnection(ctx)
}

func (r Runner) verifyComposeConnection(ctx context.Context) error {
	if r.Provider == "docker-compose" {
		args := append(slices.Clone(r.Settings.Compose), "ls", "--format", "json")
		output, err := r.run(ctx, "/", "", args, r.composeEnv(), 64<<10)
		if err != nil {
			return fmt.Errorf("Compose cannot reach the engine: %w: %s", err, strings.TrimSpace(output.Text))
		}
	}
	return nil
}

func (r Runner) verifyComposeConfig(ctx context.Context) error {
	if r.Provider == "docker-compose" {
		args := append(slices.Clone(r.Settings.Compose), "config", "--help")
		out, err := r.run(ctx, "/", "", args, r.composeEnv(), 64<<10)
		if err != nil || out.Truncated || !strings.Contains(out.Stdout, "--format") ||
			!strings.Contains(out.Stdout, "--no-env-resolution") {
			return errors.New("Compose does not support config --format and --no-env-resolution")
		}
	}
	return nil
}

func (r Runner) detectProvider(ctx context.Context) (Runner, error) {
	args := append(append([]string{}, r.Settings.Compose...), "version")
	output, err := r.run(ctx, "/", "", args, r.composeEnv(), 64<<10)
	if err != nil && strings.HasSuffix(r.Settings.Compose[0], "podman-compose") {
		args[len(args)-1] = "--version"
		output, err = r.run(ctx, "/", "", args, r.composeEnv(), 64<<10)
	}
	if err != nil {
		return r, fmt.Errorf("detect Compose provider: %w: %s", err, output.Text)
	}
	version := strings.ToLower(output.Stdout)
	switch {
	case strings.Contains(version, "podman-compose"), strings.Contains(version, "podman_compose"):
		r.Provider = "podman-compose"
	case strings.Contains(version, "docker compose"), strings.Contains(version, "docker-compose"):
		r.Provider = "docker-compose"
	default:
		return r, errors.New("unable to identify Compose provider")
	}
	return r, nil
}
