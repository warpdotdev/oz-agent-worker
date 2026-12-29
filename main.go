package main

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/alecthomas/kong"
	"github.com/distribution/reference"
	"github.com/warpdotdev/oz-agent-worker/internal/common"
	"github.com/warpdotdev/oz-agent-worker/internal/config"
	"github.com/warpdotdev/oz-agent-worker/internal/log"
	"github.com/warpdotdev/oz-agent-worker/internal/metrics"
	"github.com/warpdotdev/oz-agent-worker/internal/types"
	"github.com/warpdotdev/oz-agent-worker/internal/worker"
	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	sigsk8syaml "sigs.k8s.io/yaml"
)

// Version is the build-time version string. Override at link time with
// -ldflags="-X main.Version=...".
var Version = "dev"

var CLI struct {
	ConfigFile              string   `help:"Path to YAML config file" type:"path"`
	Backend                 string   `help:"Backend type (docker, direct, kubernetes, or command)" enum:"docker,direct,kubernetes,command," default:""`
	KubernetesQPS           float32  `help:"Kubernetes API requests per second (0 uses the client-go default of 5)"`
	KubernetesBurst         int      `help:"Kubernetes API request burst (0 uses the client-go default of 10)"`
	APIKey                  string   `help:"API key for authentication" env:"WARP_API_KEY" required:""`
	WorkerID                string   `help:"Worker host identifier (required via flag or config file)"`
	WebSocketURL            string   `default:"wss://oz.warp.dev/api/v1/selfhosted/worker/ws" hidden:""`
	ServerRootURL           string   `default:"https://app.warp.dev" hidden:""`
	LogLevel                string   `help:"Log level (debug, info, warn, error)" default:"info" enum:"debug,info,warn,error"`
	TargetDir               string   `help:"Run all tasks in this directory instead of creating per-task workspaces (direct backend only)"`
	NoCleanup               bool     `help:"Do not remove containers after execution (for debugging)"`
	Volumes                 []string `help:"Volume mounts for task containers (format: HOST_PATH:CONTAINER_PATH or HOST_PATH:CONTAINER_PATH:MODE)" short:"v"`
	Env                     []string `help:"Environment variables for task containers (format: KEY=VALUE or KEY to pass through from host)" short:"e"`
	MaxConcurrentTasks      int      `help:"Maximum number of tasks to run concurrently (0 for unlimited)" default:"0"`
	MaxPrewarmedSandboxes   int      `help:"Maximum number of standby sandboxes to hold at once (0 shares the max-concurrent-tasks limit)" default:"0"`
	OneShot                 bool     `help:"Exit after running one task (direct backend only)"`
	CollectTaskLogs         *bool    `help:"Collect per-task logs requested by the server (default: true)" env:"OZ_COLLECT_TASK_LOGS"`
	IdleOnComplete          string   `help:"How long to keep the oz agent alive after a task completes, for follow-ups (e.g. 45m, 10m, 0s). Defaults to 45m when not set."`
	CredentialProxyURL      string   `help:"URL of a self-hosted warp-credential-proxy instance (e.g. http://proxy.internal:3128)" env:"OZ_CREDENTIAL_PROXY_URL"`
	SessionSharingServerURL string   `help:"Session sharing server WebSocket URL to pass through to the oz CLI (e.g. ws://127.0.0.1:8081)" hidden:""`
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	kong.Parse(&CLI,
		kong.Name("oz-agent-worker"),
		kong.Description("Self-hosted worker for Warp ambient agents."),
		kong.UsageOnError(),
		kong.Vars{},
	)

	log.SetLevel(CLI.LogLevel)

	// Parse config file if provided.
	var fileConfig *config.FileConfig
	if CLI.ConfigFile != "" {
		var err error
		fileConfig, err = config.Load(CLI.ConfigFile)
		if err != nil {
			log.Fatalf(ctx, "%v", err)
		}
	}

	workerConfig, err := mergeConfig(fileConfig)
	if err != nil {
		log.Fatalf(ctx, "%v", err)
	}

	// Set up the metrics pipeline before constructing the worker so that early
	// reconnect attempts in Run() are observed. Failures here are
	// non-fatal: the worker must continue even if metrics export breaks.
	metricsShutdown, tracingHandle, err := metrics.Init(ctx, metrics.Config{
		WorkerID: workerConfig.WorkerID,
		Backend:  workerConfig.BackendType,
		Version:  Version,
	})
	if err != nil {
		log.Errorf(ctx, "Failed to initialize telemetry export: %v (continuing)", err)
	}
	metrics.SetMaxConcurrent(workerConfig.MaxConcurrentTasks)
	metrics.SetWorkerInfo(Version, workerConfig.BackendType, workerConfig.WorkerID)
	workerConfig.Tracing = tracingHandle

	w, err := worker.New(ctx, workerConfig)
	if err != nil {
		log.Fatalf(ctx, "Failed to create worker: %v", err)
	}

	if err := w.Run(); err != nil {
		log.Errorf(ctx, "Worker stopped with error: %v", err)
	}

	// Flush and stop the metrics exporter after the worker has stopped
	// recording new data points. We use a fresh context with a short timeout
	// because ctx may already be cancelled by the time we get here.
	if metricsShutdown != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := metricsShutdown(shutdownCtx); err != nil {
			log.Warnf(ctx, "Failed to shut down metrics exporter cleanly: %v", err)
		}
		cancel()
	}

	log.Infof(ctx, "Worker shutdown complete")
}

// mergeConfig merges CLI flags with an optional config file.
// Priority: CLI flags > config file > defaults.
func mergeConfig(fileConfig *config.FileConfig) (worker.Config, error) {
	// Merge worker_id: CLI > config file.
	workerID := CLI.WorkerID
	if workerID == "" && fileConfig != nil {
		workerID = fileConfig.WorkerID
	}
	if workerID == "" {
		return worker.Config{}, fmt.Errorf("worker-id is required (via --worker-id flag or config file)")
	}
	if strings.HasPrefix(workerID, "warp") {
		return worker.Config{}, fmt.Errorf("invalid worker-id: values starting with 'warp' are reserved and cannot be used")
	}

	// Resolve backend type: CLI --backend > config file backend key > default "docker".
	backendType := CLI.Backend
	if backendType == "" && fileConfig != nil {
		if fileConfig.Backend.Direct != nil {
			backendType = "direct"
		} else if fileConfig.Backend.Kubernetes != nil {
			backendType = "kubernetes"
		} else if fileConfig.Backend.Command != nil {
			backendType = "command"
		} else if fileConfig.Backend.Docker != nil {
			backendType = "docker"
		}
	}
	if backendType == "" {
		backendType = "docker"
	}

	// Merge cleanup: --no-cleanup flag > config file cleanup > default (cleanup=true).
	noCleanup := CLI.NoCleanup
	if !noCleanup && fileConfig != nil && fileConfig.Cleanup != nil {
		noCleanup = !*fileConfig.Cleanup
	}

	// Parse CLI env flags.
	cliEnv, err := parseEnvFlags(CLI.Env)
	if err != nil {
		return worker.Config{}, err
	}

	// Resolve max_concurrent_tasks: CLI (non-zero) > config file > 0 (unlimited).
	maxConcurrentTasks := CLI.MaxConcurrentTasks
	if maxConcurrentTasks == 0 && fileConfig != nil && fileConfig.MaxConcurrentTasks != nil {
		maxConcurrentTasks = *fileConfig.MaxConcurrentTasks
	}
	maxPrewarmedSandboxes := CLI.MaxPrewarmedSandboxes
	if maxPrewarmedSandboxes == 0 && fileConfig != nil && fileConfig.MaxPrewarmedSandboxes != nil {
		maxPrewarmedSandboxes = *fileConfig.MaxPrewarmedSandboxes
	}
	if maxPrewarmedSandboxes < 0 {
		return worker.Config{}, fmt.Errorf("max-prewarmed-sandboxes must not be negative")
	}
	// Resolve one_shot: CLI true > config file > false. One-shot workers only
	// ever run one task, so make that explicit in the concurrency configuration
	// in addition to enforcing lifetime exclusivity in the worker.
	oneShot := CLI.OneShot
	if !oneShot && fileConfig != nil && fileConfig.OneShot != nil {
		oneShot = *fileConfig.OneShot
	}
	if oneShot {
		maxConcurrentTasks = 1
	}
	collectTaskLogs := true
	if CLI.CollectTaskLogs != nil {
		collectTaskLogs = *CLI.CollectTaskLogs
	} else if fileConfig != nil && fileConfig.CollectTaskLogs != nil {
		collectTaskLogs = *fileConfig.CollectTaskLogs
	}

	// Resolve idle_on_complete: CLI (non-empty) > config file > "" (oz CLI default = 45m).
	idleOnComplete := CLI.IdleOnComplete
	if idleOnComplete == "" && fileConfig != nil && fileConfig.IdleOnComplete != nil {
		idleOnComplete = *fileConfig.IdleOnComplete
	}

	credentialProxyURL := CLI.CredentialProxyURL
	if credentialProxyURL == "" && fileConfig != nil {
		credentialProxyURL = fileConfig.CredentialProxyURL
	}
	if _, err := worker.ValidateCredentialProxyURLForBackend(credentialProxyURL, backendType); err != nil {
		return worker.Config{}, err
	}

	var capacity *types.WorkerCapacity
	if fileConfig != nil && fileConfig.CapacityLimits != nil {
		var err error
		capacity, err = fileConfig.CapacityLimits.Parse()
		if err != nil {
			return worker.Config{}, err
		}
	}

	wc := worker.Config{
		APIKey:                  CLI.APIKey,
		WorkerID:                workerID,
		WebSocketURL:            CLI.WebSocketURL,
		ServerRootURL:           CLI.ServerRootURL,
		LogLevel:                CLI.LogLevel,
		BackendType:             backendType,
		MaxConcurrentTasks:      maxConcurrentTasks,
		MaxPrewarmedSandboxes:   maxPrewarmedSandboxes,
		Capacity:                capacity,
		OneShot:                 oneShot,
		CollectTaskLogs:         collectTaskLogs,
		IdleOnComplete:          idleOnComplete,
		CredentialProxyURL:      credentialProxyURL,
		SessionSharingServerURL: CLI.SessionSharingServerURL,
	}

	var (
		sidecarImageMappings    map[string]string
		legacySidecarImage      string
		legacyCodingCLISidecars map[string]string
	)
	switch backendType {
	case "kubernetes":
		var (
			namespace             string
			kubeconfig            string
			qps                   float32
			burst                 int
			defaultImage          string
			imagePullPolicy       string
			useImageVolumes       *bool
			preflightImage        string
			preflightTimeout      time.Duration
			setupCmd              string
			teardownCmd           string
			extraLabels           map[string]string
			extraAnnotations      map[string]string
			activeDeadlineSeconds *int64
			ttlSecondsAfterFinish *int32
			workspaceSizeLimit    *resource.Quantity
			taskVolume            *worker.KubernetesTaskVolumeConfig
			unschedulableTimeout  *time.Duration
			podTemplate           *corev1.PodSpec
			preflightResources    *corev1.ResourceRequirements
		)

		if fileConfig != nil && fileConfig.Backend.Kubernetes != nil {
			kc := fileConfig.Backend.Kubernetes
			namespace = kc.Namespace
			kubeconfig = kc.Kubeconfig
			qps = kc.ClientConfig.QPS
			burst = kc.ClientConfig.Burst
			defaultImage = kc.DefaultImage
			imagePullPolicy = kc.ImagePullPolicy
			useImageVolumes = kc.UseImageVolumes
			preflightImage = kc.PreflightImage
			if kc.PreflightTimeout != nil {
				duration, err := time.ParseDuration(*kc.PreflightTimeout)
				if err != nil {
					return worker.Config{}, fmt.Errorf("invalid backend.kubernetes.preflight_timeout %q: %w", *kc.PreflightTimeout, err)
				}
				if duration <= 0 {
					return worker.Config{}, fmt.Errorf("backend.kubernetes.preflight_timeout must be positive, got %q", *kc.PreflightTimeout)
				}
				preflightTimeout = duration
			}
			legacySidecarImage = kc.SidecarImage
			sidecarImageMappings = kc.SidecarImageMappings
			legacyCodingCLISidecars = kc.CodingCLISidecars
			setupCmd = kc.SetupCommand
			teardownCmd = kc.TeardownCommand
			extraLabels = copyStringMap(kc.ExtraLabels)
			extraAnnotations = copyStringMap(kc.ExtraAnnotations)
			activeDeadlineSeconds = kc.ActiveDeadlineSeconds
			ttlSecondsAfterFinish = kc.TTLSecondsAfterFinish
			if kc.WorkspaceSizeLimit != "" {
				quantity, err := resource.ParseQuantity(kc.WorkspaceSizeLimit)
				if err != nil {
					return worker.Config{}, fmt.Errorf("invalid backend.kubernetes.workspace_size_limit %q: %w", kc.WorkspaceSizeLimit, err)
				}
				workspaceSizeLimit = &quantity
			}
			taskVolumeConfig, taskVolumeKey := kc.TaskVolume, "backend.kubernetes.task_volume"
			if kc.WorkspaceVolume != nil {
				if kc.TaskVolume != nil {
					return worker.Config{}, fmt.Errorf("backend.kubernetes.workspace_volume is the former name of backend.kubernetes.task_volume; set only task_volume")
				}
				taskVolumeConfig, taskVolumeKey = kc.WorkspaceVolume, "backend.kubernetes.workspace_volume"
			}
			if taskVolumeConfig != nil {
				if kc.WorkspaceSizeLimit != "" {
					return worker.Config{}, fmt.Errorf("%s cannot be combined with backend.kubernetes.workspace_size_limit, which only limits an emptyDir workspace", taskVolumeKey)
				}
				volume, err := taskVolumeFromConfig(taskVolumeConfig, taskVolumeKey)
				if err != nil {
					return worker.Config{}, err
				}
				taskVolume = volume
			}
			if kc.UnschedulableTimeout != nil {
				duration, err := time.ParseDuration(*kc.UnschedulableTimeout)
				if err != nil {
					return worker.Config{}, fmt.Errorf("invalid backend.kubernetes.unschedulable_timeout %q: %w", *kc.UnschedulableTimeout, err)
				}
				unschedulableTimeout = &duration
			}
			if kc.PodTemplate != nil {
				yamlBytes, err := yaml.Marshal(kc.PodTemplate.Node)
				if err != nil {
					return worker.Config{}, fmt.Errorf("failed to marshal backend.kubernetes.pod_template: %w", err)
				}
				var ps corev1.PodSpec
				if err := sigsk8syaml.Unmarshal(yamlBytes, &ps); err != nil {
					return worker.Config{}, fmt.Errorf("invalid backend.kubernetes.pod_template: %w", err)
				}
				podTemplate = &ps
			}
			if kc.PreflightResources != nil {
				yamlBytes, err := yaml.Marshal(kc.PreflightResources.Node)
				if err != nil {
					return worker.Config{}, fmt.Errorf("failed to marshal backend.kubernetes.preflight_resources: %w", err)
				}
				var rr corev1.ResourceRequirements
				if err := sigsk8syaml.Unmarshal(yamlBytes, &rr); err != nil {
					return worker.Config{}, fmt.Errorf("invalid backend.kubernetes.preflight_resources: %w", err)
				}
				preflightResources = &rr
			}
		}

		if CLI.KubernetesQPS != 0 {
			qps = CLI.KubernetesQPS
		}
		if CLI.KubernetesBurst != 0 {
			burst = CLI.KubernetesBurst
		}
		if qps < 0 || burst < 0 {
			return worker.Config{}, fmt.Errorf("kubernetes QPS and burst must not be negative")
		}
		wc.Kubernetes = &worker.KubernetesBackendConfig{
			WorkerID:              workerID,
			Namespace:             namespace,
			Kubeconfig:            kubeconfig,
			ClientConfig:          worker.KubernetesClientConfig{QPS: qps, Burst: burst},
			DefaultImage:          defaultImage,
			ImagePullPolicy:       imagePullPolicy,
			UseImageVolumes:       useImageVolumes,
			PreflightImage:        preflightImage,
			PreflightTimeout:      preflightTimeout,
			SetupCommand:          setupCmd,
			TeardownCommand:       teardownCmd,
			NoCleanup:             noCleanup,
			ExtraLabels:           extraLabels,
			ExtraAnnotations:      extraAnnotations,
			ActiveDeadlineSeconds: activeDeadlineSeconds,
			TTLSecondsAfterFinish: ttlSecondsAfterFinish,
			WorkspaceSizeLimit:    workspaceSizeLimit,
			TaskVolume:            taskVolume,
			UnschedulableTimeout:  unschedulableTimeout,
			TaskEnv:               copyStringMap(cliEnv),
			PodTemplate:           podTemplate,
			PreflightResources:    preflightResources,
		}
	case "direct":
		// Merge env: config file first, then CLI overlay.
		mergedEnv := make(map[string]string)
		if fileConfig != nil && fileConfig.Backend.Direct != nil {
			mergedEnv = config.ResolveEnv(fileConfig.Backend.Direct.Environment)
		}
		for k, v := range cliEnv {
			mergedEnv[k] = v
		}

		var workspaceRoot, targetDir, ozPath, setupCmd, teardownCmd string
		if fileConfig != nil && fileConfig.Backend.Direct != nil {
			workspaceRoot = fileConfig.Backend.Direct.WorkspaceRoot
			targetDir = fileConfig.Backend.Direct.TargetDir
			ozPath = fileConfig.Backend.Direct.OzPath
			setupCmd = fileConfig.Backend.Direct.SetupCommand
			teardownCmd = fileConfig.Backend.Direct.TeardownCommand
		}

		// CLI --target-dir overrides config file.
		if CLI.TargetDir != "" {
			targetDir = CLI.TargetDir
		}

		wc.Direct = &worker.DirectBackendConfig{
			WorkspaceRoot:   workspaceRoot,
			TargetDir:       targetDir,
			OzPath:          ozPath,
			SetupCommand:    setupCmd,
			TeardownCommand: teardownCmd,
			NoCleanup:       noCleanup,
			Env:             mergedEnv,
		}

	case "command":
		// Merge env: config file first, then CLI overlay (CLI wins on key conflict).
		mergedEnv := make(map[string]string)
		var dispatchCmd, cancelCmd, dispatchTimeoutStr string
		if fileConfig != nil && fileConfig.Backend.Command != nil {
			cc := fileConfig.Backend.Command
			mergedEnv = config.ResolveEnv(cc.Environment)
			dispatchCmd = cc.DispatchCommand
			cancelCmd = cc.CancelCommand
			dispatchTimeoutStr = cc.DispatchTimeout
		}
		for k, v := range cliEnv {
			mergedEnv[k] = v
		}

		var dispatchTimeout time.Duration
		if dispatchTimeoutStr != "" {
			d, err := time.ParseDuration(dispatchTimeoutStr)
			if err != nil {
				return worker.Config{}, fmt.Errorf("invalid backend.command.dispatch_timeout %q: %w", dispatchTimeoutStr, err)
			}
			dispatchTimeout = d
		}

		wc.Command = &worker.CommandBackendConfig{
			DispatchCommand: dispatchCmd,
			CancelCommand:   cancelCmd,
			DispatchTimeout: dispatchTimeout,
			Env:             mergedEnv,
			ServerRootURL:   CLI.ServerRootURL,
			WorkerID:        workerID,
		}

	default: // docker
		// Merge env: config file first, then CLI overlay (CLI wins on key conflict).
		mergedEnv := make(map[string]string)
		if fileConfig != nil && fileConfig.Backend.Docker != nil {
			mergedEnv = config.ResolveEnv(fileConfig.Backend.Docker.Environment)
		}
		for k, v := range cliEnv {
			mergedEnv[k] = v
		}

		// Merge volumes: config file + CLI (concatenated).
		var volumes []string
		var imagePullPolicy string
		if fileConfig != nil && fileConfig.Backend.Docker != nil {
			volumes = append(volumes, fileConfig.Backend.Docker.Volumes...)
			imagePullPolicy = fileConfig.Backend.Docker.ImagePullPolicy
			legacySidecarImage = fileConfig.Backend.Docker.SidecarImage
			sidecarImageMappings = fileConfig.Backend.Docker.SidecarImageMappings
		}
		volumes = append(volumes, CLI.Volumes...)

		wc.Docker = &worker.DockerBackendConfig{
			NoCleanup:       noCleanup,
			Volumes:         volumes,
			Env:             mergedEnv,
			ImagePullPolicy: imagePullPolicy,
		}
	}

	if len(sidecarImageMappings) > 0 {
		if legacySidecarImage != "" {
			return worker.Config{}, fmt.Errorf("backend.%s.sidecar_image_mappings cannot be combined with sidecar_image", backendType)
		}
		if len(legacyCodingCLISidecars) > 0 {
			return worker.Config{}, fmt.Errorf("backend.%s.sidecar_image_mappings cannot be combined with coding_cli_sidecars", backendType)
		}
	} else {
		sidecarImageMappings = make(map[string]string)
		if legacySidecarImage != "" {
			sidecarImageMappings["warpdotdev/warp-agent"] = legacySidecarImage
		}
		for harness, image := range legacyCodingCLISidecars {
			if image == "" {
				continue
			}
			sidecarImageMappings[fmt.Sprintf("warpdotdev/warp-%s-cli-sidecar", harness)] = image
			sidecarImageMappings[fmt.Sprintf("warpdotdev/warp-%s-acp-sidecar", harness)] = image
		}
	}
	sidecarImageMappings = withACPSidecarFallbacks(sidecarImageMappings)
	wc.SidecarImageMappings, err = common.NewImageRemapper(sidecarImageMappings)
	if err != nil {
		return worker.Config{}, fmt.Errorf("invalid backend.%s.sidecar_image_mappings: %w", backendType, err)
	}
	return wc, nil
}

// taskVolumeFromConfig parses the task volume settings found under key: a positive base
// size, a non-negative per-unit increment, and the paths the volume backs, which default
// to the workspace alone.
func taskVolumeFromConfig(cfg *config.KubernetesTaskVolumeConfig, key string) (*worker.KubernetesTaskVolumeConfig, error) {
	baseSize, err := resource.ParseQuantity(cfg.BaseSize)
	if err != nil {
		return nil, fmt.Errorf("invalid %s.base_size %q: %w", key, cfg.BaseSize, err)
	}
	if baseSize.Sign() <= 0 {
		return nil, fmt.Errorf("%s.base_size must be positive, got %q", key, cfg.BaseSize)
	}
	volume := &worker.KubernetesTaskVolumeConfig{
		StorageClass: cfg.StorageClass,
		BaseSize:     baseSize,
	}
	if cfg.SizePerComputeUnit != "" {
		sizePerComputeUnit, err := resource.ParseQuantity(cfg.SizePerComputeUnit)
		if err != nil {
			return nil, fmt.Errorf("invalid %s.size_per_compute_unit %q: %w", key, cfg.SizePerComputeUnit, err)
		}
		if sizePerComputeUnit.Sign() < 0 {
			return nil, fmt.Errorf("%s.size_per_compute_unit must not be negative, got %q", key, cfg.SizePerComputeUnit)
		}
		volume.SizePerComputeUnit = sizePerComputeUnit
	}
	volume.Paths = append([]string(nil), cfg.Paths...)
	if len(volume.Paths) == 0 {
		volume.Paths = []string{worker.KubernetesWorkspacePath}
	}
	if err := worker.ValidateTaskVolumePaths(volume.Paths); err != nil {
		return nil, fmt.Errorf("invalid %s.paths: %w", key, err)
	}
	return volume, nil
}

// withACPSidecarFallbacks returns mappings with an entry added for each official ACP
// sidecar repository that is not mapped while its harness's CLI sidecar repository
// is. The ACP repository maps to the CLI destination, so an operator whose mirror
// only carries the CLI sidecar keeps running that harness, through a terminal, when
// the server assigns the ACP sidecar. A CLI destination without a version is pinned
// to latest, because the server pins ACP images by a digest the CLI image lacks.
// Invalid entries are left for NewImageRemapper to reject.
func withACPSidecarFallbacks(mappings map[string]string) map[string]string {
	const cliPrefix, cliSuffix = "docker.io/warpdotdev/warp-", "-cli-sidecar"
	mapped := make(map[string]bool, len(mappings))
	for source := range mappings {
		if named, err := reference.ParseNormalizedNamed(source); err == nil {
			mapped[named.String()] = true
		}
	}
	withFallbacks := maps.Clone(mappings)
	for source, destination := range mappings {
		named, err := reference.ParseNormalizedNamed(source)
		if err != nil {
			continue
		}
		harness, ok := strings.CutPrefix(named.String(), cliPrefix)
		if !ok {
			continue
		}
		if harness, ok = strings.CutSuffix(harness, cliSuffix); !ok || harness == "" {
			continue
		}
		acpSource := cliPrefix + harness + "-acp-sidecar"
		if mapped[acpSource] {
			continue
		}
		to, err := reference.ParseNormalizedNamed(destination)
		if err != nil {
			continue
		}
		withFallbacks[acpSource] = reference.TagNameOnly(to).String()
	}
	return withFallbacks
}

// parseEnvFlags parses -e/--env flag values into a map.
// "KEY=VALUE" is used as-is; bare "KEY" inherits from the host environment.
// Empty keys and keys containing whitespace are rejected.
func parseEnvFlags(raw []string) (map[string]string, error) {
	result := make(map[string]string, len(raw))
	for _, entry := range raw {
		if entry == "" {
			return nil, fmt.Errorf("invalid --env flag: empty value")
		}

		key, value, hasEquals := strings.Cut(entry, "=")
		if key == "" {
			return nil, fmt.Errorf("invalid --env flag: missing key in %q", entry)
		}
		if strings.ContainsAny(key, " \t") {
			return nil, fmt.Errorf("invalid --env flag: key contains whitespace in %q", entry)
		}

		if hasEquals {
			result[key] = value
		} else {
			result[key] = os.Getenv(key)
		}
	}
	return result, nil
}

func copyStringMap(values map[string]string) map[string]string {
	if len(values) == 0 {
		return nil
	}
	result := make(map[string]string, len(values))
	for key, value := range values {
		result[key] = value
	}
	return result
}
