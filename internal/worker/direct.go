package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/joho/godotenv"
	"github.com/warpdotdev/oz-agent-worker/internal/log"
	"github.com/warpdotdev/oz-agent-worker/internal/metrics"
	tasklogs "github.com/warpdotdev/oz-agent-worker/internal/tasktelemetry/log"
	"github.com/warpdotdev/oz-agent-worker/internal/tasktelemetry/tracing"
	"github.com/warpdotdev/oz-agent-worker/internal/types"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const defaultWorkspaceRoot = "/var/lib/oz/workspaces"

// directBackendTypeName is the value this backend reports for OZ_WORKER_BACKEND.
const directBackendTypeName = "direct"

func directSetupEnvVars(workspaceDir, taskID, environmentFile string) []string {
	return concatEnvVars(
		workspaceRootEnvVars(workspaceDir),
		workerBackendEnvVars(directBackendTypeName),
		runIDEnvVars(taskID),
		environmentFileEnvVars(environmentFile),
	)
}

func directTeardownEnvVars(workspaceDir, gitConfigPath, taskID string) []string {
	return concatEnvVars(
		workspaceRootEnvVars(workspaceDir),
		[]string{fmt.Sprintf("GIT_CONFIG_GLOBAL=%s", gitConfigPath)},
		workerBackendEnvVars(directBackendTypeName),
		runIDEnvVars(taskID),
	)
}

func prewarmedSandboxIDEnvVars(sandboxID string) []string {
	return []string{fmt.Sprintf("WARP_PREWARMED_SANDBOX_ID=%s", sandboxID)}
}

func directStandbySetupEnvVars(workspaceDir, sandboxID, environmentFile string) []string {
	return concatEnvVars(
		workspaceRootEnvVars(workspaceDir),
		workerBackendEnvVars(directBackendTypeName),
		prewarmedSandboxIDEnvVars(sandboxID),
		environmentFileEnvVars(environmentFile),
	)
}

func directStandbyTeardownEnvVars(workspaceDir, gitConfigPath, sandboxID string) []string {
	return concatEnvVars(
		workspaceRootEnvVars(workspaceDir),
		[]string{fmt.Sprintf("GIT_CONFIG_GLOBAL=%s", gitConfigPath)},
		workerBackendEnvVars(directBackendTypeName),
		prewarmedSandboxIDEnvVars(sandboxID),
	)
}

// validateTaskIDForPath ensures task IDs are safe to use as a single path component.
func validateTaskIDForPath(taskID string) error {
	if taskID == "" || taskID == "." || taskID == ".." {
		return fmt.Errorf("invalid task ID")
	}
	if strings.Contains(taskID, "/") || strings.Contains(taskID, "\\") {
		return fmt.Errorf("invalid task ID")
	}
	if filepath.Base(taskID) != taskID {
		return fmt.Errorf("invalid task ID")
	}
	return nil
}

// defaultInheritedEnvVars are the host environment variables passed through to
// tasks and scripts by default. Sensitive worker credentials are intentionally
// excluded; additional variables can be opted in via the backend config.
var defaultInheritedEnvVars = []string{"HOME", "TMPDIR", "PATH"}

// hostBaseEnv builds a minimal env slice from the host, containing only the
// keys listed in defaultInheritedEnvVars.
func hostBaseEnv() []string {
	var base []string
	for _, key := range defaultInheritedEnvVars {
		if val, ok := os.LookupEnv(key); ok {
			base = append(base, fmt.Sprintf("%s=%s", key, val))
		}
	}
	return base
}

// prepareTaskGitConfig returns the path to use as the task's global git config
// (GIT_CONFIG_GLOBAL) along with a cleanup function. Redirecting only git's
// global config keeps writes like `git config --global url.<x>.insteadOf` out of
// the developer's real ~/.gitconfig (and $XDG_CONFIG_HOME/git/config) without
// repointing HOME for every tool the agent runs.
func prepareTaskGitConfig(workspaceDir string, usingTargetDir bool) (string, func(), error) {
	if !usingTargetDir {
		return filepath.Join(workspaceDir, ".gitconfig"), func() {}, nil
	}

	// In shared target-dir mode the workspace is the user's real checkout, so keep
	// the throwaway global config in a temporary directory outside of it.
	dir, err := os.MkdirTemp("", "oz-gitconfig-")
	if err != nil {
		return "", nil, fmt.Errorf("failed to create temporary git config directory: %w", err)
	}
	return filepath.Join(dir, ".gitconfig"), func() {
		if err := os.RemoveAll(dir); err != nil {
			log.Warnf(context.Background(), "Failed to remove temporary git config dir %s: %v", dir, err)
		}
	}, nil
}

// DirectBackendConfig holds configuration specific to the direct (non-containerized) backend.
type DirectBackendConfig struct {
	WorkspaceRoot      string
	TargetDir          string // If set, run all tasks in this directory instead of creating per-task workspaces.
	OzPath             string // Path to the oz CLI binary. If empty, looks up "oz" in PATH.
	SetupCommand       string
	TeardownCommand    string
	NoCleanup          bool
	Env                map[string]string
	WorkflowRunnerCmd  string
	WorkflowRunnerArgs []string
}

// DirectBackend executes tasks directly on the host without Docker.
type DirectBackend struct {
	config DirectBackendConfig
	ozPath string // resolved path to the oz CLI
}

func (b *DirectBackend) Capabilities() backendCapabilities {
	return backendCapabilities{supportsOneShot: true, supportsStandbys: true}
}

// NewDirectBackend creates a new direct backend, verifying the oz CLI is available.
func NewDirectBackend(ctx context.Context, config DirectBackendConfig) (*DirectBackend, error) {
	ozPath := config.OzPath
	if ozPath == "" {
		var err error
		ozPath, err = exec.LookPath("oz")
		if err != nil {
			return nil, fmt.Errorf("oz CLI not found in PATH: %w", err)
		}
	}
	log.Infof(ctx, "Using oz CLI at: %s", ozPath)

	if config.TargetDir != "" {
		// Validate that the target directory exists.
		info, err := os.Stat(config.TargetDir)
		if err != nil {
			return nil, fmt.Errorf("target directory %s does not exist: %w", config.TargetDir, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("target directory %s is not a directory", config.TargetDir)
		}
		log.Infof(ctx, "Using shared target directory: %s (per-task workspace isolation disabled)", config.TargetDir)
	} else {
		if config.WorkspaceRoot == "" {
			config.WorkspaceRoot = defaultWorkspaceRoot
		}

		// Ensure workspace root exists.
		if err := os.MkdirAll(config.WorkspaceRoot, 0700); err != nil {
			return nil, fmt.Errorf("failed to create workspace root %s: %w", config.WorkspaceRoot, err)
		}
	}

	return &DirectBackend{
		config: config,
		ozPath: ozPath,
	}, nil
}

// ExecuteTask runs the agent directly on the host.
func (b *DirectBackend) ExecuteTask(ctx context.Context, params *TaskParams) (result ExecuteResult) {
	if params.Runtime == types.TaskRuntimeWorkflow {
		return b.executeWorkflowTask(ctx, params)
	}
	_, workspace := tracing.Tracer(ctx).Start(ctx, "self_hosted_worker.workspace_prepare",
		trace.WithAttributes(attribute.String("phase", "workspace_prepare")))
	defer func() {
		tracing.RecordError(workspace, result.Error)
		workspace.End()
	}()
	if err := validateMetadataEnvConflicts(params.EnvVars, append(envSliceFromMap(b.config.Env), os.Environ()...)); err != nil {
		return executeError(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonWorkspaceSetup, err))
	}
	params.Logs.AddEnv(b.config.Env)
	taskID := params.TaskID
	standbyID := params.StandbyID
	if standbyID != "" {
		if b.config.TargetDir != "" {
			return executeError(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonWorkspaceSetup, errors.New("standby sandboxes are not supported in shared target_dir mode")))
		}
		if err := validateStandbyID(standbyID); err != nil {
			return executeError(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonWorkspaceSetup, fmt.Errorf("invalid standby ID for workspace path: %w", err)))
		}
	} else if err := validateTaskIDForPath(taskID); err != nil {
		return executeError(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonWorkspaceSetup, fmt.Errorf("invalid task ID for workspace path: %w", err)))
	}

	// Determine working directory: shared target dir or isolated workspace.
	var workspaceDir string
	usingTargetDir := b.config.TargetDir != ""

	if usingTargetDir {
		workspaceDir = b.config.TargetDir
	} else if standbyID != "" {
		var err error
		workspaceDir, err = os.MkdirTemp(b.config.WorkspaceRoot, "prewarm-"+standbyID+"-")
		if err != nil {
			return executeError(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonWorkspaceSetup, fmt.Errorf("failed to create standby workspace: %w", err)))
		}
	} else {
		// Legacy assignments use a per-task workspace.
		workspaceDir = filepath.Join(b.config.WorkspaceRoot, taskID)
		if params.ExecutionID != "" {
			if err := validateTaskIDForPath(params.ExecutionID); err != nil {
				return executeError(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonWorkspaceSetup, fmt.Errorf("invalid execution ID for workspace path: %w", err)))
			}
			var err error
			// Give each execution a fresh workspace so overlapping executions
			// cannot share files or remove each other's workspace during cleanup.
			workspaceDir, err = os.MkdirTemp(b.config.WorkspaceRoot, taskID+"-"+params.ExecutionID+"-")
			if err != nil {
				return executeError(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonWorkspaceSetup, fmt.Errorf("failed to create execution workspace: %w", err)))
			}
		}
		if err := os.MkdirAll(workspaceDir, 0700); err != nil {
			return executeError(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonWorkspaceSetup, fmt.Errorf("failed to create workspace directory: %w", err)))
		}
		log.Infof(ctx, "Created workspace: %s", workspaceDir)
	}
	gitConfigPath, cleanupGitConfig, err := prepareTaskGitConfig(workspaceDir, usingTargetDir)
	if err != nil {
		return executeError(err)
	}
	defer cleanupGitConfig()
	gitConfigEnv := []string{fmt.Sprintf("GIT_CONFIG_GLOBAL=%s", gitConfigPath)}

	defer func() {
		tracing.RecordError(workspace, result.Error)
		workspace.End()
		if b.config.NoCleanup && !usingTargetDir {
			log.Infof(ctx, "Skipping cleanup for workspace: %s", workspaceDir)
			return
		}
		if usingTargetDir {
			_, cleanup := tracing.Tracer(ctx).Start(ctx, "self_hosted_worker.cleanup",
				trace.WithAttributes(attribute.String("phase", "cleanup")))
			// Don't clean up the shared target directory.
			tracing.RecordError(cleanup, b.runTeardownIfConfigured(ctx, directTeardownEnvVars(workspaceDir, gitConfigPath, taskID), workspaceDir, params.Logs))
			cleanup.End()
			return
		}
		if standbyID != "" {
			_ = b.removeWorkspace(ctx, directStandbyTeardownEnvVars(workspaceDir, gitConfigPath, standbyID), workspaceDir, params.Logs)
			return
		}
		_ = b.removeWorkspace(ctx, directTeardownEnvVars(workspaceDir, gitConfigPath, taskID), workspaceDir, params.Logs)
	}()

	// 2. Create temp environment file for setup script to write to.
	envFile, err := os.CreateTemp(workspaceDir, "oz-env-*")
	if err != nil {
		return executeError(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonWorkspaceSetup, fmt.Errorf("failed to create environment file: %w", err)))
	}
	envFilePath := envFile.Name()
	if err := envFile.Close(); err != nil {
		return executeError(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonWorkspaceSetup, fmt.Errorf("failed to close environment file: %w", err)))
	}
	defer func() {
		if err := os.Remove(envFilePath); err != nil && !os.IsNotExist(err) {
			log.Warnf(ctx, "Failed to remove environment file %s: %v", envFilePath, err)
		}
	}()

	// 3. Build environment variables: common + config-level.
	envVars := make([]string, len(params.EnvVars))
	copy(envVars, params.EnvVars)
	for key, value := range b.config.Env {
		envVars = append(envVars, fmt.Sprintf("%s=%s", key, value))
	}
	envVars = mergeEnvVars(envVars, harnessEnvVars(workspaceDir, params))
	envVars = mergeEnvVars(envVars, gitConfigEnv)
	workspace.End()

	// 4. Run setup command if configured.
	if b.config.SetupCommand != "" {
		hookEnv := directSetupEnvVars(workspaceDir, taskID, envFilePath)
		if standbyID != "" {
			hookEnv = directStandbySetupEnvVars(workspaceDir, standbyID, envFilePath)
		}
		setupEnv := append(envVars, hookEnv...)

		log.Infof(ctx, "Running setup command")
		doneSetup := params.SetupEvents.startPhase(ctx, SetupEventSetupCommand)
		err := b.runCommand(ctx, b.config.SetupCommand, workspaceDir, setupEnv, params.Logs)
		doneSetup(err != nil)
		if err != nil {
			if ctx.Err() != nil {
				return executeError(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonTaskCancelled, ctx.Err()))
			}
			return executeError(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonSetupCommand, fmt.Errorf("setup command failed: %w", err)))
		}
	}

	// 5. Parse environment file for KEY=VALUE pairs written by setup script.
	// Use merge semantics so setup script vars can override YAML config vars.
	setupScriptEnv, err := parseEnvFile(envFilePath)
	if err != nil {
		log.Warnf(ctx, "Failed to parse environment file")
	}
	params.Logs.AddEnv(setupScriptEnv)
	if err := validateMetadataEnvConflicts(params.EnvVars, envSliceFromMap(setupScriptEnv)); err != nil {
		return executeError(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonSetupCommand, err))
	}
	var setupScriptVars []string
	for key, value := range setupScriptEnv {
		setupScriptVars = append(setupScriptVars, fmt.Sprintf("%s=%s", key, value))
	}
	envVars = mergeEnvVars(envVars, setupScriptVars)
	envVars = mergeEnvVars(envVars, gitConfigEnv)

	// 6. Invoke oz CLI with base args.
	// Start from a minimal host base (HOME, TMPDIR, PATH) and overlay task env vars,
	// so sensitive worker credentials are never exposed to tasks.
	cmd := exec.CommandContext(ctx, b.ozPath, params.BaseArgs...) // #nosec G204 -- ozPath is resolved at backend startup and args are generated by the worker.
	cmd.Dir = workspaceDir
	cmd.Env = mergeEnvVars(hostBaseEnv(), envVars)
	stdout, flushStdout := params.Logs.Output(ctx, "agent.stdout", os.Stdout)
	stderr, flushStderr := params.Logs.Output(ctx, "agent.stderr", os.Stderr)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	defer flushStdout()
	defer flushStderr()

	log.Infof(ctx, "Running oz agent in workspace %s", workspaceDir)
	log.Debugf(ctx, "Command: %s %s", b.ozPath, strings.Join(params.BaseArgs, " "))

	_, execution := tracing.Tracer(ctx).Start(ctx, "self_hosted_worker.execution",
		trace.WithAttributes(attribute.String("phase", "execution")))
	err = runTaskCommand(cmd, params.Logs)
	tracing.RecordError(execution, err)
	execution.End()
	if err != nil {
		if ctx.Err() != nil {
			return executeError(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonTaskCancelled, ctx.Err()))
		}
		wrapped := fmt.Errorf("oz agent exited with error: %w", err)
		if exitCode, ok := agentExitCode(err); ok {
			return executeError(newBackendFailureWithExitCode(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonAgentInvocation, wrapped, exitCode))
		}
		return executeError(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonAgentInvocation, wrapped))
	}

	log.Infof(ctx, "Task %s execution completed successfully", taskID)
	return executeCompleted()
}

func (b *DirectBackend) executeWorkflowTask(ctx context.Context, params *TaskParams) (result ExecuteResult) {
	_, workspace := tracing.Tracer(ctx).Start(ctx, "self_hosted_worker.workspace_prepare",
		trace.WithAttributes(attribute.String("phase", "workspace_prepare")))
	defer func() {
		tracing.RecordError(workspace, result.Error)
		workspace.End()
	}()

	if err := validateMetadataEnvConflicts(params.EnvVars, append(envSliceFromMap(b.config.Env), os.Environ()...)); err != nil {
		return executeError(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonWorkspaceSetup, err))
	}
	params.Logs.AddEnv(b.config.Env)

	runnerCmd := strings.TrimSpace(b.config.WorkflowRunnerCmd)
	if runnerCmd == "" {
		return executeError(newBackendFailure(
			metrics.TaskFailurePhaseBackend,
			metrics.TaskFailureReasonAgentInvocation,
			errors.New("workflow runtime requires backend.direct.workflow_runner_cmd to be configured"),
		))
	}

	taskID := params.TaskID
	if err := validateTaskIDForPath(taskID); err != nil {
		return executeError(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonWorkspaceSetup, fmt.Errorf("invalid task ID for workspace path: %w", err)))
	}
	prefix := "workflow-" + taskID + "-"
	if params.ExecutionID != "" {
		if err := validateTaskIDForPath(params.ExecutionID); err != nil {
			return executeError(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonWorkspaceSetup, fmt.Errorf("invalid execution ID for workspace path: %w", err)))
		}
		prefix = "workflow-" + taskID + "-" + params.ExecutionID + "-"
	}

	parentDir := b.config.WorkspaceRoot
	if parentDir != "" {
		if err := os.MkdirAll(parentDir, 0700); err != nil {
			return executeError(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonWorkspaceSetup, fmt.Errorf("failed to create workspace root %s: %w", parentDir, err)))
		}
	}
	workDir, err := os.MkdirTemp(parentDir, prefix)
	if err != nil {
		return executeError(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonWorkspaceSetup, fmt.Errorf("failed to create workflow workspace: %w", err)))
	}
	defer func() {
		if b.config.NoCleanup {
			log.Infof(ctx, "Skipping cleanup for workflow workspace: %s", workDir)
			return
		}
		if err := os.RemoveAll(workDir); err != nil {
			log.Warnf(ctx, "Failed to remove workflow workspace %s: %v", workDir, err)
		}
	}()
	workspace.End()

	args := append([]string(nil), b.config.WorkflowRunnerArgs...)
	if params.WorkflowRuntime != nil && len(params.WorkflowRuntime.Command) > 0 {
		args = append(args, params.WorkflowRuntime.Command...)
	}

	envVars := make([]string, len(params.EnvVars))
	copy(envVars, params.EnvVars)
	for key, value := range b.config.Env {
		envVars = append(envVars, fmt.Sprintf("%s=%s", key, value))
	}

	cmd := exec.CommandContext(ctx, runnerCmd, args...) // #nosec G204 -- workflow_runner_cmd is explicit operator configuration.
	cmd.Dir = workDir
	cmd.Env = mergeEnvVars(hostBaseEnv(), envVars)
	stdout, flushStdout := params.Logs.Output(ctx, "workflow.stdout", os.Stdout)
	stderr, flushStderr := params.Logs.Output(ctx, "workflow.stderr", os.Stderr)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	defer flushStdout()
	defer flushStderr()

	log.Infof(ctx, "Running workflow runner in workspace %s", workDir)
	log.Debugf(ctx, "Command: %s %s", runnerCmd, strings.Join(args, " "))

	_, execution := tracing.Tracer(ctx).Start(ctx, "self_hosted_worker.execution",
		trace.WithAttributes(attribute.String("phase", "execution")))
	err = runTaskCommand(cmd, params.Logs)
	tracing.RecordError(execution, err)
	execution.End()
	if err != nil {
		if ctx.Err() != nil {
			return executeError(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonTaskCancelled, ctx.Err()))
		}
		wrapped := fmt.Errorf("workflow runner exited with error: %w", err)
		if exitCode, ok := agentExitCode(err); ok {
			return executeError(newBackendFailureWithExitCode(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonAgentInvocation, wrapped, exitCode))
		}
		return executeError(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonAgentInvocation, wrapped))
	}

	log.Infof(ctx, "Workflow task %s execution completed successfully", taskID)
	return executeCompleted()
}

// agentExitCode extracts the agent subprocess's exit code from a cmd.Run error.
// os/exec reports signal deaths as exit code -1 rather than a signal-coded
// status, so the signal is recovered from the wait status and normalized to
// 128+signal — the form failure-cause classification keys on to tell crashes
// and operator shutdowns apart from ordinary failures. ok is false when the
// error does not carry a process exit status (e.g. the binary never launched).
func agentExitCode(err error) (exitCode int, ok bool) {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return 0, false
	}
	status, isWaitStatus := exitErr.Sys().(syscall.WaitStatus)
	if !isWaitStatus {
		return 0, false
	}
	if status.Signaled() {
		return 128 + int(status.Signal()), true
	}
	return status.ExitStatus(), true
}

// CancelTask is a no-op: cancelling the ExecuteTask context fully stops a
// direct-backend task.
func (b *DirectBackend) CancelTask(context.Context, *CancelParams) error { return nil }

func (b *DirectBackend) WatchStandbyExits(context.Context, func(string, int, string)) {}

// Shutdown cleans up any workspace directories left behind under the workspace root.
func (b *DirectBackend) Shutdown(ctx context.Context) {
	if b.config.WorkspaceRoot == "" {
		return
	}
	entries, err := os.ReadDir(b.config.WorkspaceRoot)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Warnf(ctx, "Failed to read workspace root %s during shutdown: %v", b.config.WorkspaceRoot, err)
		}
		return
	}
	for _, entry := range entries {
		path := filepath.Join(b.config.WorkspaceRoot, entry.Name())
		if err := os.RemoveAll(path); err != nil {
			log.Warnf(ctx, "Failed to remove workspace %s during shutdown: %v", path, err)
		} else {
			log.Infof(ctx, "Removed lingering workspace on shutdown: %s", path)
		}
	}
}

func (b *DirectBackend) PreservesTasksOnShutdown() bool {
	return false
}

// runTeardownIfConfigured runs the teardown command with teardownEnv if one is configured.
func (b *DirectBackend) runTeardownIfConfigured(ctx context.Context, teardownEnv []string, workspaceDir string, reporter *tasklogs.Reporter) error {
	if b.config.TeardownCommand == "" {
		return nil
	}
	log.Infof(ctx, "Running teardown command")
	if err := b.runCommand(ctx, b.config.TeardownCommand, workspaceDir, teardownEnv, reporter); err != nil {
		metrics.AddTaskEvent(ctx, "cleanup.failed",
			attribute.String("operation", "teardown"),
			attribute.String("error.message", err.Error()),
		)
		log.Warnf(ctx, "Teardown command failed: %v", err)
		return err
	}
	return nil
}

func (b *DirectBackend) removeWorkspace(ctx context.Context, teardownEnv []string, workspaceDir string, reporter *tasklogs.Reporter) (err error) {
	_, phase := tracing.Tracer(ctx).Start(ctx, "self_hosted_worker.cleanup",
		trace.WithAttributes(attribute.String("phase", "cleanup")))
	defer func() {
		tracing.RecordError(phase, err)
		phase.End()
	}()
	teardownErr := b.runTeardownIfConfigured(ctx, teardownEnv, workspaceDir, reporter)

	log.Infof(ctx, "Removing workspace: %s", workspaceDir)
	if err := os.RemoveAll(workspaceDir); err != nil {
		metrics.AddTaskEvent(ctx, "cleanup.failed",
			attribute.String("operation", "remove_workspace"),
			attribute.String("error.message", err.Error()),
		)
		log.Warnf(ctx, "Failed to remove workspace %s: %v", workspaceDir, err)
		return errors.Join(teardownErr, err)
	}
	return teardownErr
}

// runCommand executes a shell command with the given working directory and environment.
// Setup/teardown commands inherit the full worker environment so they can access
// tools and credentials (e.g. aws, docker) needed for workspace provisioning.
func (b *DirectBackend) runCommand(ctx context.Context, command, dir string, env []string, reporter *tasklogs.Reporter) error {
	cmd := newHookCommand(ctx, command, dir, env, reporter)
	stdout, flushStdout := reporter.Output(ctx, "hook.stdout", os.Stdout)
	stderr, flushStderr := reporter.Output(ctx, "hook.stderr", os.Stderr)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	defer flushStdout()
	defer flushStderr()
	return runTaskCommand(cmd, reporter)
}

func newHookCommand(ctx context.Context, command, dir string, env []string, reporter *tasklogs.Reporter) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command) // #nosec G204 -- setup/teardown commands are explicit operator configuration.
	cmd.Dir = dir
	cmd.Env = mergeEnvVars(os.Environ(), env)
	reporter.AddEnvList(cmd.Env)
	return cmd
}

// mergeEnvVars merges base and override env var slices (KEY=VALUE format).
// Override entries take precedence over base entries with the same key.
func mergeEnvVars(base, override []string) []string {
	envMap := make(map[string]string, len(base)+len(override))
	var keys []string

	for _, entry := range base {
		key, _, _ := strings.Cut(entry, "=")
		if _, exists := envMap[key]; !exists {
			keys = append(keys, key)
		}
		envMap[key] = entry
	}

	for _, entry := range override {
		key, _, _ := strings.Cut(entry, "=")
		if _, exists := envMap[key]; !exists {
			keys = append(keys, key)
		}
		envMap[key] = entry
	}

	result := make([]string, 0, len(keys))
	for _, key := range keys {
		result = append(result, envMap[key])
	}
	return result
}

// parseEnvFile reads a dotenv-format file and returns a map of KEY=VALUE pairs.
// It supports quoted values, comments, and other standard dotenv syntax via godotenv.
func parseEnvFile(path string) (map[string]string, error) {
	return godotenv.Read(path)
}

type harnessConfig struct {
	configEnvVar string
	configDir    string
}

// Used for setting configEnvVar to "workspaceDir/configDir"
var harnessConfigs = map[string]harnessConfig{
	"claude": {
		configEnvVar: "CLAUDE_CONFIG_DIR",
		configDir:    ".claude",
	},
	"codex": {
		configEnvVar: "CODEX_HOME",
		configDir:    ".codex",
	},
}

// When running with a third-party harness, set state environment variables so that the harness
// state will be written to the workspace dir rather than globally. This helps us keep concurrent tasks
// from interfering with one another.
func harnessEnvVars(workspaceDir string, params *TaskParams) []string {
	if params == nil ||
		params.Task == nil ||
		params.Task.AgentConfigSnapshot == nil ||
		params.Task.AgentConfigSnapshot.Harness == nil ||
		params.Task.AgentConfigSnapshot.Harness.Type == nil {
		return nil
	}
	config, ok := harnessConfigs[strings.TrimSpace(*params.Task.AgentConfigSnapshot.Harness.Type)]
	if !ok {
		return nil
	}
	return []string{fmt.Sprintf("%s=%s", config.configEnvVar, filepath.Join(workspaceDir, config.configDir))}
}
