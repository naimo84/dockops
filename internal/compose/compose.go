// Package compose drives the docker compose CLI to bring stacks up and
// down. It builds explicit, deterministic command lines — project name from
// the stack name, one -f per compose file, one --env-file — and never lets
// running state drive deployments; change detection is the stack hash's job
// (internal/hash). Two exceptions read instead of write: the service filter,
// where the compose files' own service names (desired, not running, state)
// materialize "all but ignored" as positional arguments, and the Ps* methods
// (ps.go), which inspect running containers solely for the GET /status
// monitoring endpoint (internal/webhook).
package compose

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/local/dockops/internal/config"
)

// defaultBinary is used when New is called with an empty binary name.
const defaultBinary = "docker"

// maxErrorOutput bounds how much command output is embedded into an error
// message or log entry (same limit as internal/git).
const maxErrorOutput = 512

// Command deadlines. The reconcile loop is single-threaded: one docker call
// that never returns (a registry that stalls a pull, a wedged daemon) would
// stop every later pass, so every call gets a deadline on top of the
// caller's context. Changing calls (up, down, pull, restart, tag) may
// legitimately take long — large images, slow stop timeouts — reads (config,
// ps, inspect) must not.
const (
	defaultChangeTimeout = 30 * time.Minute
	defaultReadTimeout   = 2 * time.Minute
	// commandWaitDelay bounds how long a killed command may hold its output
	// pipes open (a child process docker spawned) before Wait gives up.
	commandWaitDelay = 10 * time.Second
)

// Executor runs docker compose commands for stacks.
type Executor struct {
	binary string
	logger *slog.Logger
	// changeTimeout and readTimeout are the per-command deadlines (see the
	// defaults above); tests shorten them.
	changeTimeout time.Duration
	readTimeout   time.Duration
	// selfContainer is the name (or ID) of the agent's own container, used to
	// read the mount mappings that translate container paths into the
	// daemon's namespace (see bindOverrideArgs). Empty means "runs on the
	// host": no translation, container paths are already host paths.
	selfContainer string
}

// New creates an Executor invoking binary ("docker" when empty). A nil
// logger falls back to slog.Default(). The binary is not resolved here — a
// missing binary surfaces at the first Up/Down with the exec error.
func New(logger *slog.Logger, binary string) *Executor {
	if binary == "" {
		binary = defaultBinary
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Executor{binary: binary, logger: logger, changeTimeout: defaultChangeTimeout, readTimeout: defaultReadTimeout}
}

// command builds the exec.Cmd of one docker call with its deadline: the
// caller's context, bounded by timeout. The returned cancel must be called.
func (e *Executor) command(ctx context.Context, timeout time.Duration, args []string) (*exec.Cmd, context.Context, context.CancelFunc) {
	if timeout <= 0 {
		timeout = defaultReadTimeout
	}
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	cmd := exec.CommandContext(cmdCtx, e.binary, args...)
	// docker runs compose as a plugin child process: killing only the
	// docker process would leave the plugin running (and holding the output
	// pipes). The command gets its own process group, and cancellation
	// kills the whole group — the same pattern as the hook engine.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
			return err
		}
		return nil
	}
	cmd.WaitDelay = commandWaitDelay
	return cmd, cmdCtx, cancel
}

// deadlineError turns a command failure caused by its own deadline (not the
// caller's cancellation) into an error that says so; other errors pass.
func deadlineError(cmdCtx, ctx context.Context, timeout time.Duration, command string, err error) error {
	if errors.Is(cmdCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		return fmt.Errorf("docker %s: timed out after %s: %w", command, timeout, err)
	}
	return nil
}

// WithSelfContainer returns a copy of the executor that knows the name (or ID)
// of the agent's own container. With it, deploys rewrite relative bind sources
// to absolute host paths (see bindOverrideArgs); without it the container paths
// are passed through unchanged, which is correct when dockops runs on the host
// and wrong when it runs in a container.
func (e *Executor) WithSelfContainer(name string) *Executor {
	copy := *e
	copy.selfContainer = name
	return &copy
}

// UpOptions tunes a stack deploy (Executor.Up).
type UpOptions struct {
	// ForceRecreate recreates every selected container even when compose
	// sees no change in its model. The reconciler sets it when one of the
	// stack's restart_files changed: files the services read at startup
	// (a bind-mounted static config) are invisible to compose's own change
	// detection.
	ForceRecreate bool
}

// Up brings the stack up detached:
//
//	<binary> compose -p <stack.Name> [-f <file> ...] [--profile p ...]
//	         --env-file <envFile> up -d --remove-orphans [service ...]
//
// The explicit -p makes project names deterministic (stack name instead of
// a directory-derived default). One -f is passed per compose file — either
// the multi-file compose_files configuration or the single compose_file —
// in their configured order (compose merge rules apply, later files win).
// Profiles are appended in their configured order; the service filter
// (services minus ignore_services, see UpServices) yields the positional
// service arguments — docker compose takes them without a preceding "--".
//
// opts.ForceRecreate appends --force-recreate (restart_files changed).
func (e *Executor) Up(ctx context.Context, stack config.Stack, stackDir, envFile string, opts UpOptions) error {
	services, err := UpServices(stack, stackDir)
	if err != nil {
		return err
	}
	fileArgs, bindCleanup, err := e.bindOverrideArgs(ctx, RequestFor(stack, stackDir), envFile)
	if err != nil {
		return err
	}
	defer bindCleanup()
	args, err := upSpec{
		project:       stack.Name,
		fileArgs:      fileArgs,
		stackDir:      stackDir,
		profiles:      stack.Profiles,
		envFile:       envFile,
		forceRecreate: opts.ForceRecreate,
	}.args()
	if err != nil {
		return err
	}
	return e.run(ctx, append(args, services...))
}

// bindOverrideFilePattern names the generated bind override in the stack
// directory. A file rather than a temp dir on purpose: the name tells an
// operator where a source came from, and a crashed agent leaves an artifact
// that is obviously dockops's own (the same reasoning as the rollback
// override). It is rewritten on every deploy and removed afterwards.
const bindOverrideFilePattern = "dockops-binds-%s.yaml"

// bindOverrideTempName is the file the override is written to first and then
// renamed over its final name. A torn -f file would fail the compose call, and
// the deploy helper runs the same code on a shared volume.
func bindOverrideTempName(path string) string { return path + ".tmp" }

// bindOverrideArgs returns the -f arguments for a deploy: the stack's compose
// files, followed by a generated override that rewrites relative bind sources
// to absolute host paths (see binds.go) when there is anything to rewrite.
//
// The daemon resolves the paths in a compose file in its own namespace; a
// relative source would point into the container-only stack directory and
// silently mount an empty directory. The override makes the source explicit.
// Cleanup removes the generated file again — it must not look like part of
// the stack on the next pass (the checkout is cleaned, a stale file would
// confuse the hash and the operator alike).
func (e *Executor) bindOverrideArgs(ctx context.Context, req Request, envFile string) ([]string, func(), error) {
	stackDir := req.StackDir
	fileArgs := req.fileArgs()
	cleanup := func() {}
	files := req.ComposeFiles
	resolved := make([]string, 0, len(files))
	for _, f := range files {
		if !filepath.IsAbs(f) {
			f = filepath.Join(stackDir, f)
		}
		resolved = append(resolved, f)
	}
	// Own mounts are read lazily per deploy (one docker inspect per deploy,
	// not per pass): the mapping only changes when the agent container is
	// recreated, and a failed lookup must not keep a stack undeployed — it
	// only means "no translation available" (host mode keeps the container
	// path).
	var roots []BindRoot
	if name := e.selfContainer; name != "" {
		var err error
		roots, err = e.OwnMounts(ctx, name)
		if err != nil {
			e.logger.Warn("bind override: cannot read the agent's own mounts; relative bind sources stay container paths",
				"stack", req.Project, "error", err.Error())
		}
	}
	env, err := EnvLookup(envFile)
	if err != nil {
		return nil, cleanup, fmt.Errorf("stack %s: %w", req.Project, err)
	}
	raw, count, err := RewriteRelativeBindsEnv(resolved, stackDir, roots, env)
	if err != nil {
		return nil, cleanup, fmt.Errorf("stack %s: %w", req.Project, err)
	}
	if count == 0 {
		return fileArgs, cleanup, nil
	}
	path := filepath.Join(stackDir, fmt.Sprintf(bindOverrideFilePattern, req.Project))
	tmp := bindOverrideTempName(path)
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return nil, cleanup, fmt.Errorf("stack %s: write bind override: %w", req.Project, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return nil, cleanup, fmt.Errorf("stack %s: write bind override: %w", req.Project, err)
	}
	e.logger.Info("bind override: rewrote relative bind sources to host paths",
		"stack", req.Project, "file", path, "sources", count)
	return append(fileArgs, "-f", path), func() {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			e.logger.Warn("bind override: remove failed", "stack", req.Project, "file", path, "error", err.Error())
		}
	}, nil
}

// Pull fetches the images of the named services (the whole project for an
// empty list):
//
//	<binary> compose -p <project> [-f <file> ...] pull [service ...]
//
// It only fills the local image cache — nothing is recreated, so a pull
// cannot break a running stack. The pull is the first step of the phase-11
// apply path; the services are passed positionally so a 20-service stack does
// not pull 20 images to update one.
func (e *Executor) Pull(ctx context.Context, req Request, services []string) error {
	if req.Project == "" {
		return fmt.Errorf("docker compose pull: project name must not be empty")
	}
	args := []string{"compose", "-p", req.Project}
	args = append(args, req.fileArgs()...)
	args = append(args, "pull")
	args = append(args, services...)
	return e.run(ctx, args)
}

// UpOverride brings selected services up with additional compose files
// appended after the stack's own files (compose merge rules: the later file
// wins), recreating those services only:
//
//	<binary> compose -p <project> [-f <file> ...] [-f <override> ...]
//	         up -d --remove-orphans --no-deps [service ...]
//
// It is the write path of the phase-11 apply step, where Up's inputs are not
// available: the caller has a Request (project, stack dir, compose files) and
// a generated override file rather than a full stack. Decisions where the
// briefing is silent, all conservative and documented here:
//   - --no-deps is always part of this path. The apply step recreates exactly
//     the services whose image moved; without --no-deps compose would also
//     restart their dependencies, turning a one-image update into a stack
//     restart (and a rollback into two).
//   - no --profile flags: profiles widen the deploy set (Up needs them for
//     ignore_services' "all but these"), while this path always names its
//     services explicitly.
//   - no --env-file: the caller has no shm env file outside a deployment.
//     compose reads the stack directory's generated .env instead, which the
//     deployment wrote from the same merged environment (env.WriteStackEnv)
//     and which deliberately outlives a successful deploy.
func (e *Executor) UpOverride(ctx context.Context, req Request, extraFiles []string, services []string) error {
	if req.Project == "" {
		return fmt.Errorf("docker compose up: project name must not be empty")
	}
	// The recreate needs the same bind translation as a deploy: without it a
	// relative source like ./config.yaml is resolved in the daemon's
	// namespace, where the container-only stack dir does not exist, and the
	// daemon mounts an empty directory instead (flows, 2026-11-28).
	fileArgs, bindCleanup, err := e.bindOverrideArgs(ctx, req, filepath.Join(req.StackDir, ".env"))
	if err != nil {
		return err
	}
	defer bindCleanup()
	args, err := upSpec{
		project:       req.Project,
		fileArgs:      fileArgs,
		overrideFiles: extraFiles,
		stackDir:      req.StackDir,
		noDeps:        true,
	}.args()
	if err != nil {
		return err
	}
	return e.run(ctx, append(args, services...))
}

// Restart restarts the containers of an already deployed stack:
//
//	<binary> compose -p <stack.Name> [-f <file> ...] [--env-file <envFile>]
//	         restart
//
// It is deliberately only restart: no pull, no up, no recreate. The
// containers keep their configuration, the stack hash and the state stay
// untouched — restart is the operator's fix for wedged containers, not a
// deployment. One -f per compose file in configured order (the merged
// configuration compose validates against), --env-file only when the caller
// has one: outside a deployment the generated <stackDir>/.env is the only
// env file, and a stack that never deployed has none (see
// reconciler.Reconciler.Restart). Profiles and the service filter stay out of
// the command line: restart acts on the containers that exist, not on the
// desired service set.
func (e *Executor) Restart(ctx context.Context, stack config.Stack, stackDir, envFile string) error {
	if stack.Name == "" {
		return fmt.Errorf("docker compose restart: project name must not be empty")
	}
	args := []string{"compose", "-p", stack.Name}
	args = append(args, composeFileArgs(stack, stackDir)...)
	if envFile != "" {
		args = append(args, "--env-file", envFile)
	}
	args = append(args, "restart")
	return e.run(ctx, args)
}

// upSpec is the argument recipe of one compose up invocation. Up and
// UpOverride fill it from their respective inputs and share args(), so the
// two command lines cannot drift apart (same flags, same order).
type upSpec struct {
	// project is the compose project name (-p).
	project string
	// fileArgs are the resolved -f pairs of the stack's compose files, in
	// configured order.
	fileArgs []string
	// overrideFiles are additional compose files, appended after the stack
	// files so their values win; relative entries resolve against stackDir.
	overrideFiles []string
	stackDir      string
	// profiles are passed as --profile in their configured order.
	profiles []string
	// envFile is passed as --env-file when set.
	envFile string
	// noDeps adds --no-deps (targeted recreation, see UpOverride).
	noDeps bool
	// forceRecreate adds --force-recreate (see UpOptions).
	forceRecreate bool
}

// args assembles the command line up to (not including) the positional
// services.
func (s upSpec) args() ([]string, error) {
	if s.project == "" {
		return nil, fmt.Errorf("docker compose up: project name must not be empty")
	}
	args := []string{"compose", "-p", s.project}
	args = append(args, s.fileArgs...)
	for _, file := range s.overrideFiles {
		if file == "" {
			return nil, fmt.Errorf("docker compose up: override file of project %s must not be empty", s.project)
		}
		if !filepath.IsAbs(file) {
			file = filepath.Join(s.stackDir, file)
		}
		args = append(args, "-f", file)
	}
	for _, profile := range s.profiles {
		args = append(args, "--profile", profile)
	}
	if s.envFile != "" {
		args = append(args, "--env-file", s.envFile)
	}
	args = append(args, "up", "-d", "--remove-orphans")
	if s.noDeps {
		args = append(args, "--no-deps")
	}
	if s.forceRecreate {
		args = append(args, "--force-recreate")
	}
	return args, nil
}

// UpArgs assembles the compose up command line of a Request without running
// it:
//
//	compose -p <project> [-f <file> ...] [--profile p ...]
//	        [--env-file <env>] up -d --remove-orphans [--no-deps] [service ...]
//
// It exists for the detached helper (phase 13): a deploy plan is a Request
// plus profiles, an env file and a service list, and the helper must build
// exactly the command line that Up would have built in-process. Sharing
// upSpec keeps the flag set in one place instead of a second, quietly
// drifting list in the helper.
//
// noDeps is part of the caller's intent, not a default: the phase-12 image
// move recreates named services only (--no-deps), a phase-13 deploy is a
// normal full up of the stack and must resolve its dependencies.
func UpArgs(req Request, profiles []string, envFile string, noDeps bool, services []string) ([]string, error) {
	args, err := upSpec{
		project:  req.Project,
		fileArgs: req.fileArgs(),
		stackDir: req.StackDir,
		profiles: profiles,
		envFile:  envFile,
		noDeps:   noDeps,
	}.args()
	if err != nil {
		return nil, err
	}
	return append(args, services...), nil
}

// Down stops and removes the stack (used for pruning removed stacks):
//
//	<binary> compose -p <stack.Name> [-f <file> ...] --env-file <envFile>
//	         down --remove-orphans
//
// envFile is passed so variable interpolation in the compose file resolves
// identically to Up; profiles and services are irrelevant for teardown.
func (e *Executor) Down(ctx context.Context, stack config.Stack, stackDir, envFile string) error {
	args := []string{"compose", "-p", stack.Name}
	args = append(args, composeFileArgs(stack, stackDir)...)
	args = append(args, "--env-file", envFile, "down", "--remove-orphans")
	return e.run(ctx, args)
}

// DownProject tears a project down by name only, without a compose file:
//
//	<binary> compose -p <project> down --remove-orphans
//
// It is the prune fallback for stacks whose definition (and with it the
// compose file and checkout directory) has disappeared; only the project
// name — which docker compose derives its resource labels from — is still
// known. Depending on the docker compose version this may fail (some
// versions insist on a compose file even for teardown); the caller logs and
// retries on the next pass.
func (e *Executor) DownProject(ctx context.Context, project string) error {
	return e.run(ctx, []string{"compose", "-p", project, "down", "--remove-orphans"})
}

// composeFileArgs returns the -f arguments for every compose file of the
// stack, in order: the effective file list (multi-file compose_files
// configuration, resolved absolute by the config loader) or the single
// ComposeFile, each joined below stackDir when relative (hand-constructed
// stacks may carry relative paths).
func composeFileArgs(stack config.Stack, stackDir string) []string {
	return resolveComposeFileArgs(stack.EffectiveComposeFiles(), stackDir)
}

// resolveComposeFileArgs is the file-list half of composeFileArgs, shared
// with the read-only Request of the image update check (images.go).
func resolveComposeFileArgs(files []string, stackDir string) []string {
	args := make([]string, 0, len(files)*2)
	for _, f := range files {
		if !filepath.IsAbs(f) {
			f = filepath.Join(stackDir, f)
		}
		args = append(args, "-f", f)
	}
	return args
}

// UpServices returns the positional service arguments for compose up:
// docker compose has no native exclude flag, so ignore_services is
// materialized as a set difference here.
//
//	services set       → services minus ignore_services
//	services unset, no ignore → nil (deploy every service)
//	services unset, ignore set → every service name of the compose files
//	                           minus ignore_services
//
// A result that would deploy nothing is an error — passing no positional
// argument would silently deploy everything, the exact opposite of the
// configured filter.
//
// Exported since phase 13: the deploy hand-over writes the very list into
// the helper plan, and rebuilding the filter next to it would let the two
// drift apart (a plan that misses ignore_services would start what the
// agent deliberately kept down).
func UpServices(stack config.Stack, stackDir string) ([]string, error) {
	if len(stack.Services) > 0 {
		effective := config.ExcludeServices(stack.Services, stack.IgnoreServices)
		if len(effective) == 0 {
			return nil, fmt.Errorf("stack %s: every configured service is in ignore_services: %v", stack.Name, stack.Services)
		}
		return effective, nil
	}
	if len(stack.IgnoreServices) == 0 {
		return nil, nil
	}
	all, err := composeServiceNames(stack, stackDir)
	if err != nil {
		return nil, fmt.Errorf("stack %s: resolve ignore_services: %w", stack.Name, err)
	}
	effective := config.ExcludeServices(all, stack.IgnoreServices)
	if len(effective) == 0 {
		return nil, fmt.Errorf("stack %s: ignore_services covers every service of the compose files: %v", stack.Name, all)
	}
	return effective, nil
}

// composeServiceNames parses the top-level services mapping of every
// compose file and returns the union of the service names, sorted. docker
// compose itself merges the files; only the names are needed here.
//
// Conservative decisions: "all services" means every top-level services key
// across all files — whether a service actually starts also depends on its
// profiles, which stays compose's business — and a file whose parsing fails
// is an error (docker compose would reject it too, with a worse message).
func composeServiceNames(stack config.Stack, stackDir string) ([]string, error) {
	seen := make(map[string]struct{})
	var names []string
	for _, f := range stack.EffectiveComposeFiles() {
		if !filepath.IsAbs(f) {
			f = filepath.Join(stackDir, f)
		}
		raw, err := os.ReadFile(f)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", f, err)
		}
		var doc struct {
			Services map[string]any `yaml:"services"`
		}
		// Non-strict decoding on purpose: only the top-level service names
		// are of interest, the rest of the document is compose's to parse.
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			return nil, fmt.Errorf("parse %s: %w", f, err)
		}
		for name := range doc.Services {
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names, nil
}

// run executes the composed command line, logs it with its combined output
// and returns an error embedding the command and a bounded output excerpt
// when it fails.
func (e *Executor) run(ctx context.Context, args []string) error {
	cmd, cmdCtx, cancel := e.command(ctx, e.changeTimeout, args)
	defer cancel()
	out, err := cmd.CombinedOutput()
	command := strings.Join(args, " ")
	if err != nil {
		e.logger.Error("docker compose command failed",
			"command", command, "error", err.Error(), "output", snippet(out))
		if derr := deadlineError(cmdCtx, ctx, e.changeTimeout, command, err); derr != nil {
			return fmt.Errorf("%w%s", derr, outputSuffix(out))
		}
		return fmt.Errorf("docker %s: %w%s", command, err, outputSuffix(out))
	}
	e.logger.Info("docker compose command finished", "command", command, "output", snippet(out))
	return nil
}

// outputSuffix renders command output for an error message, bounded to
// maxErrorOutput bytes; empty output yields an empty suffix.
func outputSuffix(out []byte) string {
	s := strings.TrimSpace(string(out))
	if s == "" {
		return ""
	}
	if len(s) > maxErrorOutput {
		s = s[:maxErrorOutput] + "..."
	}
	return ": " + s
}

// snippet bounds log output to maxErrorOutput bytes.
func snippet(out []byte) string {
	s := strings.TrimSpace(string(out))
	if len(s) > maxErrorOutput {
		s = s[:maxErrorOutput] + "..."
	}
	return s
}

// UpArgsWithOverrides is UpArgs with additional compose files appended after
// the stack's own files (overrideFiles), used by the phase-13 deploy helper to
// pass the generated bind override (and, on a rollback, the image pin).
func UpArgsWithOverrides(req Request, overrideFiles []string, profiles []string, envFile string, noDeps bool, services []string) ([]string, error) {
	args, err := upSpec{
		project:       req.Project,
		fileArgs:      req.fileArgs(),
		overrideFiles: overrideFiles,
		stackDir:      req.StackDir,
		profiles:      profiles,
		envFile:       envFile,
		noDeps:        noDeps,
	}.args()
	if err != nil {
		return nil, err
	}
	return append(args, services...), nil
}
