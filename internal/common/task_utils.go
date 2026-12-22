package common

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/warpdotdev/oz-agent-worker/internal/types"
)

// TaskAugmentOptions contains settings translated into oz CLI flags for every task.
// Add new CLI overrides here rather than as extra parameters.
type TaskAugmentOptions struct {
	// IdleOnComplete is passed to --idle-on-complete. Empty string uses the oz CLI default
	// (45m). Use "0s" to exit immediately after the conversation finishes.
	// Task-level config.idle_timeout_minutes takes precedence when set.
	IdleOnComplete string
	// AdditionalOzArgs are server-resolved supplemental oz CLI arguments.
	AdditionalOzArgs []string
}

// AugmentArgsForTask allows different task sources to add CLI args in a centralized place.
// Uses task.AgentConfigSnapshot as the source of truth when available.
func AugmentArgsForTask(task *types.Task, args []string, opts TaskAugmentOptions) []string {
	if task == nil {
		return args
	}

	if task.AgentConfigSnapshot != nil {
		// Only emit --model for Oz runs; for third-party harnesses, the client
		// resolves the model from the task snapshot's harness config.
		if task.AgentConfigSnapshot.Harness.IsOz() && task.AgentConfigSnapshot.ModelID != nil {
			if modelID := strings.TrimSpace(*task.AgentConfigSnapshot.ModelID); modelID != "" {
				args = append(args, "--model", modelID)
			}
		}

		if task.AgentConfigSnapshot.ProfileID != nil {
			if profileID := strings.TrimSpace(*task.AgentConfigSnapshot.ProfileID); profileID != "" {
				args = append(args, "--profile", profileID)
			}
		}

		if task.AgentConfigSnapshot.SkillSpec != nil {
			if skillSpec := strings.TrimSpace(*task.AgentConfigSnapshot.SkillSpec); skillSpec != "" {
				args = append(args, "--skill", skillSpec)
			}
		}

		if len(task.AgentConfigSnapshot.MCPServers) > 0 {
			b, err := json.Marshal(task.AgentConfigSnapshot.MCPServers)
			if err == nil {
				args = append(args, "--mcp", string(b))
			}
		}

		// Pass the computer use setting. An explicit value wins; if not set,
		// defaults to true.
		computerUseEnabled := true
		if task.AgentConfigSnapshot.ComputerUseEnabled != nil {
			computerUseEnabled = *task.AgentConfigSnapshot.ComputerUseEnabled
		}
		if computerUseEnabled {
			args = append(args, "--computer-use")
		} else {
			args = append(args, "--no-computer-use")
		}

		// Forward the AWS Bedrock OIDC role ARN, if any. When a region is also
		// configured, pair it with --bedrock-role-region so the Warp client's
		// STS AssumeRoleWithWebIdentity call targets the right regional endpoint.
		if ip := task.AgentConfigSnapshot.InferenceProviders; ip != nil {
			if ip.Aws != nil && !ip.Aws.Disabled {
				if role := strings.TrimSpace(ip.Aws.RoleARN); role != "" {
					args = append(args, "--bedrock-inference-role", role)
					if region := strings.TrimSpace(ip.Aws.Region); region != "" {
						args = append(args, "--bedrock-role-region", region)
					}
				}
			}
			if v := ip.Vertex; v != nil {
				projectID := strings.TrimSpace(v.ProjectID)
				location := strings.TrimSpace(v.Location)
				projectNumber := strings.TrimSpace(v.ProjectNumber)
				poolID := strings.TrimSpace(v.PoolID)
				providerID := strings.TrimSpace(v.ProviderID)
				if projectID != "" && location != "" && projectNumber != "" && poolID != "" && providerID != "" {
					args = append(args,
						"--vertex-inference-project", projectID,
						"--vertex-inference-location", location,
						"--vertex-inference-project-number", projectNumber,
						"--vertex-inference-pool-id", poolID,
						"--vertex-inference-provider-id", providerID,
					)
					if sa := strings.TrimSpace(v.ServiceAccountEmail); sa != "" {
						args = append(args, "--vertex-inference-service-account", sa)
					}
				}
			}
		}

		// Pass harness setting if explicitly configured.
		if task.AgentConfigSnapshot.Harness != nil && task.AgentConfigSnapshot.Harness.Type != nil {
			if harness := strings.TrimSpace(*task.AgentConfigSnapshot.Harness.Type); harness != "" {
				args = append(args, "--harness", harness)
			}
		}

		// Pass public session-sharing if configured. This is additive to the
		// collaborator-oriented --share args already set by the worker launcher
		// (team:edit). The bundled Warp client applies an anyone-with-link ACL
		// after the session bootstraps; the workspace-level
		// AnyoneWithLinkSharingEnabled setting still gates whether the ACL
		// write succeeds. FULL is rejected at the public API layer, so we only
		// expect VIEWER or EDITOR here and silently skip unsupported values
		// as a defensive fallback.
		if task.AgentConfigSnapshot.SessionSharing != nil &&
			task.AgentConfigSnapshot.SessionSharing.PublicAccess != nil {
			if level := shareAccessLevelForEmission(*task.AgentConfigSnapshot.SessionSharing.PublicAccess); level != "" {
				args = append(args, "--share", fmt.Sprintf("public:%s", level))
			}
		}

		if task.AgentConfigSnapshot.SnapshotDisabled != nil && *task.AgentConfigSnapshot.SnapshotDisabled {
			args = append(args, "--no-snapshot")
		}
		if task.AgentConfigSnapshot.SnapshotUploadTimeoutSecs != nil && *task.AgentConfigSnapshot.SnapshotUploadTimeoutSecs > 0 {
			args = append(args, "--snapshot-upload-timeout", fmt.Sprintf("%ds", *task.AgentConfigSnapshot.SnapshotUploadTimeoutSecs))
		}
		if task.AgentConfigSnapshot.SnapshotScriptTimeoutSecs != nil && *task.AgentConfigSnapshot.SnapshotScriptTimeoutSecs > 0 {
			args = append(args, "--snapshot-script-timeout", fmt.Sprintf("%ds", *task.AgentConfigSnapshot.SnapshotScriptTimeoutSecs))
		}
	}

	if task.AgentConfigSnapshot != nil && task.AgentConfigSnapshot.EnvironmentID != nil {
		env := strings.TrimSpace(*task.AgentConfigSnapshot.EnvironmentID)
		if env != "" {
			args = append(args, "--environment", env)
		}
	}
	args = append(args, repositoryHeadOverrideArgsForTask(task)...)

	args = append(args, opts.AdditionalOzArgs...)

	// Keep the agent alive after task completion to allow follow-ups.
	// Priority: task config idle_timeout_minutes > worker IdleOnComplete > oz CLI default (45m).
	idleOnComplete, hasIdleOnCompleteValue := resolveIdleOnComplete(task, opts)
	if !hasIdleOnCompleteValue {
		args = append(args, "--idle-on-complete")
	} else {
		args = append(args, "--idle-on-complete", idleOnComplete)
	}

	return args
}

// repositoryHeadOverrideArgsForTask forwards server-computed repository checkout
// overrides to the CLI as one --repository-head-override-json flag per repository,
// followed by --remove-repository-origins when any override is present. The server
// has already validated and frozen these values (currently only for benchmark
// trials), so this only re-marshals them into the wire shape the CLI expects.
func repositoryHeadOverrideArgsForTask(task *types.Task) []string {
	if task == nil || task.AgentConfigSnapshot == nil {
		return nil
	}
	overrides := task.AgentConfigSnapshot.RepositoryHeadOverrides
	if len(overrides) == 0 {
		return nil
	}

	args := make([]string, 0, 2*len(overrides)+1)
	for _, override := range overrides {
		jsonValue, err := json.Marshal(override)
		if err != nil {
			continue
		}
		args = append(args, "--repository-head-override-json", string(jsonValue))
	}
	return append(args, "--remove-repository-origins")
}

// shareAccessLevelForEmission maps an internal AccessLevel to the string
// accepted by the CLI's --share flag. Returns empty string for values that
// the CLI cannot represent (e.g. FULL), in which case the caller should
// omit the emission entirely.
func shareAccessLevelForEmission(access types.AccessLevel) string {
	switch access {
	case types.AccessLevelViewer:
		return "view"
	case types.AccessLevelEditor:
		return "edit"
	default:
		return ""
	}
}

func resolveIdleOnComplete(task *types.Task, opts TaskAugmentOptions) (string, bool) {
	if task != nil &&
		task.AgentConfigSnapshot != nil &&
		task.AgentConfigSnapshot.IdleTimeoutMinutes != nil &&
		*task.AgentConfigSnapshot.IdleTimeoutMinutes >= 0 {
		return fmt.Sprintf("%dm", *task.AgentConfigSnapshot.IdleTimeoutMinutes), true
	}

	if opts.IdleOnComplete != "" {
		return opts.IdleOnComplete, true
	}

	return "", false
}
