package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"

	"github.com/go-playground/validator/v10"
	"github.com/warpdotdev/oz-agent-worker/internal/types"
	"gopkg.in/yaml.v3"
)

// FileConfig represents the top-level YAML configuration file.
type FileConfig struct {
	WorkerID              string `yaml:"worker_id"`
	Cleanup               *bool  `yaml:"cleanup"`
	MaxConcurrentTasks    *int   `yaml:"max_concurrent_tasks"`
	MaxPrewarmedSandboxes *int   `yaml:"max_prewarmed_sandboxes" validate:"omitempty,min=0"`
	OneShot               *bool  `yaml:"one_shot"`
	CollectTaskLogs       *bool  `yaml:"collect_task_logs"`
	// IdleOnComplete controls how long the oz CLI process stays alive after a task's
	// conversation finishes, to allow follow-up interactions via the shared session.
	// Uses humantime format (e.g. "45m", "10m", "0s"). When nil, the oz CLI default
	// of 45 minutes is used.
	// TODO: Remove idle_on_complete from worker config/schema after task-level
	// config.idle_timeout_minutes is fully rolled out and legacy worker-level
	// overrides are no longer needed.
	IdleOnComplete     *string               `yaml:"idle_on_complete"`
	CredentialProxyURL string                `yaml:"credential_proxy_url" validate:"omitempty,no_whitespace"`
	CapacityLimits     *CapacityLimitsConfig `yaml:"capacity_limits"`
	Backend            BackendConfig         `yaml:"backend"`
}

// CapacityLimitsConfig holds optional worker-advertised compute capacity limits.
// When present, both CPU and Memory must be specified as positive whole vCPU
// and positive whole GiB values respectively.
type CapacityLimitsConfig struct {
	CPU    string `yaml:"cpu"`
	Memory string `yaml:"memory"`
}

// Parse validates and converts CapacityLimitsConfig into its wire payload.
func (c *CapacityLimitsConfig) Parse() (*types.WorkerCapacity, error) {
	if c == nil {
		return nil, nil
	}
	cpuEmpty := strings.TrimSpace(c.CPU) == ""
	memEmpty := strings.TrimSpace(c.Memory) == ""
	if cpuEmpty && memEmpty {
		return nil, errors.New("capacity_limits requires both cpu and memory to be set")
	}
	if cpuEmpty {
		return nil, errors.New("capacity_limits.cpu is required when capacity_limits is set")
	}
	if memEmpty {
		return nil, errors.New("capacity_limits.memory is required when capacity_limits is set")
	}

	vcpus, ok := parsePositiveWholeInt(c.CPU)
	if !ok {
		return nil, fmt.Errorf("invalid capacity_limits.cpu %q: v1 requires a positive whole vCPU integer (e.g. \"8\")", c.CPU)
	}

	if !strings.HasSuffix(c.Memory, "Gi") {
		return nil, fmt.Errorf("invalid capacity_limits.memory %q: v1 requires a positive whole GiB value (e.g. \"24Gi\")", c.Memory)
	}
	memoryGB, ok := parsePositiveWholeInt(strings.TrimSuffix(c.Memory, "Gi"))
	if !ok {
		return nil, fmt.Errorf("invalid capacity_limits.memory %q: v1 requires a positive whole GiB value (e.g. \"24Gi\")", c.Memory)
	}

	return &types.WorkerCapacity{
		Version:  types.WorkerCapacityVersion,
		VCPUs:    vcpus,
		MemoryGB: memoryGB,
	}, nil
}

func parsePositiveWholeInt(raw string) (int, bool) {
	if raw == "" {
		return 0, false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
	}
	val, err := strconv.Atoi(raw)
	if err != nil || val <= 0 {
		return 0, false
	}
	return val, true
}

// BackendConfig contains the backend selection.
// At most one backend field may be non-nil; configuring multiple backends simultaneously is an error.
type BackendConfig struct {
	Docker     *DockerConfig     `yaml:"docker"`
	Direct     *DirectConfig     `yaml:"direct"`
	Kubernetes *KubernetesConfig `yaml:"kubernetes"`
	Command    *CommandConfig    `yaml:"command"`
}

// CommandConfig holds command-backend-specific configuration. The command
// backend dispatches tasks to an operator-owned runtime over any transport by
// invoking dispatch_command.
type CommandConfig struct {
	DispatchCommand string     `yaml:"dispatch_command" validate:"required"`
	CancelCommand   string     `yaml:"cancel_command"`
	DispatchTimeout string     `yaml:"dispatch_timeout"`
	Environment     []EnvEntry `yaml:"environment" validate:"dive"`
}

// DockerConfig holds Docker-backend-specific configuration.
type DockerConfig struct {
	Volumes []string `yaml:"volumes"`
	// ImagePullPolicy controls how the Docker backend resolves the main task image and any
	// Warp/additional sidecar images before use. Accepted values are the same as the
	// Kubernetes backend's image_pull_policy: Always, IfNotPresent, Never. Unlike the
	// Kubernetes backend, an omitted value defaults to Always here, preserving the Docker
	// backend's original unconditional-pull behavior for existing installations.
	ImagePullPolicy      string            `yaml:"image_pull_policy" validate:"omitempty,oneof=Always Never IfNotPresent"`
	SidecarImage         string            `yaml:"sidecar_image" validate:"omitempty,no_whitespace"`
	SidecarImageMappings map[string]string `yaml:"sidecar_image_mappings"`
	Environment          []EnvEntry        `yaml:"environment" validate:"dive"`
}

// DirectConfig holds direct-backend-specific configuration.
type DirectConfig struct {
	WorkspaceRoot   string     `yaml:"workspace_root"`
	TargetDir       string     `yaml:"target_dir"`
	OzPath          string     `yaml:"oz_path"`
	SetupCommand    string     `yaml:"setup_command"`
	TeardownCommand string     `yaml:"teardown_command"`
	Environment     []EnvEntry `yaml:"environment" validate:"dive"`
}

// KubernetesConfig holds Kubernetes-backend-specific configuration.
type KubernetesConfig struct {
	Namespace       string                 `yaml:"namespace"`
	Kubeconfig      string                 `yaml:"kubeconfig"`
	ClientConfig    KubernetesClientConfig `yaml:"clientConfig"`
	DefaultImage    string                 `yaml:"default_image" validate:"omitempty,no_whitespace"`
	ImagePullPolicy string                 `yaml:"image_pull_policy" validate:"omitempty,oneof=Always Never IfNotPresent"`
	// UseImageVolumes is nil when support should be detected by the startup preflight.
	UseImageVolumes       *bool             `yaml:"use_image_volumes"`
	PreflightImage        string            `yaml:"preflight_image" validate:"omitempty,no_whitespace"`
	PreflightTimeout      *string           `yaml:"preflight_timeout"`
	SidecarImage          string            `yaml:"sidecar_image" validate:"omitempty,no_whitespace"`
	SidecarImageMappings  map[string]string `yaml:"sidecar_image_mappings"`
	SetupCommand          string            `yaml:"setup_command"`
	TeardownCommand       string            `yaml:"teardown_command"`
	ExtraLabels           map[string]string `yaml:"extra_labels"`
	ExtraAnnotations      map[string]string `yaml:"extra_annotations"`
	ActiveDeadlineSeconds *int64            `yaml:"active_deadline_seconds"`
	TTLSecondsAfterFinish *int32            `yaml:"ttl_seconds_after_finished"`
	WorkspaceSizeLimit    string            `yaml:"workspace_size_limit"`
	// TaskVolume, when set, gives each task pod a dedicated volume that backs the
	// workspace instead of an emptyDir, along with any other paths it lists. It cannot
	// be combined with WorkspaceSizeLimit.
	TaskVolume *KubernetesTaskVolumeConfig `yaml:"task_volume"`
	// WorkspaceVolume is the former name of TaskVolume. Setting both is an error.
	WorkspaceVolume      *KubernetesTaskVolumeConfig `yaml:"workspace_volume"`
	UnschedulableTimeout *string                     `yaml:"unschedulable_timeout"`
	// CodingCLISidecars is a compatibility alias for mappings from the official
	// Warp CLI and ACP repositories for each harness to a custom image.
	// It cannot be combined with SidecarImageMappings and does not inject sidecars.
	CodingCLISidecars map[string]string `yaml:"coding_cli_sidecars"`
	// PodTemplate holds a raw Kubernetes PodSpec that is merged with the worker's
	// required fields at runtime. Declarative task Job configuration such as
	// serviceAccountName, imagePullSecrets, node selectors, tolerations,
	// resources, and env must be configured here.
	PodTemplate *RawYAMLNode `yaml:"pod_template"`
	// PreflightResources holds optional cpu/memory requests and limits for the
	// startup preflight Job containers.
	PreflightResources *RawYAMLNode `yaml:"preflight_resources"`
}

type KubernetesClientConfig struct {
	QPS   float32 `yaml:"QPS" validate:"min=0"`
	Burst int     `yaml:"burst" validate:"min=0"`
}

// KubernetesTaskVolumeConfig describes the dedicated per-pod task volume. Sizes are
// Kubernetes quantities such as "20Gi".
type KubernetesTaskVolumeConfig struct {
	// StorageClass names the StorageClass to provision from. Empty uses the cluster default.
	StorageClass string `yaml:"storage_class" validate:"omitempty,no_whitespace"`
	BaseSize     string `yaml:"base_size" validate:"required"`
	// SizePerComputeUnit is added to BaseSize once per compute unit of the task
	// container, where one unit is 1 vCPU or 2 GiB of memory, whichever count is larger.
	SizePerComputeUnit string `yaml:"size_per_compute_unit"`
	// Paths lists the absolute paths in the task container to back with the volume.
	// It must include the workspace, and may add directories that grow outside it,
	// such as a home directory that fills with package and build caches. Empty means
	// the workspace alone.
	Paths []string `yaml:"paths" validate:"dive,required"`
}

// RawYAMLNode captures a raw YAML sub-tree without applying KnownFields validation
// to its content. This is necessary because gopkg.in/yaml.v3's strict KnownFields
// mode would otherwise try to match Kubernetes field names against yaml.Node's own
// struct fields rather than treating the sub-tree as opaque YAML.
type RawYAMLNode struct {
	Node *yaml.Node
}

// UnmarshalYAML captures the raw YAML node, bypassing KnownFields strict validation.
func (r *RawYAMLNode) UnmarshalYAML(value *yaml.Node) error {
	r.Node = value
	return nil
}

// EnvEntry represents a single environment variable in the config file.
// If Value is nil, the variable is inherited from the host process environment.
type EnvEntry struct {
	Name  string  `yaml:"name" validate:"required,no_whitespace"`
	Value *string `yaml:"value"`
}

// configValidator is the package-level validator instance, initialized once.
var configValidator = newConfigValidator()

func newConfigValidator() *validator.Validate {
	v := validator.New()

	// no_whitespace rejects strings that contain spaces or tabs.
	_ = v.RegisterValidation("no_whitespace", func(fl validator.FieldLevel) bool {
		return !strings.ContainsAny(fl.Field().String(), " \t")
	})

	// Struct-level validator for BackendConfig: at most one backend field may be non-nil.
	// Uses reflection so that future backend fields are automatically covered.
	v.RegisterStructValidation(func(sl validator.StructLevel) {
		cfg := sl.Current()
		configured := 0
		for i := 0; i < cfg.NumField(); i++ {
			if cfg.Field(i).Kind() == reflect.Pointer && !cfg.Field(i).IsNil() {
				configured++
			}
		}
		if configured > 1 {
			sl.ReportError(sl.Current().Interface(), "Backend", "Backend", "only_one_backend", "")
		}
	}, BackendConfig{})

	return v
}

// Load reads and validates a YAML config file.
func Load(path string) (*FileConfig, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- the config path is an explicit operator-supplied CLI/config input.
	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}

	var cfg FileConfig
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("failed to parse config file: %w", err)
	}

	if cfg.CapacityLimits == nil {
		// Pointer decoding collapses an explicit YAML null into an omitted value.
		var presence struct {
			CapacityLimits yaml.Node `yaml:"capacity_limits"`
		}
		if err := yaml.Unmarshal(data, &presence); err != nil {
			return nil, fmt.Errorf("failed to parse config file: %w", err)
		}
		if presence.CapacityLimits.Kind != 0 {
			return nil, errors.New("invalid config: capacity_limits requires both cpu and memory to be set")
		}
	}

	if err := configValidator.Struct(cfg); err != nil {
		return nil, fmt.Errorf("invalid config: %w", formatValidationErrors(err))
	}
	if cfg.CapacityLimits != nil {
		if _, err := cfg.CapacityLimits.Parse(); err != nil {
			return nil, fmt.Errorf("invalid config: %w", err)
		}
	}

	return &cfg, nil
}

// formatValidationErrors converts validator.ValidationErrors into a human-readable error.
func formatValidationErrors(err error) error {
	var validationErrors validator.ValidationErrors
	if !errors.As(err, &validationErrors) {
		return err
	}

	msgs := make([]string, 0, len(validationErrors))
	for _, e := range validationErrors {
		switch e.Tag() {
		case "required":
			msgs = append(msgs, fmt.Sprintf("%s is required", e.Namespace()))
		case "no_whitespace":
			msgs = append(msgs, fmt.Sprintf("%s must not contain whitespace", e.Namespace()))
		case "only_one_backend":
			msgs = append(msgs, "at most one backend may be configured")
		default:
			msgs = append(msgs, fmt.Sprintf("%s failed validation %q", e.Namespace(), e.Tag()))
		}
	}
	return fmt.Errorf("%s", strings.Join(msgs, "; "))
}

// ResolveEnv converts environment entries to a map, resolving host-inherited values.
func ResolveEnv(entries []EnvEntry) map[string]string {
	result := make(map[string]string, len(entries))
	for _, entry := range entries {
		if entry.Value != nil {
			result[entry.Name] = *entry.Value
		} else {
			result[entry.Name] = os.Getenv(entry.Name)
		}
	}
	return result
}
