package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/warpdotdev/oz-agent-worker/internal/metrics"
	"github.com/warpdotdev/oz-agent-worker/internal/types"
	"k8s.io/client-go/kubernetes/fake"
)

func TestPrepareTaskParamsRuntime(t *testing.T) {
	newWorker := func() *Worker {
		return &Worker{
			ctx: context.Background(),
			config: Config{
				ServerRootURL: "https://app.warp.dev",
			},
		}
	}

	t.Run("empty and explicit agent runtime produce identical agent params", func(t *testing.T) {
		w := newWorker()
		base := &types.TaskAssignmentMessage{
			TaskID:       "task-1",
			ExecutionID:  "exec-1",
			Task:         &types.Task{ID: "task-1", Title: "agent task"},
			DockerImage:  "ubuntu:24.04",
			SidecarImage: "warpdotdev/warp-agent:v1",
			EnvVars:      map[string]string{"FOO": "bar"},
		}
		emptyParams, err := w.prepareTaskParams(base)
		if err != nil {
			t.Fatalf("unexpected error for empty runtime: %v", err)
		}

		explicit := *base
		explicit.Runtime = types.TaskRuntimeAgent
		agentParams, err := w.prepareTaskParams(&explicit)
		if err != nil {
			t.Fatalf("unexpected error for explicit agent runtime: %v", err)
		}

		if !reflect.DeepEqual(emptyParams.BaseArgs, agentParams.BaseArgs) {
			t.Fatalf("BaseArgs differ: empty=%v agent=%v", emptyParams.BaseArgs, agentParams.BaseArgs)
		}
		if len(emptyParams.BaseArgs) < 2 || emptyParams.BaseArgs[0] != "agent" || emptyParams.BaseArgs[1] != "run" {
			t.Fatalf("expected BaseArgs to start with [agent run], got %v", emptyParams.BaseArgs)
		}
		if !reflect.DeepEqual(emptyParams.Sidecars, agentParams.Sidecars) || len(emptyParams.Sidecars) != 1 || emptyParams.Sidecars[0].MountPath != "/agent" {
			t.Fatalf("Sidecars = %+v, want single /agent sidecar", emptyParams.Sidecars)
		}
		if emptyParams.DockerImage != "ubuntu:24.04" || agentParams.DockerImage != "ubuntu:24.04" {
			t.Fatalf("DockerImage mismatch: empty=%q agent=%q", emptyParams.DockerImage, agentParams.DockerImage)
		}
	})

	t.Run("workflow runtime skips agent args and sidecars", func(t *testing.T) {
		w := newWorker()
		shape := &types.InstanceShape{Vcpus: 2, MemoryGb: 4}
		wfCfg := &types.WorkflowRuntimeConfig{
			Image:   "registry.example/workflow-runner:v1",
			Command: []string{"--dry-run"},
		}
		params, err := w.prepareTaskParams(&types.TaskAssignmentMessage{
			TaskID:          "wf-run-1",
			ExecutionID:     "exec-99",
			Task:            &types.Task{ID: "wf-run-1", Title: "deploy workflow"},
			Runtime:         types.TaskRuntimeWorkflow,
			WorkflowRuntime: wfCfg,
			SidecarImage:    "warpdotdev/warp-agent:v1",
			AdditionalSidecars: []types.SidecarMount{
				{Image: "warpdotdev/warp-claude-cli-sidecar:v1", MountPath: "/mnt/claude"},
			},
			InstanceShape: shape,
			EnvVars: map[string]string{
				"WARP_SERVER_URL":      "http://localhost:8080",
				"WARP_WORKFLOW_RUN_ID": "wf-run-1",
				"WARP_EXECUTION_ID":    "exec-99",
				"WARP_WORKLOAD_TOKEN":  "secret-token",
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if params.Runtime != types.TaskRuntimeWorkflow {
			t.Fatalf("Runtime = %q, want %q", params.Runtime, types.TaskRuntimeWorkflow)
		}
		if len(params.BaseArgs) != 0 {
			t.Fatalf("expected empty BaseArgs for workflow runtime, got %v", params.BaseArgs)
		}
		if len(params.Sidecars) != 0 {
			t.Fatalf("expected no Sidecars for workflow runtime, got %+v", params.Sidecars)
		}
		if params.DockerImage != "" {
			t.Fatalf("expected empty DockerImage for workflow runtime, got %q", params.DockerImage)
		}
		if params.WorkflowRuntime != wfCfg {
			t.Fatalf("WorkflowRuntime = %+v, want %+v", params.WorkflowRuntime, wfCfg)
		}
		if params.InstanceShape != shape {
			t.Fatalf("InstanceShape = %+v, want %+v", params.InstanceShape, shape)
		}
		gotEnv := envMap(params.EnvVars)
		for k, want := range map[string]string{
			"TASK_ID":              "wf-run-1",
			"WARP_SERVER_URL":      "http://localhost:8080",
			"WARP_WORKFLOW_RUN_ID": "wf-run-1",
			"WARP_EXECUTION_ID":    "exec-99",
			"WARP_WORKLOAD_TOKEN":  "secret-token",
		} {
			if gotEnv[k] != want {
				t.Errorf("env %s = %q, want %q", k, gotEnv[k], want)
			}
		}
	})

	t.Run("unknown runtime fails with descriptive error", func(t *testing.T) {
		w := newWorker()
		_, err := w.prepareTaskParams(&types.TaskAssignmentMessage{
			TaskID:  "task-unknown",
			Task:    &types.Task{ID: "task-unknown"},
			Runtime: "mystery-runtime",
		})
		if err == nil {
			t.Fatal("expected error for unknown runtime")
		}
		if !strings.Contains(err.Error(), "mystery-runtime") {
			t.Fatalf("error = %v, want it to name the unknown runtime", err)
		}
		phase, _ := taskFailureLabels(err)
		if phase != metrics.TaskFailurePhaseAssignment {
			t.Fatalf("failure phase = %q, want %q", phase, metrics.TaskFailurePhaseAssignment)
		}
	})
}

func TestDirectBackendWorkflowRuntime(t *testing.T) {
	testDir := t.TempDir()
	ozPath := filepath.Join(testDir, "oz")
	if err := os.WriteFile(ozPath, []byte("#!/bin/sh\nexit 99\n"), 0o755); err != nil {
		t.Fatalf("failed to write fake oz script: %v", err)
	}

	t.Run("executes workflow runner with env, args, isolated tempdir, and zero exit", func(t *testing.T) {
		captureFile := filepath.Join(testDir, "workflow_capture.txt")
		runnerScript := filepath.Join(testDir, "workflow-runner.sh")
		script := `#!/bin/sh
set -eu
{
  printf 'PWD=%s\n' "$(pwd)"
  printf 'ARGS=%s\n' "$*"
  printf 'WARP_SERVER_URL=%s\n' "${WARP_SERVER_URL:-}"
  printf 'WARP_WORKFLOW_RUN_ID=%s\n' "${WARP_WORKFLOW_RUN_ID:-}"
  printf 'WARP_EXECUTION_ID=%s\n' "${WARP_EXECUTION_ID:-}"
  printf 'WARP_WORKLOAD_TOKEN=%s\n' "${WARP_WORKLOAD_TOKEN:-}"
  printf 'BACKEND_EXTRA=%s\n' "${BACKEND_EXTRA:-}"
} > "$CAPTURE_FILE"
`
		if err := os.WriteFile(runnerScript, []byte(script), 0o755); err != nil {
			t.Fatalf("failed to write workflow runner script: %v", err)
		}

		sharedTargetDir := filepath.Join(testDir, "shared-target")
		if err := os.MkdirAll(sharedTargetDir, 0o755); err != nil {
			t.Fatalf("failed to create shared target dir: %v", err)
		}
		workspaceRoot := filepath.Join(testDir, "wf-workspaces")

		backend, err := NewDirectBackend(context.Background(), DirectBackendConfig{
			WorkspaceRoot:      workspaceRoot,
			TargetDir:          sharedTargetDir,
			OzPath:             ozPath,
			WorkflowRunnerCmd:  runnerScript,
			WorkflowRunnerArgs: []string{"--base-arg", "one"},
			Env: map[string]string{
				"CAPTURE_FILE":  captureFile,
				"BACKEND_EXTRA": "from-config",
			},
		})
		if err != nil {
			t.Fatalf("NewDirectBackend failed: %v", err)
		}

		res := backend.ExecuteTask(context.Background(), &TaskParams{
			TaskID:      "wf-run-123",
			ExecutionID: "exec-456",
			Runtime:     types.TaskRuntimeWorkflow,
			WorkflowRuntime: &types.WorkflowRuntimeConfig{
				Command: []string{"--override", "two"},
			},
			EnvVars: []string{
				"WARP_SERVER_URL=http://localhost:8080",
				"WARP_WORKFLOW_RUN_ID=wf-run-123",
				"WARP_EXECUTION_ID=exec-456",
				"WARP_WORKLOAD_TOKEN=tok-abc",
			},
		})
		if res.Outcome != ExecuteOutcomeCompleted || res.Error != nil {
			t.Fatalf("ExecuteTask = %+v, want ExecuteOutcomeCompleted", res)
		}

		raw, err := os.ReadFile(captureFile)
		if err != nil {
			t.Fatalf("failed to read capture file: %v", err)
		}
		captured := envMap(strings.Split(strings.TrimSpace(string(raw)), "\n"))

		if captured["ARGS"] != "--base-arg one --override two" {
			t.Errorf("ARGS = %q, want %q", captured["ARGS"], "--base-arg one --override two")
		}
		if captured["WARP_SERVER_URL"] != "http://localhost:8080" {
			t.Errorf("WARP_SERVER_URL = %q, want http://localhost:8080", captured["WARP_SERVER_URL"])
		}
		if captured["WARP_WORKFLOW_RUN_ID"] != "wf-run-123" {
			t.Errorf("WARP_WORKFLOW_RUN_ID = %q, want wf-run-123", captured["WARP_WORKFLOW_RUN_ID"])
		}
		if captured["WARP_EXECUTION_ID"] != "exec-456" {
			t.Errorf("WARP_EXECUTION_ID = %q, want exec-456", captured["WARP_EXECUTION_ID"])
		}
		if captured["WARP_WORKLOAD_TOKEN"] != "tok-abc" {
			t.Errorf("WARP_WORKLOAD_TOKEN = %q, want tok-abc", captured["WARP_WORKLOAD_TOKEN"])
		}
		if captured["BACKEND_EXTRA"] != "from-config" {
			t.Errorf("BACKEND_EXTRA = %q, want from-config", captured["BACKEND_EXTRA"])
		}

		workDir := captured["PWD"]
		if workDir == "" || workDir == sharedTargetDir {
			t.Fatalf("expected isolated temp working dir (not shared TargetDir %q), got %q", sharedTargetDir, workDir)
		}
		if !strings.Contains(filepath.Base(workDir), "workflow-wf-run-123-exec-456-") {
			t.Errorf("workDir base = %q, want prefix workflow-wf-run-123-exec-456-", filepath.Base(workDir))
		}
		if _, err := os.Stat(workDir); !os.IsNotExist(err) {
			t.Errorf("expected temp workflow workDir %q to be cleaned up, stat err = %v", workDir, err)
		}
	})

	t.Run("propagates non-zero exit code", func(t *testing.T) {
		failScript := filepath.Join(testDir, "workflow-fail.sh")
		if err := os.WriteFile(failScript, []byte("#!/bin/sh\nexit 17\n"), 0o755); err != nil {
			t.Fatalf("failed to write failing runner script: %v", err)
		}
		backend, err := NewDirectBackend(context.Background(), DirectBackendConfig{
			WorkspaceRoot:     filepath.Join(testDir, "wf-fail-workspaces"),
			OzPath:            ozPath,
			WorkflowRunnerCmd: failScript,
		})
		if err != nil {
			t.Fatalf("NewDirectBackend failed: %v", err)
		}
		res := backend.ExecuteTask(context.Background(), &TaskParams{
			TaskID:      "wf-fail-1",
			ExecutionID: "exec-1",
			Runtime:     types.TaskRuntimeWorkflow,
		})
		if res.Outcome != ExecuteOutcomeError || res.Error == nil {
			t.Fatalf("ExecuteTask = %+v, want error", res)
		}
		if code := failureExitCode(res.Error); code != 17 {
			t.Fatalf("exit code = %d, want 17 (err=%v)", code, res.Error)
		}
	})

	t.Run("errors cleanly when workflow_runner_cmd is unconfigured", func(t *testing.T) {
		backend, err := NewDirectBackend(context.Background(), DirectBackendConfig{
			WorkspaceRoot: filepath.Join(testDir, "wf-unconfigured-workspaces"),
			OzPath:        ozPath,
		})
		if err != nil {
			t.Fatalf("NewDirectBackend failed: %v", err)
		}
		res := backend.ExecuteTask(context.Background(), &TaskParams{
			TaskID:  "wf-unconfigured",
			Runtime: types.TaskRuntimeWorkflow,
		})
		if res.Outcome != ExecuteOutcomeError || res.Error == nil {
			t.Fatalf("ExecuteTask = %+v, want error", res)
		}
		if !strings.Contains(res.Error.Error(), "workflow_runner_cmd") {
			t.Fatalf("error = %v, want mention of workflow_runner_cmd", res.Error)
		}
	})
}

func TestDockerBackendWorkflowRuntime(t *testing.T) {
	t.Run("resolves workflow image from assignment, falls back to config, errors when missing", func(t *testing.T) {
		b := &DockerBackend{
			config: DockerBackendConfig{
				WorkflowRunnerImage: "config.example/workflow-runner:default",
			},
		}

		img, err := b.resolveImageName(&TaskParams{
			Runtime: types.TaskRuntimeWorkflow,
			WorkflowRuntime: &types.WorkflowRuntimeConfig{
				Image: "pinned.example/workflow-runner:sha256",
			},
		})
		if err != nil || img != "pinned.example/workflow-runner:sha256" {
			t.Fatalf("resolveImageName(pinned) = (%q, %v), want pinned image", img, err)
		}

		img, err = b.resolveImageName(&TaskParams{
			Runtime: types.TaskRuntimeWorkflow,
		})
		if err != nil || img != "config.example/workflow-runner:default" {
			t.Fatalf("resolveImageName(fallback) = (%q, %v), want config fallback image", img, err)
		}

		emptyCfgBackend := &DockerBackend{}
		_, err = emptyCfgBackend.resolveImageName(&TaskParams{
			Runtime: types.TaskRuntimeWorkflow,
		})
		if err == nil {
			t.Fatal("expected error when neither assignment nor config workflow image is set")
		}
		_, reason := taskFailureLabels(err)
		if reason != metrics.TaskFailureReasonInvalidImage {
			t.Fatalf("failure reason = %q, want %q", reason, metrics.TaskFailureReasonInvalidImage)
		}
	})

	t.Run("builds workflow container config without agent entrypoint or sidecars", func(t *testing.T) {
		b := &DockerBackend{
			config: DockerBackendConfig{
				WorkflowRunnerImage: "config.example/workflow-runner:v1",
				Volumes:             []string{"/host/cache:/cache:ro"},
				Env:                 map[string]string{"CONFIG_VAR": "1"},
			},
		}
		params := &TaskParams{
			TaskID:        "wf-1",
			ExecutionID:   "exec-1",
			Runtime:       types.TaskRuntimeWorkflow,
			InstanceShape: &types.InstanceShape{Vcpus: 2, MemoryGb: 4},
			EnvVars: []string{
				"WARP_SERVER_URL=http://host.docker.internal:8080",
				"WARP_WORKFLOW_RUN_ID=wf-1",
				"WARP_EXECUTION_ID=exec-1",
				"WARP_WORKLOAD_TOKEN=tok-1",
			},
		}
		cfg, hostCfg := b.buildContainerConfigs(params, "config.example/workflow-runner:v1", []string{"sidecar-vol:/agent:ro"}, map[string]string{"oz-task-id": "wf-1"})

		if cfg.Image != "config.example/workflow-runner:v1" {
			t.Errorf("Image = %q, want config.example/workflow-runner:v1", cfg.Image)
		}
		if len(cfg.Cmd) != 0 {
			t.Errorf("Cmd = %v, want empty so image ENTRYPOINT runs", cfg.Cmd)
		}
		if slices.Contains(cfg.Cmd, "/agent/entrypoint.sh") {
			t.Errorf("Cmd must not include /agent/entrypoint.sh: %v", cfg.Cmd)
		}
		if !reflect.DeepEqual(hostCfg.Binds, []string{"/host/cache:/cache:ro"}) {
			t.Errorf("Binds = %v, want only configured Volumes (no sidecar binds)", hostCfg.Binds)
		}
		if !slices.Contains(hostCfg.ExtraHosts, "host.docker.internal:host-gateway") {
			t.Errorf("ExtraHosts = %v, want host.docker.internal:host-gateway", hostCfg.ExtraHosts)
		}
		if hostCfg.Resources.NanoCPUs != 2_000_000_000 || hostCfg.Resources.Memory != int64(4)<<30 {
			t.Errorf("Resources = %+v, want 2 vcpus and 4GiB memory", hostCfg.Resources)
		}
		gotEnv := envMap(cfg.Env)
		if gotEnv["WARP_SERVER_URL"] != "http://host.docker.internal:8080" || gotEnv["WARP_WORKLOAD_TOKEN"] != "tok-1" || gotEnv["CONFIG_VAR"] != "1" {
			t.Errorf("unexpected Env: %+v", gotEnv)
		}
	})

	t.Run("overrides Cmd only when workflow_runtime.command is explicitly provided", func(t *testing.T) {
		b := &DockerBackend{}
		params := &TaskParams{
			TaskID:  "wf-2",
			Runtime: types.TaskRuntimeWorkflow,
			WorkflowRuntime: &types.WorkflowRuntimeConfig{
				Image:   "pinned.example/workflow-runner:v2",
				Command: []string{"node", "custom-entry.js"},
			},
		}
		cfg, _ := b.buildContainerConfigs(params, "pinned.example/workflow-runner:v2", nil, nil)
		if !reflect.DeepEqual([]string(cfg.Cmd), []string{"node", "custom-entry.js"}) {
			t.Fatalf("Cmd = %v, want [node custom-entry.js]", cfg.Cmd)
		}
	})

	t.Run("ExecuteTask posts workflow container spec without preparing sidecars", func(t *testing.T) {
		var createPayload struct {
			container.Config
			HostConfig container.HostConfig `json:"HostConfig"`
		}
		stopErr := errors.New("captured container create")
		engine := &fakeDockerEngine{
			t: t,
			inspectResponses: []func(req *http.Request) *http.Response{
				func(req *http.Request) *http.Response {
					return mockImageInspectResponse(t, req, "linux", "amd64", "sha256:wf-runner")
				},
			},
			containerCreateResponse: func(req *http.Request) *http.Response {
				body, err := io.ReadAll(req.Body)
				if err != nil {
					t.Fatalf("failed to read create body: %v", err)
				}
				if err := json.Unmarshal(body, &createPayload); err != nil {
					t.Fatalf("failed to decode create body: %v", err)
				}
				return mockEngineErrorResponse(t, req, http.StatusBadRequest, stopErr.Error())
			},
		}
		backend := newTestDockerBackend(t, engine, PullPolicyNever)
		backend.config.WorkflowRunnerImage = "local/workflow-runner:dev"

		res := backend.ExecuteTask(context.Background(), &TaskParams{
			TaskID:      "wf-exec-1",
			ExecutionID: "exec-1",
			Runtime:     types.TaskRuntimeWorkflow,
			// Even if Sidecars is accidentally populated, DockerBackend must skip sidecar prep for workflow runtime.
			Sidecars: []types.SidecarMount{{Image: "warpdotdev/warp-agent:v1", MountPath: "/agent"}},
			EnvVars:  []string{"WARP_WORKFLOW_RUN_ID=wf-exec-1"},
		})
		if res.Outcome != ExecuteOutcomeError || res.Error == nil || !strings.Contains(res.Error.Error(), stopErr.Error()) {
			t.Fatalf("ExecuteTask = %+v, want captured container_create error", res)
		}
		wantCalls := []string{"inspect", "container_create"}
		if !reflect.DeepEqual(engine.calls, wantCalls) {
			t.Fatalf("engine calls = %v, want %v (no sidecar volume calls)", engine.calls, wantCalls)
		}
		if createPayload.Image != "local/workflow-runner:dev" {
			t.Errorf("Image = %q, want local/workflow-runner:dev", createPayload.Image)
		}
		if len(createPayload.Cmd) != 0 {
			t.Errorf("Cmd = %v, want empty", createPayload.Cmd)
		}
		if len(createPayload.HostConfig.Binds) != 0 {
			t.Errorf("Binds = %v, want empty", createPayload.HostConfig.Binds)
		}
		if !slices.Contains(createPayload.HostConfig.ExtraHosts, "host.docker.internal:host-gateway") {
			t.Errorf("ExtraHosts = %v, want host.docker.internal:host-gateway", createPayload.HostConfig.ExtraHosts)
		}
	})
}

func TestKubernetesBackendFailsClosedOnWorkflowRuntime(t *testing.T) {
	client := fake.NewSimpleClientset()
	backend := &KubernetesBackend{
		config:    KubernetesBackendConfig{Namespace: "agents"},
		clientset: client,
	}

	res := backend.ExecuteTask(context.Background(), &TaskParams{
		TaskID:      "wf-k8s-1",
		ExecutionID: "exec-1",
		Runtime:     types.TaskRuntimeWorkflow,
	})
	if res.Outcome != ExecuteOutcomeError || res.Error == nil {
		t.Fatalf("ExecuteTask = %+v, want error", res)
	}
	if !strings.Contains(res.Error.Error(), "workflow") {
		t.Fatalf("error = %v, want unsupported workflow runtime message", res.Error)
	}
	if actions := client.Actions(); len(actions) != 0 {
		t.Fatalf("expected zero Kubernetes API calls when failing closed, got %d", len(actions))
	}
}
