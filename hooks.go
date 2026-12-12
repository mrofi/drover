package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// HooksConfig holds commands drover runs when something happens to an app or one of its instances. Each is
// a command like the app's own (a list, or a string split like a shell would, without running one: write
// `sh -c '...'` for pipes or variables). Empty: nothing runs.
//
// Two hooks can stop what they come before: a pre_start that fails (non-zero exit, or timeout) counts as the
// instance failing to start, and a pre_rollout that fails calls the rollout off. Every other hook only
// reports: its failure is logged and changes nothing.
type HooksConfig struct {
	// PreStart runs before every start of an instance, restarts after a crash included, in the
	// instance's directory and with its environment. The instance starts only once it exits 0.
	PreStart Command `yaml:"pre_start"`
	// Ready runs once a start of an instance passes its readiness (or health) check and gets traffic.
	Ready Command `yaml:"ready"`
	// Unhealthy runs when a running instance that was healthy fails its health check.
	Unhealthy Command `yaml:"unhealthy"`
	// Healthy runs when an instance that went unhealthy passes its health check again.
	Healthy Command `yaml:"healthy"`
	// Exit runs after the process of an instance ended: a crash, or drover stopping it. A restart after a
	// crash waits for it.
	Exit Command `yaml:"exit"`
	// PreRollout runs before a rollout (upload, rollback, restart, environment change) touches any
	// instance. A failure calls the rollout off.
	PreRollout Command `yaml:"pre_rollout"`
	// PostRollout runs after every instance is on the new version.
	PostRollout Command `yaml:"post_rollout"`
	// RolloutFailed runs after a rollout was called off and the instances were put back.
	RolloutFailed Command `yaml:"rollout_failed"`
	// Timeout of one hook run, after which its process group is killed. Default 30s.
	Timeout time.Duration `yaml:"timeout"`
}

// The events, as DROVER_EVENT gives them.
const (
	evPreStart      = "pre_start"
	evReady         = "ready"
	evUnhealthy     = "unhealthy"
	evHealthy       = "healthy"
	evExit          = "exit"
	evPreRollout    = "pre_rollout"
	evPostRollout   = "post_rollout"
	evRolloutFailed = "rollout_failed"
)

func (h *HooksConfig) command(event string) Command {
	switch event {
	case evPreStart:
		return h.PreStart
	case evReady:
		return h.Ready
	case evUnhealthy:
		return h.Unhealthy
	case evHealthy:
		return h.Healthy
	case evExit:
		return h.Exit
	case evPreRollout:
		return h.PreRollout
	case evPostRollout:
		return h.PostRollout
	case evRolloutFailed:
		return h.RolloutFailed
	}
	return nil
}

// hookRun is one run of a hook: its argv with placeholders already replaced, where and with what it runs.
type hookRun struct {
	event string
	argv  []string
	dir   string
	env   []string
	label string            // [web#0 hook pre_start] or [web hook pre_rollout]
	keep  func(line string) // where its output lines go, besides drover's stdout
}

// run starts the hook and waits for it, its timeout or ctx, whichever comes first. The hook gets its own
// process group, so a timeout also stops what it started.
func (h hookRun) run(ctx context.Context, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, h.argv[0], h.argv[1:]...)
	cmd.Dir, cmd.Env = h.dir, h.env
	out := &prefixWriter{prefix: h.label + " ", keep: h.keep}
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("timed out after %s", timeout)
	}
	return err
}

// hookCtx returns a context that ends when the instance is stopped, so a pre_start does not hold up a shutdown.
func (p *proc) hookCtx() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		select {
		case <-p.stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// hook runs an instance hook with the instance's environment and directory, plus DROVER_EVENT and extra.
// It returns nil when the app has no hook for event.
func (p *proc) hook(ctx context.Context, event string, extra ...string) error {
	words := p.app.cfg.Hooks.command(event)
	if len(words) == 0 {
		return nil
	}
	argv := make([]string, len(words))
	for i, w := range words {
		argv[i] = p.repl.Replace(w)
	}
	env := append(p.environ(), "DROVER_EVENT="+event, "DROVER_RESTARTS="+strconv.FormatInt(p.exits.Load(), 10))
	env = append(env, extra...)
	h := hookRun{event: event, argv: argv, dir: p.workdir, env: env,
		label: "[" + p.label() + " hook " + event + "]", keep: p.keep}
	start := time.Now()
	err := h.run(ctx, p.app.cfg.Hooks.Timeout)
	p.app.metrics.hookRan(event, err == nil)
	if err != nil {
		p.app.logf("instance %d: %s hook failed after %s: %v", p.slot, event, time.Since(start).Round(time.Millisecond), err)
	}
	return err
}

// hookAsync runs an instance hook that only reports, without holding up the caller. App.stop waits for it.
func (p *proc) hookAsync(event string, extra ...string) {
	if len(p.app.cfg.Hooks.command(event)) == 0 {
		return
	}
	p.app.hooks.Add(1)
	go func() {
		defer p.app.hooks.Done()
		_ = p.hook(context.Background(), event, extra...)
	}()
}

// rolloutHook runs an app hook around a rollout. {bin} and {dir} are the target version's; {port} and
// {index} are not replaced, as there is no single instance.
func (a *App) rolloutHook(event, target, from string, extra ...string) error {
	words := a.cfg.Hooks.command(event)
	if len(words) == 0 {
		return nil
	}
	bin, _ := a.store.binPath(target)
	repl := strings.NewReplacer("{bin}", bin, "{dir}", bin)
	argv := make([]string, len(words))
	for i, w := range words {
		argv[i] = repl.Replace(w)
	}
	fileVars, _, _ := a.readEnvFile()
	a.mu.RLock()
	vars := a.instanceEnv(fileVars)
	a.mu.RUnlock()
	var others []string
	if a.envPrefixes != nil {
		others = a.envPrefixes()
	}
	env := baseEnv(os.Environ(), a.cfg.EnvPrefix, others)
	for _, kv := range vars {
		env = append(env, repl.Replace(kv))
	}
	dir := repl.Replace(a.cfg.Dir)
	if a.cfg.folderMode {
		env = append(env, "DROVER_DIR="+bin)
		if dir == "" {
			dir = bin
		}
	}
	env = append(env, "DROVER_APP="+a.cfg.Name, "DROVER_EVENT="+event, "DROVER_VERSION="+target,
		"DROVER_PREVIOUS_VERSION="+from)
	env = append(env, extra...)
	h := hookRun{event: event, argv: argv, dir: dir, env: env, label: "[" + a.cfg.Name + " hook " + event + "]",
		keep: func(line string) { a.logs.add(-1, line) }}
	start := time.Now()
	err := h.run(context.Background(), a.cfg.Hooks.Timeout)
	a.metrics.hookRan(event, err == nil)
	if err != nil {
		a.logf("%s hook failed after %s: %v", event, time.Since(start).Round(time.Millisecond), err)
	}
	return err
}

// exitVars describes how a process ended, for the exit hook.
func exitVars(err error, stopped bool) []string {
	reason := "crash"
	if stopped {
		reason = "stop"
	}
	code, signal := 0, ""
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			signal = signalName(ws.Signal())
		}
	} else if err != nil {
		code = -1
	}
	return []string{"DROVER_EXIT_REASON=" + reason, "DROVER_EXIT_CODE=" + strconv.Itoa(code),
		"DROVER_EXIT_SIGNAL=" + signal}
}

// signalName names a signal the way the config's stop_signal does (TERM, KILL, ...).
func signalName(s syscall.Signal) string {
	for name, sig := range signals {
		if sig == s {
			return name
		}
	}
	return strconv.Itoa(int(s))
}
