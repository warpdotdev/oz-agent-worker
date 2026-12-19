package types

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestTaskTelemetryAssignment(t *testing.T) {
	var assignment TaskAssignmentMessage
	err := json.Unmarshal([]byte(`{"task_id":"run","execution_id":"execution","telemetry_collection":{"endpoint":"https://collector.example/agent/otlp","logging_enabled":true,"tracing_enabled":false,"bootstrap_token":{"token":"tracing-only","expires_at":"2026-10-06T20:00:00Z"}}}`), &assignment)
	if err != nil {
		t.Fatal(err)
	}
	config := assignment.TelemetryCollection
	if config == nil || !config.LoggingEnabled || config.TracingEnabled || config.BootstrapToken.Token != "tracing-only" {
		t.Fatalf("telemetry assignment did not decode: %+v", config)
	}
}

func TestTaskAssignmentMessageRuntimeSerialization(t *testing.T) {
	t.Run("legacy payload without runtime fields remains backwards compatible", func(t *testing.T) {
		raw := `{"task_id":"task-1","execution_id":"exec-1","task":{"id":"task-1","title":"legacy","task_definition":{"prompt":"hello"}}}`
		var assignment TaskAssignmentMessage
		if err := json.Unmarshal([]byte(raw), &assignment); err != nil {
			t.Fatalf("unmarshal failed: %v", err)
		}
		if assignment.Runtime != "" {
			t.Fatalf("Runtime = %q, want empty", assignment.Runtime)
		}
		if assignment.WorkflowRuntime != nil {
			t.Fatalf("WorkflowRuntime = %+v, want nil", assignment.WorkflowRuntime)
		}

		encoded, err := json.Marshal(assignment)
		if err != nil {
			t.Fatalf("marshal failed: %v", err)
		}
		if strings.Contains(string(encoded), `"runtime"`) || strings.Contains(string(encoded), `"workflow_runtime"`) {
			t.Fatalf("expected runtime fields to be omitted when empty, got %s", encoded)
		}
	})

	t.Run("workflow runtime payload round-trips", func(t *testing.T) {
		want := TaskAssignmentMessage{
			TaskID:      "wf-run-1",
			ExecutionID: "exec-42",
			Task:        &Task{ID: "wf-run-1", Title: "deploy workflow"},
			Runtime:     TaskRuntimeWorkflow,
			WorkflowRuntime: &WorkflowRuntimeConfig{
				Image:   "registry.example/oz-workflow-runner:v1",
				Command: []string{"--mode=local", "--verbose"},
			},
			EnvVars: map[string]string{
				"WARP_SERVER_URL":      "http://host.docker.internal:8080",
				"WARP_WORKFLOW_RUN_ID": "wf-run-1",
				"WARP_EXECUTION_ID":    "exec-42",
				"WARP_WORKLOAD_TOKEN":  "tok-123",
			},
		}

		encoded, err := json.Marshal(want)
		if err != nil {
			t.Fatalf("marshal failed: %v", err)
		}

		var got TaskAssignmentMessage
		if err := json.Unmarshal(encoded, &got); err != nil {
			t.Fatalf("unmarshal failed: %v", err)
		}
		if got.Runtime != TaskRuntimeWorkflow {
			t.Fatalf("Runtime = %q, want %q", got.Runtime, TaskRuntimeWorkflow)
		}
		if !reflect.DeepEqual(got.WorkflowRuntime, want.WorkflowRuntime) {
			t.Fatalf("WorkflowRuntime = %+v, want %+v", got.WorkflowRuntime, want.WorkflowRuntime)
		}
		if !reflect.DeepEqual(got.EnvVars, want.EnvVars) {
			t.Fatalf("EnvVars = %+v, want %+v", got.EnvVars, want.EnvVars)
		}
	})

	t.Run("explicit agent runtime round-trips", func(t *testing.T) {
		raw := `{"task_id":"task-2","task":{"id":"task-2"},"runtime":"agent"}`
		var assignment TaskAssignmentMessage
		if err := json.Unmarshal([]byte(raw), &assignment); err != nil {
			t.Fatalf("unmarshal failed: %v", err)
		}
		if assignment.Runtime != TaskRuntimeAgent {
			t.Fatalf("Runtime = %q, want %q", assignment.Runtime, TaskRuntimeAgent)
		}
		if assignment.WorkflowRuntime != nil {
			t.Fatalf("WorkflowRuntime = %+v, want nil", assignment.WorkflowRuntime)
		}
	})
}
