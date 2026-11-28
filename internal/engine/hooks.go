package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/IUCLabs/g10kng/internal/config"
	"github.com/IUCLabs/g10kng/internal/logging"
)

const hooksTmpDir = ".hooks"

// hookWaitDelay is how long a hook's process group gets between SIGTERM and
// SIGKILL once its timeout expires or the deploy is cancelled.
var hookWaitDelay = 10 * time.Second

const hookOutputLimit = 64 << 10

// WithPreHooks runs g10kng.pre_hooks as a build step, ordered among other
// steps by option position; it belongs before WithModules.
func WithPreHooks() Option {
	return func(e *Engine) { e.steps = append(e.steps, e.hookStep("pre")) }
}

// WithPostHooks runs g10kng.post_hooks as a build step; it belongs after
// WithModules.
func WithPostHooks() Option {
	return func(e *Engine) { e.steps = append(e.steps, e.hookStep("post")) }
}

func (e *Engine) hookStep(kind string) BuildStep {
	return func(ctx context.Context, b *Build) error {
		hooks := e.cfg.G10kng.PreHooks
		if kind == "post" {
			hooks = e.cfg.G10kng.PostHooks
		}
		if b.Seed || len(hooks) == 0 {
			return nil
		}
		envPath, cleanup, err := e.hookEnvironmentPath(b)
		if err != nil {
			return fmt.Errorf("%s hooks: %w", kind, err)
		}
		defer cleanup()
		vars := map[string]string{
			"env":             b.Env,
			"branch":          b.Branch,
			"sha":             b.SHA,
			"slot":            strconv.Itoa(b.Slot),
			"slot_dir":        b.Dir,
			"source":          b.Source,
			"environmentpath": envPath,
		}
		for _, h := range hooks {
			start := time.Now()
			out, err := runHook(ctx, h, b.Dir, vars)
			took := e.elapsed(start)
			if err != nil {
				e.log.Error("hook failed", "env", b.Env, "slot", b.Slot, "hook", h.Name, "took", took, "err", err, logging.OutputKey, out)
				return fmt.Errorf("%s hook %s: %w", kind, h.Name, err)
			}
			level := slog.LevelDebug
			if took > slowHook {
				level = slog.LevelInfo
			}
			e.log.Log(ctx, level, "hook ran", "env", b.Env, "slot", b.Slot, "hook", h.Name, "took", took)
		}
		return nil
	}
}

// hookEnvironmentPath makes a private environmentpath whose <env> entry links
// to the new slot, so puppet run by a hook resolves the environment to the
// slot being built rather than the one the basedir link still names.
func (e *Engine) hookEnvironmentPath(b *Build) (string, func(), error) {
	parent := filepath.Join(e.dataDir(), hooksTmpDir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", nil, err
	}
	dir, err := os.MkdirTemp(parent, b.Env+"-"+strconv.Itoa(b.Slot)+"-")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	if err := os.Chmod(dir, 0o755); err != nil {
		cleanup()
		return "", nil, err
	}
	link := filepath.Join(dir, b.Env)
	if err := os.Symlink(relTarget(link, b.Dir), link); err != nil {
		cleanup()
		return "", nil, err
	}
	return dir, cleanup, nil
}

func hookReplacer(vars map[string]string) *strings.Replacer {
	var pairs []string
	for k, v := range vars {
		pairs = append(pairs, "{{"+k+"}}", v)
	}
	return strings.NewReplacer(pairs...)
}

// runHook execs the hook without a shell in its own process group, which is
// killed once the hook exits so nothing it started outlives it.
func runHook(ctx context.Context, h config.Hook, dir string, vars map[string]string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, h.Timeout)
	defer cancel()
	r := hookReplacer(vars)
	argv := make([]string, len(h.Command))
	for i, a := range h.Command {
		argv[i] = r.Replace(a)
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = hookEnv(vars)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	pr, pw, err := os.Pipe()
	if err != nil {
		return "", err
	}
	defer func() { _ = pr.Close() }()
	cmd.Stdout, cmd.Stderr = pw, pw
	out := &tailBuffer{limit: hookOutputLimit}
	copied := make(chan struct{})

	var (
		mu   sync.Mutex
		kill *time.Timer
	)
	cmd.Cancel = func() error {
		pgid := cmd.Process.Pid
		mu.Lock()
		kill = time.AfterFunc(hookWaitDelay, func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })
		mu.Unlock()
		return syscall.Kill(-pgid, syscall.SIGTERM)
	}
	cmd.WaitDelay = hookWaitDelay
	err = cmd.Start()
	_ = pw.Close()
	if err != nil {
		return "", err
	}
	go func() {
		_, _ = io.Copy(out, pr)
		close(copied)
	}()
	err = cmd.Wait()
	mu.Lock()
	if kill != nil {
		kill.Stop()
	}
	mu.Unlock()
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	select {
	case <-copied:
	case <-time.After(hookWaitDelay):
		// a child that left the process group can hold the pipe open indefinitely
		_ = pr.Close()
		<-copied
	}
	if err != nil {
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			err = fmt.Errorf("timed out after %s: %w", h.Timeout, err)
		case ctx.Err() != nil:
			err = fmt.Errorf("cancelled: %w", err)
		}
	}
	return out.String(), err
}

func hookEnv(vars map[string]string) []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if scrubbedGitEnv[k] || strings.HasPrefix(k, "G10KNG_") {
			continue
		}
		env = append(env, kv)
	}
	for _, k := range config.HookVars {
		env = append(env, "G10KNG_"+strings.ToUpper(k)+"="+vars[k])
	}
	return env
}

// tailBuffer keeps the last limit bytes written, which is where a failing
// command usually explains itself.
type tailBuffer struct {
	mu        sync.Mutex
	limit     int
	buf       []byte
	truncated bool
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.limit; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
		t.truncated = true
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.truncated {
		return "[truncated]..." + string(t.buf)
	}
	return string(t.buf)
}
