package worker

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/warpdotdev/oz-agent-worker/internal/log"
	"github.com/warpdotdev/oz-agent-worker/internal/metrics"
	"github.com/warpdotdev/oz-agent-worker/internal/tasktelemetry/tracing"
	"github.com/warpdotdev/oz-agent-worker/internal/types"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
)

type kubernetesFailureObservationSource string

const (
	kubernetesFailureSourcePodWatch   kubernetesFailureObservationSource = "pod_watch"
	kubernetesFailureSourceJobWatch   kubernetesFailureObservationSource = "job_watch"
	kubernetesFailureSourceSafetyPoll kubernetesFailureObservationSource = "safety_poll"
)

const (
	defaultKubernetesNamespace       = "default"
	defaultWorkspaceMountPath        = "/workspace"
	defaultSetupEnvironmentFile      = "/workspace/.oz-env"
	watchSafetyInterval              = 30 * time.Second
	defaultUnschedulableFailureDelay = 10 * time.Minute
	startupPreflightPollInterval     = 500 * time.Millisecond
	startupPreflightTimeout          = 15 * time.Second
	kubernetesBackendTypeName        = "kubernetes"
	sidecarCopyTargetMountPath       = "/target"
	kubernetesStartupPreflightImage  = "busybox:1.36"
	defaultJobTTLSecondsAfterFinish  = int32(24 * 60 * 60)
	startupPreflightImageVolumeName  = "preflight-image"
	startupPreflightImageMountPath   = "/preflight-image"
	kubernetesWorkerIDLabel          = "oz-worker-id"
	kubernetesWorkerHashLabel        = "oz-worker-hash"
	kubernetesTaskIDLabel            = "oz-task-id"
	kubernetesTaskHashLabel          = "oz-task-hash"
	kubernetesExecutionIDLabel       = "oz-execution-id"
	kubernetesExecutionHashLabel     = "oz-execution-hash"

	// Task pod container names. kubernetesSetupPhaseTracker keys its phase
	// reporting on these, so both the pod-spec construction below and the
	// tracker must use these constants: a rename in one place would silently
	// break phase reporting in the other.
	kubernetesTaskContainerName  = "task"
	kubernetesSetupContainerName = "setup"
	kubernetesSidecarInitPrefix  = "copy-sidecar-"

	kubernetesWorkspaceInitContainerName = "prepare-workspace"
	taskVolumeRootMountPath              = "/oz-task-volume"
	// taskVolumeWorkspaceSubPath is the directory of the task volume that is mounted as
	// the workspace, so filesystem artifacts in the volume root (such as lost+found)
	// never appear in it.
	taskVolumeWorkspaceSubPath = "workspace"
	// Directories of the task volume holding the other paths it backs and the copied
	// sidecars, one numbered subdirectory each.
	taskVolumePathsDir    = "paths"
	taskVolumeSidecarsDir = "sidecars"
	// computeUnitMemoryBytes is the memory that counts as one compute unit, alongside 1 vCPU.
	computeUnitMemoryBytes = int64(2) << 30

	// maxLogBytes caps the amount of container log data read into memory per
	// container to avoid OOM when a task produces excessive output.
	maxLogBytes = 1 << 20 // 1 MiB

	kubernetesFailureDetailsSchemaVersion = 1
	maxKubernetesFailureReasonBytes       = 256
	maxKubernetesFailureConditions        = 16
	maxKubernetesFailureEvents            = 10
	maxFailureDetailsBytes                = 32 * 1024

	// platformAffinityWeight is the minimum node-affinity weight. The scheduler normalizes
	// node-affinity scores, so on its own the term still steers the pod toward a matching
	// node, while preferred terms from pod_template carry at least as much weight.
	platformAffinityWeight = int32(1)
)

func kubernetesWorkerOwnedEnvVars() []string {
	return concatEnvVars(
		environmentFileEnvVars(defaultSetupEnvironmentFile),
		workspaceRootEnvVars(defaultWorkspaceMountPath),
		workerBackendEnvVars(kubernetesBackendTypeName),
	)
}

// kubernetesTaskOwnedEnvVars returns exactly the worker-owned variables this backend puts on
// the task container — no operator TaskEnv and no server-supplied task env.
// TestBackendEnvPairsEveryOZName runs its pairing assertion over these, so a variable added
// here under only one of its two names fails the build.
func kubernetesTaskOwnedEnvVars(taskID string) []string {
	return concatEnvVars(
		kubernetesWorkerOwnedEnvVars(),
		runIDEnvVars(taskID),
	)
}

// KubernetesBackendConfig holds configuration specific to the Kubernetes backend.
type KubernetesBackendConfig struct {
	WorkerID              string
	Namespace             string
	Kubeconfig            string
	ClientConfig          KubernetesClientConfig
	DefaultImage          string
	ImagePullPolicy       string
	UseImageVolumes       *bool
	PreflightImage        string
	PreflightTimeout      time.Duration // Bounds each startup preflight wait; zero uses the 15s default.
	SetupCommand          string
	TeardownCommand       string
	NoCleanup             bool
	ExtraLabels           map[string]string
	ExtraAnnotations      map[string]string
	ActiveDeadlineSeconds *int64
	TTLSecondsAfterFinish *int32
	WorkspaceSizeLimit    *resource.Quantity
	// TaskVolume, when non-nil, provisions a generic ephemeral volume for each task pod
	// and backs the workspace with it instead of an emptyDir.
	TaskVolume           *KubernetesTaskVolumeConfig
	UnschedulableTimeout *time.Duration
	// TaskEnv contains runtime-only env overrides from CLI -e/--env. Declarative
	// task container env in file or Helm config should be set in PodTemplate.
	TaskEnv map[string]string
	// PodTemplate, when non-nil, is the declarative PodSpec template for task
	// Jobs. Worker-required fields are overlaid at execution time.
	PodTemplate *corev1.PodSpec
	// PreflightResources, when non-nil, overrides the default cpu/memory
	// requests and limits applied to startup preflight Job containers.
	// Defaults: requests 10m CPU / 16Mi memory; limits 100m CPU / 64Mi memory.
	PreflightResources *corev1.ResourceRequirements
}

type KubernetesClientConfig struct {
	QPS   float32
	Burst int
}

// KubernetesWorkspacePath is where the Kubernetes backend mounts the task workspace.
const KubernetesWorkspacePath = defaultWorkspaceMountPath

// KubernetesTaskVolumeConfig describes the per-pod task volume, sized as BaseSize plus
// SizePerComputeUnit for each compute unit of the task container.
type KubernetesTaskVolumeConfig struct {
	// StorageClass is the StorageClass to provision from. Empty uses the cluster default.
	StorageClass       string
	BaseSize           resource.Quantity
	SizePerComputeUnit resource.Quantity
	// Paths are the absolute paths in the task container that the volume backs, each
	// from a directory of its own. The workspace is backed whether or not it is listed.
	Paths []string
}

// additionalPaths returns the paths the volume backs besides the workspace.
func (c *KubernetesTaskVolumeConfig) additionalPaths() []string {
	var additional []string
	for _, backedPath := range c.Paths {
		if backedPath != defaultWorkspaceMountPath {
			additional = append(additional, backedPath)
		}
	}
	return additional
}

// terminatedExitCode returns the terminated container's exit status,
// normalized to 128+signal for signal terminations — the form failure-cause
// classification keys on to tell crashes and operator shutdowns apart from
// ordinary failures.
func terminatedExitCode(terminated *corev1.ContainerStateTerminated) int {
	if terminated.Signal > 0 {
		return 128 + int(terminated.Signal)
	}
	return int(terminated.ExitCode)
}

// KubernetesBackend executes tasks in Kubernetes Jobs.
type KubernetesBackend struct {
	config           KubernetesBackendConfig
	clientset        kubernetes.Interface
	useImageVolumes  bool
	podObservationMu sync.Mutex
	podObservation   *kubernetesPodObservation
	jobObservationMu sync.Mutex
	jobObservation   *kubernetesJobObservation
}

func (b *KubernetesBackend) Capabilities() backendCapabilities {
	return backendCapabilities{supportsStandbys: true}
}

func (b *KubernetesBackend) PreservesTasksOnShutdown() bool {
	return true
}

// NewKubernetesBackend creates a new Kubernetes backend and validates startup requirements.
func NewKubernetesBackend(ctx context.Context, config KubernetesBackendConfig) (*KubernetesBackend, error) {
	if config.Namespace == "" {
		config.Namespace = defaultKubernetesNamespace
	}
	if config.UnschedulableTimeout == nil {
		timeout := defaultUnschedulableFailureDelay
		config.UnschedulableTimeout = &timeout
	}
	if config.PreflightImage == "" {
		config.PreflightImage = kubernetesStartupPreflightImage
	}

	clientConfig, err := loadKubernetesClientConfig(config.Kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("failed to build Kubernetes client config: %w", err)
	}
	if config.ClientConfig.QPS < 0 || math.IsNaN(float64(config.ClientConfig.QPS)) || math.IsInf(float64(config.ClientConfig.QPS), 0) || config.ClientConfig.Burst < 0 {
		return nil, fmt.Errorf("kubernetes QPS must be finite and non-negative, and burst must not be negative")
	}
	if config.ClientConfig.QPS == 0 {
		config.ClientConfig.QPS = rest.DefaultQPS
	}
	if config.ClientConfig.Burst == 0 {
		config.ClientConfig.Burst = rest.DefaultBurst
	}
	clientConfig.QPS = config.ClientConfig.QPS
	clientConfig.Burst = config.ClientConfig.Burst
	clientset, err := kubernetes.NewForConfig(clientConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create Kubernetes client: %w", err)
	}

	serverVersion, err := clientset.Discovery().ServerVersion()
	if err != nil {
		return nil, fmt.Errorf("failed to reach Kubernetes API server: %w", err)
	}
	log.Debugf(ctx, "Connected to Kubernetes API server version %s", serverVersion.String())

	backend := &KubernetesBackend{
		config:    config,
		clientset: clientset,
	}
	if err := backend.configureImageVolumes(ctx); err != nil {
		return nil, err
	}

	return backend, nil
}

// ExecuteTask runs the agent in a Kubernetes Job.
func (b *KubernetesBackend) ExecuteTask(ctx context.Context, params *TaskParams) (res ExecuteResult) {
	configuredEnv := envSliceFromMap(b.config.TaskEnv)
	if b.config.PodTemplate != nil {
		for _, container := range b.config.PodTemplate.Containers {
			if container.Name == kubernetesTaskContainerName {
				for _, env := range container.Env {
					configuredEnv = append(configuredEnv, env.Name+"=")
				}
			}
		}
	}
	if err := validateMetadataEnvConflicts(params.EnvVars, configuredEnv); err != nil {
		return executeError(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonContainerCreate, err))
	}
	if params.CredentialProxy != nil {
		if err := validateCredentialProxyEnvConflicts(configuredEnv); err != nil {
			return executeError(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonContainerCreate, err))
		}
	}
	params.Logs.AddEnv(b.config.TaskEnv)
	taskVolumeConfig := b.config.TaskVolume
	var additionalPaths []string
	if taskVolumeConfig != nil {
		additionalPaths = taskVolumeConfig.additionalPaths()
	}
	if err := validateTaskSidecars(params.Sidecars, additionalPaths); err != nil {
		return executeError(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonSidecarPrep, err))
	}

	executionID := taskExecutionID(params)
	jobName := kubernetesTaskJobName(params.TaskID, executionID)
	jobLabels := b.baseLabels(params.TaskID, executionID)
	podSelector := kubernetesExecutionPodSelector(executionID)
	ownedEnv := kubernetesTaskOwnedEnvVars(params.TaskID)
	activeDeadlineSeconds := b.config.ActiveDeadlineSeconds
	standby := params.StandbyID != ""
	if standby {
		var err error
		jobName, err = kubernetesStandbyJobName(params.StandbyID)
		if err != nil {
			return executeError(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonJobCreate, err))
		}
		jobLabels = b.kubernetesStandbyLabels(params.StandbyID)
		podSelector = kubernetesStandbyLabelSelector(params.StandbyID)
		ownedEnv = kubernetesWorkerOwnedEnvVars()
		activeDeadlineSeconds = kubernetesStandbyActiveDeadlineSeconds(ctx, b.config.ActiveDeadlineSeconds)
	}
	jobAnnotations := copyStringMap(b.config.ExtraAnnotations)
	pullPolicy := normalizePullPolicy(b.config.ImagePullPolicy)

	log.Debugf(ctx, "Using Kubernetes task image: %s", params.DockerImage)

	backendEnv := append(envSliceFromMap(b.config.TaskEnv), ownedEnv...)
	taskEnv := append([]string(nil), params.EnvVars...)
	for i, entry := range taskEnv {
		name, value, hasEquals := strings.Cut(entry, "=")
		if hasEquals && strings.HasPrefix(name, metadataEnvPrefix) {
			// Kubernetes expands $(NAME) and $$ in EnvVar.Value; metadata must remain literal.
			taskEnv[i] = name + "=" + strings.ReplaceAll(value, "$", "$$")
		}
	}
	mainEnv := mergeEnvVars(taskEnv, backendEnv)

	volumes := []corev1.Volume{
		b.taskWorkspaceVolume(params.InstanceShape, jobLabels),
	}
	mainVolumeMounts := []corev1.VolumeMount{b.workspaceVolumeMount()}
	setupVolumeMounts := []corev1.VolumeMount{b.workspaceVolumeMount()}
	for i, additionalPath := range additionalPaths {
		mount := corev1.VolumeMount{
			Name:      workspaceVolumeName(),
			MountPath: additionalPath,
			SubPath:   taskVolumePathSubPath(i),
		}
		mainVolumeMounts = append(mainVolumeMounts, mount)
		setupVolumeMounts = append(setupVolumeMounts, mount)
	}

	var initContainers []corev1.Container
	var sidecarSubPaths []string
	for i, sidecar := range params.Sidecars {
		if b.useImageVolumes && !sidecar.ReadWrite {
			volumeName := fmt.Sprintf("sidecar-%d-image", i)
			volumes = append(volumes, imageVolume(volumeName, sidecar.Image, pullPolicy))

			volumeMount := corev1.VolumeMount{
				Name:      volumeName,
				MountPath: sidecar.MountPath,
				ReadOnly:  true,
			}
			mainVolumeMounts = append(mainVolumeMounts, volumeMount)
			setupVolumeMounts = append(setupVolumeMounts, volumeMount)
			continue
		}

		// A copied sidecar goes onto the task volume when there is one, which keeps it
		// out of the pod's ephemeral storage, and into an emptyDir of its own otherwise.
		dataMount := corev1.VolumeMount{Name: fmt.Sprintf("sidecar-%d-data", i)}
		if taskVolumeConfig != nil {
			dataMount = corev1.VolumeMount{Name: workspaceVolumeName(), SubPath: taskVolumeSidecarSubPath(i)}
			sidecarSubPaths = append(sidecarSubPaths, dataMount.SubPath)
		} else {
			volumes = append(volumes, corev1.Volume{
				Name: dataMount.Name,
				VolumeSource: corev1.VolumeSource{
					EmptyDir: &corev1.EmptyDirVolumeSource{},
				},
			})
		}
		copyTargetMount := dataMount
		copyTargetMount.MountPath = sidecarCopyTargetMountPath
		sidecarMount := dataMount
		sidecarMount.MountPath = sidecar.MountPath
		sidecarMount.ReadOnly = !sidecar.ReadWrite

		initContainers = append(initContainers, corev1.Container{
			Name:            fmt.Sprintf("%s%d", kubernetesSidecarInitPrefix, i),
			Image:           sidecar.Image,
			ImagePullPolicy: pullPolicy,
			Command: []string{
				"/bin/sh",
				"-c",
				kubernetesSidecarMaterializationScript(),
			},
			SecurityContext: rootSecurityContext(),
			VolumeMounts:    []corev1.VolumeMount{copyTargetMount},
		})

		mainVolumeMounts = append(mainVolumeMounts, sidecarMount)
		setupVolumeMounts = append(setupVolumeMounts, sidecarMount)
	}
	if taskVolumeConfig != nil {
		prepare := taskVolumeInitContainer(params.DockerImage, pullPolicy, additionalPaths, sidecarSubPaths)
		initContainers = append([]corev1.Container{prepare}, initContainers...)
	}

	if b.config.SetupCommand != "" {
		setupEnv := envStringsToKubernetesEnv(mainEnv)
		initContainers = append(initContainers, corev1.Container{
			Name:            kubernetesSetupContainerName,
			Image:           params.DockerImage,
			ImagePullPolicy: pullPolicy,
			Command:         []string{"/bin/sh", "-c", b.config.SetupCommand},
			WorkingDir:      defaultWorkspaceMountPath,
			Env:             setupEnv,
			VolumeMounts:    setupVolumeMounts,
		})
	}

	mainContainerEnv := mainEnv
	if params.CredentialProxy != nil {
		proxyEnv := params.CredentialProxy.EnvVars(
			credentialProxyContainerCAPath,
			credentialProxyContainerCombinedCAPath,
			true,
		)
		for i, entry := range proxyEnv {
			name, value, hasEquals := strings.Cut(entry, "=")
			if hasEquals {
				// Kubernetes expands $(NAME) and $$ in EnvVar.Value; keep proxy URLs and PEM literal.
				proxyEnv[i] = name + "=" + strings.ReplaceAll(value, "$", "$$")
			}
		}
		mainContainerEnv = mergeEnvVars(mainContainerEnv, proxyEnv)
	}
	mainEnvVars := envStringsToKubernetesEnv(mainContainerEnv)
	mainContainer := corev1.Container{
		Name:            kubernetesTaskContainerName,
		Image:           params.DockerImage,
		ImagePullPolicy: pullPolicy,
		Command: []string{
			"/bin/sh",
			"-c",
			kubernetesTaskWrapperScript(params.EnvVars, params.CredentialProxy != nil),
			"oz-task",
		},
		Args:         params.BaseArgs,
		Env:          mainEnvVars,
		WorkingDir:   defaultWorkspaceMountPath,
		VolumeMounts: mainVolumeMounts,
	}
	if b.config.TeardownCommand != "" {
		mainContainer.Lifecycle = &corev1.Lifecycle{
			PreStop: &corev1.LifecycleHandler{
				Exec: &corev1.ExecAction{
					Command: []string{"/bin/sh", "-c", b.config.TeardownCommand},
				},
			},
		}
	}

	// Size the task container from the runner's instance shape when one is set. Self-hosted
	// compute is operator-owned, so this is applied as-is (the server does the entitlement
	// capping). A nil shape leaves pod-template/cluster defaults untouched.
	applyInstanceShapeToContainer(&mainContainer, params.InstanceShape)

	podSpec := b.buildTaskPodSpec(initContainers, volumes, mainContainer)
	for _, c := range append(append([]corev1.Container{}, podSpec.InitContainers...), podSpec.Containers...) {
		literals := make(map[string]string)
		for _, env := range c.Env {
			if env.ValueFrom == nil {
				literals[env.Name] = env.Value
			}
		}
		params.Logs.AddEnv(literals)
	}
	applyPlatformScheduling(&podSpec, params.Platform)

	backoffLimit := int32(0)
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:        jobName,
			Namespace:   b.config.Namespace,
			Labels:      jobLabels,
			Annotations: jobAnnotations,
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            &backoffLimit,
			ActiveDeadlineSeconds:   activeDeadlineSeconds,
			TTLSecondsAfterFinished: b.taskJobTTLSecondsAfterFinished(),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      jobLabels,
					Annotations: jobAnnotations,
				},
				Spec: podSpec,
			},
		},
	}

	log.Infof(ctx, "Creating Kubernetes Job %s in namespace %s", jobName, b.config.Namespace)
	jobs, releaseJobs := b.acquireJobObservation(ctx)
	defer releaseJobs()
	jobSubscription, unsubscribeJob := jobs.subscribe(jobName)
	defer unsubscribeJob()
	syncJobCtx, cancelJobSync := context.WithTimeout(ctx, kubernetesAPIRequestTimeout)
	jobsSynced := cache.WaitForCacheSync(syncJobCtx.Done(), jobs.HasSynced)
	cancelJobSync()
	if !jobsSynced {
		if ctx.Err() != nil {
			return executeError(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonTaskCancelled, ctx.Err()))
		}
		failure := newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonJobWatch, fmt.Errorf("failed to sync Kubernetes Job cache before creating Job %s", jobName))
		return executeError(withFailureDetails(failure, buildKubernetesFailureDetails(kubernetesFailureSourceJobWatch, job, nil, nil, nil)))
	}

	pods, releasePods := b.acquirePodObservation(ctx)
	defer releasePods()
	syncCtx, cancelSync := context.WithTimeout(ctx, kubernetesAPIRequestTimeout)
	synced := cache.WaitForCacheSync(syncCtx.Done(), pods.HasSynced)
	cancelSync()
	if !synced {
		if ctx.Err() != nil {
			return executeError(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonTaskCancelled, ctx.Err()))
		}
		failure := newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonPodWatch, fmt.Errorf("failed to sync Pod cache before creating Job %s", jobName))
		return executeError(withFailureDetails(failure, buildKubernetesFailureDetails(kubernetesFailureSourcePodWatch, job, nil, nil, nil)))
	}
	doneJobCreate := params.SetupEvents.startPhase(ctx, SetupEventJobCreate)
	createdJob, err := b.clientset.BatchV1().Jobs(b.config.Namespace).Create(ctx, job, metav1.CreateOptions{})
	if err != nil {
		doneJobCreate(true)
		failure := newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonJobCreate, fmt.Errorf("failed to create Kubernetes Job: %w", err))
		return executeError(withFailureDetails(failure, buildKubernetesFailureDetails("", job, nil, nil, nil)))
	}
	job = createdJob
	doneJobCreate(false)
	podUpdates, unsubscribe := pods.subscribe(createdJob.UID)
	defer unsubscribe()
	pods.seedFromCache(createdJob.UID)

	// Derive the remaining setup phases (scheduling, sidecar prep, setup
	// command, task container start) from cached pod status snapshots.
	setupPhases := newKubernetesSetupPhaseTracker(params.SetupEvents)

	defer func() {
		if ctx.Err() != nil {
			if standby && !errors.Is(context.Cause(ctx), errObservationInterrupted) {
				b.kubernetesStandbyDeleteJob(context.WithoutCancel(ctx), createdJob)
				return
			}
			log.Infof(ctx, "Stopped observing Kubernetes Job %s; remote cancellation is handled only by CancelTask", jobName)
			return
		}
		if res.Error != nil {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), kubernetesCleanupTimeout)
			defer cancel()
			_, phase := tracing.Tracer(cleanupCtx).Start(cleanupCtx, "self_hosted_worker.cleanup",
				trace.WithAttributes(attribute.String("phase", "cleanup")))
			if err := b.requestJobExecutionStop(cleanupCtx, job, res.Error); err != nil {
				tracing.RecordError(phase, err)
				phase.End()
				log.Errorf(ctx, "Failed to stop Kubernetes Job %s after terminal task failure; it may still be active: %v", jobName, err)
				res.Error = fmt.Errorf("%w; failed to stop Kubernetes Job %s: %v", res.Error, jobName, err)
			} else {
				phase.End()
			}
			return
		}
		if standby {
			// The exit watcher reads the task exit status before it deletes the Job.
			return
		}
		if b.config.NoCleanup {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), kubernetesCleanupTimeout)
		defer cancel()
		_, phase := tracing.Tracer(cleanupCtx).Start(cleanupCtx, "self_hosted_worker.cleanup",
			trace.WithAttributes(attribute.String("phase", "cleanup")))
		if err := b.deleteTaskJob(cleanupCtx, jobName, &createdJob.UID); err != nil {
			tracing.RecordError(phase, err)
			phase.End()
			log.Warnf(ctx, "Failed to delete Job %s: %v", jobName, err)
		} else {
			phase.End()
		}
	}()

	logStreams := newKubernetesLogStreams(ctx, b, params.Logs)
	defer func() { setupPhases.finish(ctx, res.Error) }()
	defer func() {
		if logStreams == nil {
			return
		}
		if ctx.Err() != nil {
			logStreams.finish(ctx)
			return
		}
		finalCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		pods, _ := b.listPods(finalCtx, podSelector)
		for i := range pods {
			logStreams.observePod(&pods[i])
		}
		logStreams.finish(finalCtx)
	}()

	safetyTicker := time.NewTicker(watchSafetyInterval)
	defer safetyTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Infof(ctx, "Stopping local watch for Kubernetes Job %s after task context cancellation", jobName)
			return executeError(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonTaskCancelled, ctx.Err()))

		case <-jobSubscription.updates:
			jobState := jobs.job(b.config.Namespace + "/" + jobName)
			deleted := jobs.deletedJob(jobSubscription, createdJob.UID)
			if jobState != nil && jobState.UID != createdJob.UID {
				failure := newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonJobWatch, fmt.Errorf("job %s was replaced while watching", jobName))
				return executeError(withFailureDetails(failure, b.kubernetesFailureDetails(ctx, kubernetesFailureSourceJobWatch, job, nil, nil)))
			}
			if deleted != nil {
				jobState = deleted
			}
			// Cache propagation may lag Create; absence alone is not deletion.
			if jobState == nil {
				continue
			}
			job = jobState
			if result := b.handleJobStateAt(ctx, jobState, params.TaskID, podSelector, kubernetesFailureSourceJobWatch, pods); result != nil {
				return result.outcome()
			}
			if deleted != nil {
				failure := newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonJobWatch, fmt.Errorf("job %s was deleted while watching", jobName))
				return executeError(withJobDisposition(withFailureDetails(failure, b.kubernetesFailureDetails(ctx, kubernetesFailureSourceJobWatch, job, nil, nil)), jobExecutionStopped))
			}

		case <-podUpdates:
			jobState := jobs.job(b.config.Namespace + "/" + jobName)
			if jobState != nil && jobState.UID == createdJob.UID {
				job = jobState
				if result := b.handleJobStateAt(ctx, jobState, params.TaskID, podSelector, kubernetesFailureSourcePodWatch, pods); result != nil {
					return result.outcome()
				}
			}
			cachedPods := pods.podsForJob(createdJob.UID)
			for i := range cachedPods {
				setupPhases.observePod(ctx, &cachedPods[i])
				logStreams.observePod(&cachedPods[i])
			}
			if failure := b.detectObservedPodFailure(ctx, cachedPods, job, kubernetesFailureSourcePodWatch, pods); failure != nil {
				b.refreshFailureJobDetails(failure, jobState, createdJob.UID)
				return executeError(failure)
			}

		case <-safetyTicker.C:
			// Recheck time-based Pod failures without adding per-task API reads.
			jobState := jobs.job(b.config.Namespace + "/" + jobName)
			if jobState != nil && jobState.UID != createdJob.UID {
				failure := newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonJobWatch, fmt.Errorf("job %s was replaced while polling", jobName))
				return executeError(withFailureDetails(failure, b.kubernetesFailureDetails(ctx, kubernetesFailureSourceSafetyPoll, job, nil, nil)))
			}
			if jobState != nil {
				job = jobState
				if result := b.handleJobStateAt(ctx, jobState, params.TaskID, podSelector, kubernetesFailureSourceSafetyPoll, pods); result != nil {
					return result.outcome()
				}
			}

			cachedPods := pods.podsForJob(createdJob.UID)
			for i := range cachedPods {
				setupPhases.observePod(ctx, &cachedPods[i])
				logStreams.observePod(&cachedPods[i])
			}
			if failure := b.detectObservedPodFailure(ctx, cachedPods, job, kubernetesFailureSourceSafetyPoll, pods); failure != nil {
				return executeError(failure)
			}
		}
	}
}

// CancelTask requests deletion of the identified task or standby Job.
// Worker shutdown must only stop observation, not call this method, so healthy
// Jobs can outlive the worker. A Job that no longer exists is not an error.
func (b *KubernetesBackend) CancelTask(ctx context.Context, params *CancelParams) error {
	if params == nil {
		return fmt.Errorf("cancel params are required")
	}
	if params.StandbyID != "" {
		if params.TaskID != "" || params.ExecutionID != "" {
			return fmt.Errorf("standby cancellation cannot contain task identifiers")
		}
		return b.cancelStandby(ctx, params.StandbyID)
	}
	executionID := executionIDOrTaskID(params.TaskID, params.ExecutionID)
	jobName := kubernetesTaskJobName(params.TaskID, executionID)
	job, err := b.getTaskJob(ctx, jobName)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if job.Labels[kubernetesExecutionHashLabel] != kubernetesLabelHash(executionID) ||
		job.Labels[kubernetesTaskHashLabel] != kubernetesLabelHash(params.TaskID) {
		return fmt.Errorf("job %s belongs to another execution", jobName)
	}
	log.Infof(ctx, "Deleting Kubernetes Job %s after task cancellation", jobName)
	if err := b.deleteTaskJob(ctx, jobName, &job.UID); err != nil {
		return fmt.Errorf("failed to delete Kubernetes Job %s: %w", jobName, err)
	}
	return nil
}

// Shutdown intentionally does not delete task Jobs.
//
// Kubernetes Jobs are the durable execution unit for this backend. During
// worker pod disruption (for example Karpenter node rotation), deleting Jobs
// here would kill otherwise healthy running sessions.
func (b *KubernetesBackend) Shutdown(ctx context.Context) {
	log.Infof(ctx, "Preserving Kubernetes task Jobs during worker shutdown")
}

// taskJobTTLSecondsAfterFinished returns the value applied to a task Job's
// TTLSecondsAfterFinished. It bounds how long finished Jobs that the worker
// leaves in place - failed Jobs (kept for post-mortem debugging) and Jobs
// orphaned by worker disruption - and their pods survive before the Kubernetes
// Job TTL controller deletes them. Successful Jobs are deleted immediately by the
// worker, so this does not delay their cleanup. Returns nil when cleanup is
// disabled, so those Jobs are retained indefinitely.
func (b *KubernetesBackend) taskJobTTLSecondsAfterFinished() *int32 {
	if b.config.NoCleanup {
		return nil
	}
	if b.config.TTLSecondsAfterFinish != nil {
		return b.config.TTLSecondsAfterFinish
	}
	value := defaultJobTTLSecondsAfterFinish
	return &value
}

// jobResult wraps a terminal job outcome so handleJobState can signal the
// select loop with a nil error (success) or a non-nil error (failure).
type jobResult struct {
	err error
}

// outcome converts a terminal jobResult into ExecuteTask's result.
func (r *jobResult) outcome() ExecuteResult {
	if r.err != nil {
		return executeError(r.err)
	}
	return executeCompleted()
}

// handleJobState checks whether a Job has reached a terminal state and, if so,
// returns a *jobResult. A nil return means the Job is still in progress.
func (b *KubernetesBackend) handleJobState(ctx context.Context, jobState *batchv1.Job, taskID, executionID string) *jobResult {
	return b.handleJobStateAt(ctx, jobState, taskID, kubernetesExecutionPodSelector(executionID), "", nil)
}

func (b *KubernetesBackend) handleJobStateAt(ctx context.Context, jobState *batchv1.Job, taskID, podSelector string, source kubernetesFailureObservationSource, observation *kubernetesPodObservation) *jobResult {
	jobName := jobState.Name
	if jobComplete(jobState) {
		if zerolog.GlobalLevel() <= zerolog.DebugLevel {
			pods, _ := b.listPods(ctx, podSelector)
			logs := b.collectPodLogs(ctx, pods)
			if logs != "" {
				log.Debugf(ctx, "Job %s output:\n%s", jobName, logs)
			}
		}
		log.Infof(ctx, "Task %s execution completed successfully", taskID)
		return &jobResult{err: nil}
	}
	if jobFailed(jobState) {
		if failure := b.jobPreemptionFailure(ctx, jobState, source, observation); failure != nil {
			return &jobResult{err: failure}
		}
		pods, _ := b.listPods(ctx, podSelector)
		logs := b.collectPodLogs(ctx, pods)
		if logs != "" {
			log.Infof(ctx, "Job %s output:\n%s", jobName, logs)
		}
		if failure := b.detectPodFailureAt(ctx, pods, jobState, source); failure != nil {
			return &jobResult{err: withJobDisposition(failure, jobExecutionStopped)}
		}
		metricsReason := classifyJobFailure(jobState)
		failure := newBackendFailure(metrics.TaskFailurePhaseBackend, metricsReason, b.jobFailureError(jobState))
		return &jobResult{err: withJobDisposition(withFailureDetails(failure, b.kubernetesFailureDetails(ctx, source, jobState, nil, nil)), jobExecutionStopped)}
	}
	return nil
}

func kubernetesExecutionPodSelector(executionID string) string {
	return fmt.Sprintf("%s=%s", kubernetesExecutionHashLabel, kubernetesLabelHash(executionID))
}

func loadKubernetesClientConfig(kubeconfigPath string) (*rest.Config, error) {
	if kubeconfigPath != "" {
		return clientcmd.BuildConfigFromFlags("", kubeconfigPath)
	}
	if inCluster, err := rest.InClusterConfig(); err == nil {
		return inCluster, nil
	}
	loader := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(),
		&clientcmd.ConfigOverrides{},
	)
	return loader.ClientConfig()
}

func (b *KubernetesBackend) basePodSpec() corev1.PodSpec {
	if b.config.PodTemplate != nil {
		return *b.config.PodTemplate.DeepCopy()
	}
	return corev1.PodSpec{}
}

func (b *KubernetesBackend) buildTaskPodSpec(initContainers []corev1.Container, volumes []corev1.Volume, mainContainer corev1.Container) corev1.PodSpec {
	podSpec := b.basePodSpec()
	podSpec.RestartPolicy = corev1.RestartPolicyNever
	podSpec.InitContainers = append(initContainers, podSpec.InitContainers...)
	podSpec.Volumes = append(podSpec.Volumes, volumes...)

	taskIdx := -1
	for i, c := range podSpec.Containers {
		if c.Name == kubernetesTaskContainerName {
			taskIdx = i
			break
		}
	}
	if taskIdx >= 0 {
		tc := &podSpec.Containers[taskIdx]
		tc.Image = mainContainer.Image
		if tc.ImagePullPolicy == "" {
			tc.ImagePullPolicy = mainContainer.ImagePullPolicy
		}
		tc.Command = mainContainer.Command
		tc.Args = mainContainer.Args
		tc.WorkingDir = mainContainer.WorkingDir
		tc.VolumeMounts = append(tc.VolumeMounts, mainContainer.VolumeMounts...)
		tc.Env = mergeKubernetesEnvVars(tc.Env, mainContainer.Env)
		if mainContainer.Lifecycle != nil {
			tc.Lifecycle = mainContainer.Lifecycle
		}
		// Runner instance shape (carried on mainContainer.Resources) overrides the matching
		// pod-template task-container resources per axis, preserving unrelated entries.
		tc.Resources = mergeResourceRequirements(tc.Resources, mainContainer.Resources)
	} else {
		podSpec.Containers = append(podSpec.Containers, mainContainer)
	}

	return podSpec
}

// applyInstanceShapeToContainer sets CPU/memory requests and limits on the container from
// the instance shape. Each axis is applied only when positive, so a partial shape overrides
// only the resource it specifies. Setting requests == limits pins the task container to the
// requested size, which drives pod scheduling (node fit) and in-pod enforcement. Only the
// task container is sized here (the setup/sidecar init containers are not), so the pod is
// not strictly Guaranteed QoS. A nil shape is a no-op, leaving pod-template/cluster defaults.
func applyInstanceShapeToContainer(c *corev1.Container, shape *types.InstanceShape) {
	if shape == nil {
		return
	}
	setResource := func(name corev1.ResourceName, qty resource.Quantity) {
		if c.Resources.Requests == nil {
			c.Resources.Requests = corev1.ResourceList{}
		}
		if c.Resources.Limits == nil {
			c.Resources.Limits = corev1.ResourceList{}
		}
		c.Resources.Requests[name] = qty
		c.Resources.Limits[name] = qty
	}
	if shape.Vcpus > 0 {
		setResource(corev1.ResourceCPU, *resource.NewQuantity(int64(shape.Vcpus), resource.DecimalSI))
	}
	if shape.MemoryGb > 0 {
		setResource(corev1.ResourceMemory, *resource.NewQuantity(int64(shape.MemoryGb)<<30, resource.BinarySI))
	}
}

// applyPlatformScheduling steers the task pod toward nodes matching the runner's
// OS/architecture. A non-strict platform becomes a preferred node-affinity term, so a
// cluster with no matching node still schedules the pod. A strict platform becomes a
// required node-affinity constraint, so an unsatisfiable platform leaves the pod Pending.
// OCI platform tokens are the same values the kubernetes.io/os and kubernetes.io/arch
// node labels carry, so they are used verbatim.
func applyPlatformScheduling(podSpec *corev1.PodSpec, platform *types.Platform) {
	if platform == nil {
		return
	}
	var expressions []corev1.NodeSelectorRequirement
	if os := strings.TrimSpace(platform.OS); os != "" {
		expressions = append(expressions, corev1.NodeSelectorRequirement{Key: corev1.LabelOSStable, Operator: corev1.NodeSelectorOpIn, Values: []string{os}})
	}
	if arch := strings.TrimSpace(platform.Architecture); arch != "" {
		expressions = append(expressions, corev1.NodeSelectorRequirement{Key: corev1.LabelArchStable, Operator: corev1.NodeSelectorOpIn, Values: []string{arch}})
	}
	if len(expressions) == 0 {
		return
	}

	if podSpec.Affinity == nil {
		podSpec.Affinity = &corev1.Affinity{}
	}
	if podSpec.Affinity.NodeAffinity == nil {
		podSpec.Affinity.NodeAffinity = &corev1.NodeAffinity{}
	}
	nodeAffinity := podSpec.Affinity.NodeAffinity

	if platform.Strict {
		required := nodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
		if required == nil || len(required.NodeSelectorTerms) == 0 {
			nodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution = &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: expressions}},
			}
			return
		}
		// Required terms are OR-ed and expressions within a term are AND-ed, so the platform
		// must be added to every operator term to constrain each alternative.
		for i := range required.NodeSelectorTerms {
			term := &required.NodeSelectorTerms[i]
			term.MatchExpressions = append(term.MatchExpressions, expressions...)
		}
		return
	}

	nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution = append(
		nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution,
		corev1.PreferredSchedulingTerm{
			Weight:     platformAffinityWeight,
			Preference: corev1.NodeSelectorTerm{MatchExpressions: expressions},
		},
	)
}

// mergeResourceRequirements overlays override's requests/limits onto base per resource
// name, preserving base entries for resources the override does not set.
func mergeResourceRequirements(base, override corev1.ResourceRequirements) corev1.ResourceRequirements {
	for name, qty := range override.Requests {
		if base.Requests == nil {
			base.Requests = corev1.ResourceList{}
		}
		base.Requests[name] = qty
	}
	for name, qty := range override.Limits {
		if base.Limits == nil {
			base.Limits = corev1.ResourceList{}
		}
		base.Limits[name] = qty
	}
	return base
}

func workspaceVolume(sizeLimit *resource.Quantity) corev1.Volume {
	volume := corev1.Volume{
		Name: workspaceVolumeName(),
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
	}
	if sizeLimit != nil {
		copy := sizeLimit.DeepCopy()
		volume.EmptyDir.SizeLimit = &copy
	}
	return volume
}

// taskWorkspaceVolume returns the volume backing the workspace: an emptyDir by default,
// or a generic ephemeral volume when a task volume is configured. The claim carries the
// task labels so the volume can be traced back to its run.
func (b *KubernetesBackend) taskWorkspaceVolume(shape *types.InstanceShape, labels map[string]string) corev1.Volume {
	cfg := b.config.TaskVolume
	if cfg == nil {
		return workspaceVolume(b.config.WorkspaceSizeLimit)
	}

	size := cfg.BaseSize.DeepCopy()
	size.Add(*resource.NewQuantity(cfg.SizePerComputeUnit.Value()*b.taskComputeUnits(shape), resource.BinarySI))

	claim := corev1.PersistentVolumeClaimSpec{
		AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
		Resources: corev1.VolumeResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceStorage: size},
		},
	}
	if cfg.StorageClass != "" {
		storageClass := cfg.StorageClass
		claim.StorageClassName = &storageClass
	}
	return corev1.Volume{
		Name: workspaceVolumeName(),
		VolumeSource: corev1.VolumeSource{
			Ephemeral: &corev1.EphemeralVolumeSource{
				VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{
					ObjectMeta: metav1.ObjectMeta{Labels: copyStringMap(labels)},
					Spec:       claim,
				},
			},
		},
	}
}

// taskComputeUnits returns the size of the task container in compute units, from the
// resources it will run with: the pod_template task container's, overridden per axis by
// the run's instance shape.
func (b *KubernetesBackend) taskComputeUnits(shape *types.InstanceShape) int64 {
	var task corev1.Container
	if b.config.PodTemplate != nil {
		for _, container := range b.config.PodTemplate.Containers {
			if container.Name == kubernetesTaskContainerName {
				task.Resources = *container.Resources.DeepCopy()
			}
		}
	}
	applyInstanceShapeToContainer(&task, shape)
	return computeUnits(task.Resources)
}

// computeUnits counts whole compute units, rounding each axis up. A resource without a
// request counts at its limit, matching how Kubernetes defaults the request.
func computeUnits(resources corev1.ResourceRequirements) int64 {
	effective := func(name corev1.ResourceName) resource.Quantity {
		if quantity, ok := resources.Requests[name]; ok {
			return quantity
		}
		return resources.Limits[name]
	}
	cpu := effective(corev1.ResourceCPU)
	memory := effective(corev1.ResourceMemory)
	cpuUnits := (cpu.MilliValue() + 999) / 1000
	memoryUnits := (memory.Value() + computeUnitMemoryBytes - 1) / computeUnitMemoryBytes
	return max(cpuUnits, memoryUnits)
}

func (b *KubernetesBackend) workspaceVolumeMount() corev1.VolumeMount {
	mount := corev1.VolumeMount{
		Name:      workspaceVolumeName(),
		MountPath: defaultWorkspaceMountPath,
	}
	if b.config.TaskVolume != nil {
		mount.SubPath = taskVolumeWorkspaceSubPath
	}
	return mount
}

func taskVolumePathSubPath(index int) string {
	return fmt.Sprintf("%s/%d", taskVolumePathsDir, index)
}

func taskVolumeSidecarSubPath(index int) string {
	return fmt.Sprintf("%s/%d", taskVolumeSidecarsDir, index)
}

// taskVolumeInitContainer lays out the task volume before anything else mounts it. It
// runs as root on the task image, so it can read what the image holds at each
// additional path.
func taskVolumeInitContainer(image string, pullPolicy corev1.PullPolicy, additionalPaths, sidecarSubPaths []string) corev1.Container {
	return corev1.Container{
		Name:            kubernetesWorkspaceInitContainerName,
		Image:           image,
		ImagePullPolicy: pullPolicy,
		Command:         []string{"/bin/sh", "-c", taskVolumeInitScript(taskVolumeRootMountPath, additionalPaths, sidecarSubPaths)},
		SecurityContext: rootSecurityContext(),
		VolumeMounts: []corev1.VolumeMount{
			{
				Name:      workspaceVolumeName(),
				MountPath: taskVolumeRootMountPath,
			},
		},
	}
}

// taskVolumeInitScript creates the directories of a task volume mounted at volumeRoot:
//   - the workspace, world-writable to match an emptyDir, which a non-root task user can
//     write to, since a freshly provisioned volume is owned by root;
//   - one per additional path, holding a copy of what the image has at that path with the
//     same owner and mode, because the mount hides the image's own directory. A path the
//     image lacks gets an empty root-owned directory;
//   - one per copied sidecar, readable by a non-root task user. The kubelet would create
//     a missing subPath directory itself, but without access for other users.
//
// A directory that already exists is left alone, so a rerun cannot overwrite what the
// task has since written.
func taskVolumeInitScript(volumeRoot string, additionalPaths, sidecarSubPaths []string) string {
	workspaceDir := volumeRoot + "/" + taskVolumeWorkspaceSubPath
	lines := []string{
		"set -e",
		"mkdir -p " + shellQuote(workspaceDir),
		"chmod 0777 " + shellQuote(workspaceDir),
	}
	if len(additionalPaths) > 0 {
		lines = append(lines,
			"seed() {",
			"  if [ -e \"$2\" ]; then return 0; fi",
			"  mkdir -p \"$2\"",
			"  if [ -d \"$1\" ]; then",
			"    cp -a \"$1/.\" \"$2/\"",
			"    chown \"$(stat -L -c %u:%g \"$1\")\" \"$2\"",
			"    chmod \"$(stat -L -c %a \"$1\")\" \"$2\"",
			"  else",
			"    chmod 0755 \"$2\"",
			"  fi",
			"}",
		)
		for i, additionalPath := range additionalPaths {
			lines = append(lines, "seed "+shellQuote(additionalPath)+" "+shellQuote(volumeRoot+"/"+taskVolumePathSubPath(i)))
		}
	}
	for _, subPath := range sidecarSubPaths {
		dir := shellQuote(volumeRoot + "/" + subPath)
		lines = append(lines, "mkdir -p "+dir, "chmod 0755 "+dir)
	}
	return strings.Join(lines, "\n")
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

// ValidateTaskVolumePaths reports whether paths can each be backed by a directory of the
// task volume: clean absolute paths that include the workspace and overlap neither the
// volume's own mount point in the init container nor each other.
func ValidateTaskVolumePaths(paths []string) error {
	includesWorkspace := false
	for i, backedPath := range paths {
		if !path.IsAbs(backedPath) || path.Clean(backedPath) != backedPath {
			return fmt.Errorf("%q must be a clean absolute path", backedPath)
		}
		if backedPath == "/" {
			return fmt.Errorf("%q cannot be the filesystem root", backedPath)
		}
		if pathsOverlap(backedPath, taskVolumeRootMountPath) {
			return fmt.Errorf("%q overlaps the reserved path %s", backedPath, taskVolumeRootMountPath)
		}
		for _, other := range paths[:i] {
			if pathsOverlap(backedPath, other) {
				return fmt.Errorf("%q overlaps %q", backedPath, other)
			}
		}
		if backedPath == defaultWorkspaceMountPath {
			includesWorkspace = true
		}
	}
	if !includesWorkspace {
		return fmt.Errorf("must include %s, which the volume always backs", defaultWorkspaceMountPath)
	}
	return nil
}

// pathsOverlap reports whether two clean absolute paths are the same or one contains the other.
func pathsOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func imageVolume(name, reference string, pullPolicy corev1.PullPolicy) corev1.Volume {
	return corev1.Volume{
		Name: name,
		VolumeSource: corev1.VolumeSource{
			Image: &corev1.ImageVolumeSource{
				Reference:  reference,
				PullPolicy: pullPolicy,
			},
		},
	}
}

func workspaceVolumeName() string {
	return "workspace"
}

func validateTaskSidecars(sidecars []types.SidecarMount, taskVolumePaths []string) error {
	seenMountPaths := make(map[string]bool)
	for _, sidecar := range sidecars {
		if sidecar.Image == "" {
			return fmt.Errorf("additional sidecar has empty image")
		}
		if sidecar.MountPath == "" {
			return fmt.Errorf("additional sidecar %s has empty mount path", sidecar.Image)
		}
		if sidecar.MountPath == defaultWorkspaceMountPath {
			return fmt.Errorf("additional sidecar %s cannot mount at reserved path %s", sidecar.Image, defaultWorkspaceMountPath)
		}
		for _, taskVolumePath := range taskVolumePaths {
			if pathsOverlap(path.Clean(sidecar.MountPath), taskVolumePath) {
				return fmt.Errorf("additional sidecar %s mount path %s overlaps the task volume path %s", sidecar.Image, sidecar.MountPath, taskVolumePath)
			}
		}
		if seenMountPaths[sidecar.MountPath] {
			return fmt.Errorf("duplicate mount path %s for additional sidecar %s", sidecar.MountPath, sidecar.Image)
		}
		seenMountPaths[sidecar.MountPath] = true
	}
	return nil
}

func (b *KubernetesBackend) configureImageVolumes(ctx context.Context) error {
	b.useImageVolumes = false
	if b.config.UseImageVolumes != nil && !*b.config.UseImageVolumes {
		if err := b.runStartupPreflight(ctx, false); err != nil {
			return err
		}
		log.Infof(ctx, "Kubernetes image-volume mode resolved: forced-off (legacy copy path)")
		return nil
	}

	if err := b.runStartupPreflight(ctx, true); err != nil {
		if b.config.UseImageVolumes != nil {
			return err
		}
		log.Warnf(ctx, "Kubernetes image-volume auto-detection failed; falling back to the legacy copy path: %v", err)
		if legacyErr := b.runStartupPreflight(ctx, false); legacyErr != nil {
			return legacyErr
		}
		log.Infof(ctx, "Kubernetes image-volume mode resolved: auto-fallback (legacy copy path)")
		return nil
	}

	b.useImageVolumes = true
	if b.config.UseImageVolumes != nil {
		log.Infof(ctx, "Kubernetes image-volume mode resolved: forced-on")
	} else {
		log.Infof(ctx, "Kubernetes image-volume mode resolved: auto-on")
	}
	return nil
}

func (b *KubernetesBackend) runStartupPreflight(ctx context.Context, useImageVolumes bool) error {
	job := b.startupPreflightJob(useImageVolumes)
	createdJob, err := b.clientset.BatchV1().Jobs(b.config.Namespace).Create(ctx, job, metav1.CreateOptions{})
	if err != nil {
		return b.startupPreflightError(err, useImageVolumes)
	}
	defer func() {
		if err := b.deleteJob(context.Background(), createdJob.Name); err != nil {
			log.Warnf(ctx, "Failed to delete startup preflight Job %s: %v", createdJob.Name, err)
		}
	}()

	timeout := b.config.PreflightTimeout
	if timeout <= 0 {
		timeout = startupPreflightTimeout
	}
	preflightCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := b.waitForStartupPreflight(ctx, preflightCtx, createdJob, useImageVolumes); err != nil {
		if err == context.Canceled && ctx.Err() != nil {
			return ctx.Err()
		}
		return b.startupPreflightError(err, useImageVolumes)
	}

	return nil
}

func (b *KubernetesBackend) startupPreflightJob(useImageVolumes bool) *batchv1.Job {
	backoffLimit := int32(0)
	pullPolicy := normalizePullPolicy(b.config.ImagePullPolicy)
	podSpec := b.basePodSpec()
	podSpec.RestartPolicy = corev1.RestartPolicyNever
	preflightRes := b.preflightResourceRequirements()
	if useImageVolumes {
		podSpec.InitContainers = nil
		podSpec.Volumes = append(podSpec.Volumes, imageVolume(startupPreflightImageVolumeName, b.config.PreflightImage, pullPolicy))
		podSpec.Containers = []corev1.Container{
			{
				Name:            "main",
				Image:           b.config.PreflightImage,
				ImagePullPolicy: pullPolicy,
				Command:         []string{"/bin/sh", "-c", "test -d " + startupPreflightImageMountPath},
				Resources:       preflightRes,
				VolumeMounts: []corev1.VolumeMount{
					{
						Name:      startupPreflightImageVolumeName,
						MountPath: startupPreflightImageMountPath,
						ReadOnly:  true,
					},
				},
			},
		}
	} else {
		podSpec.InitContainers = []corev1.Container{
			{
				Name:            "root-init-preflight",
				Image:           b.config.PreflightImage,
				ImagePullPolicy: pullPolicy,
				Command:         []string{"/bin/sh", "-c", "true"},
				SecurityContext: rootSecurityContext(),
				Resources:       preflightRes,
			},
		}
		podSpec.Containers = []corev1.Container{
			{
				Name:            "main",
				Image:           b.config.PreflightImage,
				ImagePullPolicy: pullPolicy,
				Command:         []string{"/bin/sh", "-c", "true"},
				Resources:       preflightRes,
			},
		}
	}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("oz-preflight-%s-%d", kubernetesLabelHash(b.config.WorkerID), time.Now().UnixNano()),
			Namespace: b.config.Namespace,
		},
		Spec: batchv1.JobSpec{
			BackoffLimit: &backoffLimit,
			Template: corev1.PodTemplateSpec{
				Spec: podSpec,
			},
		},
	}
	return job
}

func (b *KubernetesBackend) waitForStartupPreflight(logCtx, ctx context.Context, job *batchv1.Job, useImageVolumes bool) error {
	if useImageVolumes {
		return b.waitForImageVolumeStartupPreflight(logCtx, ctx, job)
	}
	return b.waitForLegacyStartupPreflight(logCtx, ctx, job)
}

func (b *KubernetesBackend) waitForLegacyStartupPreflight(logCtx, ctx context.Context, job *batchv1.Job) error {
	podSelector := fmt.Sprintf("job-name=%s", job.Name)
	eventSelector := fmt.Sprintf("involvedObject.uid=%s", job.UID)
	ticker := time.NewTicker(startupPreflightPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			if ctx.Err() == context.DeadlineExceeded {
				return fmt.Errorf("timed out waiting for startup preflight Job %q to create a Pod or surface a controller failure", job.Name)
			}
			return ctx.Err()
		default:
		}

		pods, err := b.clientset.CoreV1().Pods(b.config.Namespace).List(ctx, metav1.ListOptions{
			LabelSelector: podSelector,
		})
		if err != nil {
			return fmt.Errorf("failed to list startup preflight Pods: %w", err)
		}
		if len(pods.Items) > 0 {
			return nil
		}

		events, err := b.clientset.CoreV1().Events(b.config.Namespace).List(ctx, metav1.ListOptions{
			FieldSelector: eventSelector,
		})
		if err != nil {
			return fmt.Errorf("failed to list startup preflight events: %w", err)
		}
		if err := startupPreflightFailureFromEvents(job.Name, events.Items); err != nil {
			log.Warnf(logCtx, "Startup preflight Job %s failed before creating a Pod: %v", job.Name, err)
			return err
		}

		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

func (b *KubernetesBackend) waitForImageVolumeStartupPreflight(logCtx, ctx context.Context, job *batchv1.Job) error {
	podSelector := fmt.Sprintf("job-name=%s", job.Name)
	eventSelector := fmt.Sprintf("involvedObject.uid=%s", job.UID)
	ticker := time.NewTicker(startupPreflightPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			if ctx.Err() == context.DeadlineExceeded {
				return fmt.Errorf("timed out waiting for startup preflight Job %q to complete or surface a failure", job.Name)
			}
			return ctx.Err()
		default:
		}

		jobState, err := b.clientset.BatchV1().Jobs(b.config.Namespace).Get(ctx, job.Name, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("failed to get startup preflight Job: %w", err)
		}
		if jobComplete(jobState) {
			return nil
		}

		pods, err := b.clientset.CoreV1().Pods(b.config.Namespace).List(ctx, metav1.ListOptions{
			LabelSelector: podSelector,
		})
		if err != nil {
			return fmt.Errorf("failed to list startup preflight Pods: %w", err)
		}
		if len(pods.Items) > 0 {
			for _, pod := range pods.Items {
				if pod.Status.Phase == corev1.PodSucceeded {
					return nil
				}
			}
			if failure := b.detectPodFailure(logCtx, pods.Items); failure != nil {
				log.Warnf(logCtx, "Startup preflight Job %s failed after creating a Pod: %v", job.Name, failure)
				return failure
			}
		}
		if jobFailed(jobState) {
			return fmt.Errorf("startup preflight Job %q failed", job.Name)
		}

		events, err := b.clientset.CoreV1().Events(b.config.Namespace).List(ctx, metav1.ListOptions{
			FieldSelector: eventSelector,
		})
		if err != nil {
			return fmt.Errorf("failed to list startup preflight events: %w", err)
		}
		if err := startupPreflightFailureFromEvents(job.Name, events.Items); err != nil {
			log.Warnf(logCtx, "Startup preflight Job %s failed before creating a Pod: %v", job.Name, err)
			return err
		}

		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

func startupPreflightFailureFromEvents(jobName string, events []corev1.Event) error {
	for _, event := range events {
		if event.Type != corev1.EventTypeWarning || event.Reason != "FailedCreate" {
			continue
		}
		message := strings.TrimSpace(event.Message)
		if message == "" {
			message = event.Reason
		}
		return fmt.Errorf("preflight Job %q could not create a Pod: %s", jobName, message)
	}
	return nil
}

func (b *KubernetesBackend) startupPreflightError(err error, useImageVolumes bool) error {
	if useImageVolumes {
		return fmt.Errorf("kubernetes image-volume startup preflight failed: verify service account/RBAC, Pod Security or admission policy, and Kubernetes/runtime image-volume support for namespace %q: %w", b.config.Namespace, err)
	}
	return fmt.Errorf("kubernetes startup preflight failed: the kubernetes backend requires creating task Jobs with a root init container for sidecar materialization; verify service account/RBAC and Pod Security or admission policy for namespace %q: %w", b.config.Namespace, err)
}

func (b *KubernetesBackend) workerLabels() map[string]string {
	labels := copyStringMap(b.config.ExtraLabels)
	if labels == nil {
		labels = make(map[string]string, 6)
	}
	labels[kubernetesWorkerIDLabel] = sanitizeKubernetesLabelValue(b.config.WorkerID)
	labels[kubernetesWorkerHashLabel] = kubernetesLabelHash(b.config.WorkerID)
	return labels
}

func (b *KubernetesBackend) baseLabels(taskID, executionID string) map[string]string {
	if strings.TrimSpace(executionID) == "" {
		executionID = taskID
	}
	labels := b.workerLabels()
	labels[kubernetesTaskIDLabel] = sanitizeKubernetesLabelValue(taskID)
	labels[kubernetesTaskHashLabel] = kubernetesLabelHash(taskID)
	labels[kubernetesExecutionIDLabel] = sanitizeKubernetesLabelValue(executionID)
	labels[kubernetesExecutionHashLabel] = kubernetesLabelHash(executionID)
	return labels
}

func (b *KubernetesBackend) listPods(ctx context.Context, labelSelector string) ([]corev1.Pod, error) {
	podList, err := retryKubernetesAPI(ctx, kubernetesAPIBackoff(), func() (*corev1.PodList, error) {
		requestCtx, cancel := context.WithTimeout(ctx, kubernetesAPIRequestTimeout)
		defer cancel()
		return b.clientset.CoreV1().Pods(b.config.Namespace).List(requestCtx, metav1.ListOptions{
			LabelSelector: labelSelector,
		})
	})
	if err != nil {
		return nil, err
	}
	return podList.Items, nil
}

func (b *KubernetesBackend) detectPodFailure(ctx context.Context, pods []corev1.Pod) error {
	return b.detectPodFailureAt(ctx, pods, nil, "")
}

func (b *KubernetesBackend) detectPodFailureAt(ctx context.Context, pods []corev1.Pod, job *batchv1.Job, source kubernetesFailureObservationSource) error {
	exactPod := singleJobPod(pods, job)
	for i := range pods {
		pod := &pods[i]
		if failure := b.inspectPodFailureAt(ctx, pod, job, source, pod == exactPod); failure != nil {
			logs := b.collectPodLogs(ctx, []corev1.Pod{*pod})
			if logs != "" {
				log.Infof(ctx, "Pod %s output:\n%s", pod.Name, logs)
			}
			return failure
		}
	}
	return nil
}

func (b *KubernetesBackend) inspectPodFailureAt(ctx context.Context, pod *corev1.Pod, job *batchv1.Job, source kubernetesFailureObservationSource, exactPod bool) error {
	var events []corev1.Event
	eventsLoaded := false
	loadEvents := func() []corev1.Event {
		if !eventsLoaded {
			events = b.collectKubernetesFailureEvents(ctx, job, pod)
			eventsLoaded = true
		}
		return events
	}
	withDetails := func(err error, container *types.KubernetesContainerFailureDetails) error {
		disposition := jobTerminationRequired
		if pod.Status.Phase == corev1.PodFailed || (job != nil && (jobFailed(job) || jobComplete(job))) {
			disposition = jobExecutionStopped
		}
		err = withJobDisposition(err, disposition)
		return withFailureDetails(err, buildKubernetesFailureDetails(source, job, pod, container, loadEvents()))
	}
	if (strings.EqualFold(pod.Status.Reason, "Evicted") || strings.Contains(strings.ToLower(pod.Status.Message), "evict")) && !hasTaskExit143(pod) {
		return withDetails(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonEvicted, b.podFailureError(pod)), nil)
	}

	restartableSidecars := restartableInitContainerNames(pod)

	for _, status := range pod.Status.InitContainerStatuses {
		// Init containers declared with restartPolicy: Always are native
		// sidecar containers: the kubelet restarts them while the pod runs and
		// stops them with SIGTERM once the main containers finish, and their
		// exit codes never determine pod or Job outcome. Skip the exit-code
		// check for them so normal pod wind-down (e.g. JVM services exiting
		// 143 on SIGTERM) is not misreported as a task failure. The waiting
		// checks below still apply to sidecars: one that cannot start blocks
		// the task container from ever running.
		if status.State.Terminated != nil && terminatedExitCode(status.State.Terminated) != 0 && !restartableSidecars[status.Name] {
			err := newBackendFailureWithExitCode(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonInitContainer, b.containerTerminatedFailureError(pod, "init container", status.Name, status.State.Terminated), terminatedExitCode(status.State.Terminated))
			return withDetails(err, terminatedContainerFailureDetails("init", status.Name, status.State.Terminated))
		}
		if status.State.Waiting != nil && isImmediateContainerFailure(status.State.Waiting.Reason) {
			kind := "init"
			if restartableSidecars[status.Name] {
				kind = "sidecar"
			}
			err := newBackendFailure(metrics.TaskFailurePhaseBackend, classifyWaitingReason(status.State.Waiting.Reason, true), b.containerWaitingFailureError(pod, "init container", status.Name, status.State.Waiting))
			return withDetails(err, waitingContainerFailureDetails(kind, status.Name, status.State.Waiting))
		}
	}

	for _, status := range pod.Status.ContainerStatuses {
		if status.State.Terminated != nil && terminatedExitCode(status.State.Terminated) != 0 {
			terminated := status.State.Terminated
			exitCode := terminatedExitCode(terminated)
			reason := classifyTerminatedReason(terminated.Reason)
			details := terminatedContainerFailureDetails("regular", status.Name, terminated)
			if exactPod && status.Name == kubernetesTaskContainerName && exitCode == sigtermExitCode && reason == metrics.TaskFailureReasonContainerExit {
				if reason, evidence, cause := b.diagnoseTaskExit143(ctx, pod, job, terminated.FinishedAt); cause != nil {
					failure := withDetails(newBackendFailureWithExitCode(metrics.TaskFailurePhaseBackend, reason, cause, exitCode), details)
					b.refreshFailureJobDetails(failure, evidence, job.UID)
					return failure
				}
			}
			err := newBackendFailureWithExitCode(metrics.TaskFailurePhaseBackend, reason, b.containerTerminatedFailureError(pod, "container", status.Name, terminated), exitCode)
			return withDetails(err, details)
		}
		if status.State.Waiting != nil && isImmediateContainerFailure(status.State.Waiting.Reason) {
			err := newBackendFailure(metrics.TaskFailurePhaseBackend, classifyWaitingReason(status.State.Waiting.Reason, false), b.containerWaitingFailureError(pod, "container", status.Name, status.State.Waiting))
			return withDetails(err, waitingContainerFailureDetails("regular", status.Name, status.State.Waiting))
		}
	}

	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodScheduled && condition.Status == corev1.ConditionFalse && condition.Reason == corev1.PodReasonUnschedulable {
			if b.shouldFailUnschedulablePod(pod) {
				return withDetails(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonUnschedulable, b.podConditionFailureError(pod, "is unschedulable", condition.Reason, condition.Message)), nil)
			}
		}
	}

	if pod.Status.Phase == corev1.PodPending || pod.Status.Phase == corev1.PodFailed {
		for _, event := range loadEvents() {
			if event.Reason == "FailedMount" || strings.Contains(event.Message, "MountVolume.SetUp failed") {
				return withDetails(newBackendFailure(metrics.TaskFailurePhaseBackend, metrics.TaskFailureReasonVolumeMount, b.podEventFailureError(pod, "failed to mount a volume", event)), nil)
			}
		}
	}
	if pod.Status.Phase == corev1.PodFailed {
		metricsReason := metrics.TaskFailureReasonJobFailed
		if strings.Contains(strings.ToLower(pod.Status.Reason+" "+pod.Status.Message), "deadline") {
			metricsReason = metrics.TaskFailureReasonActiveDeadline
		}
		return withDetails(newBackendFailure(metrics.TaskFailurePhaseBackend, metricsReason, b.podFailureError(pod)), nil)
	}

	return nil
}

// restartableInitContainerNames returns the names of init containers declared
// with restartPolicy: Always (native sidecar containers). Kubernetes excludes
// their exit codes from pod and Job outcome, so task failure detection must
// not treat their terminations as fatal.
func restartableInitContainerNames(pod *corev1.Pod) map[string]bool {
	names := make(map[string]bool, len(pod.Spec.InitContainers))
	for _, container := range pod.Spec.InitContainers {
		if container.RestartPolicy != nil && *container.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			names[container.Name] = true
		}
	}
	return names
}

func (b *KubernetesBackend) collectPodLogs(ctx context.Context, pods []corev1.Pod) string {
	var sections []string
	for _, pod := range pods {
		for _, container := range pod.Spec.InitContainers {
			if output, err := b.readContainerLogs(ctx, pod.Name, container.Name); err == nil && output != "" {
				sections = append(sections, fmt.Sprintf("[%s/%s]\n%s", pod.Name, container.Name, output))
			}
		}
		for _, container := range pod.Spec.Containers {
			if output, err := b.readContainerLogs(ctx, pod.Name, container.Name); err == nil && output != "" {
				sections = append(sections, fmt.Sprintf("[%s/%s]\n%s", pod.Name, container.Name, output))
			}
		}
	}
	return strings.Join(sections, "\n")
}

func (b *KubernetesBackend) readContainerLogs(ctx context.Context, podName, containerName string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, kubernetesAPIRequestTimeout)
	defer cancel()
	limitBytes := int64(maxLogBytes)
	req := b.clientset.CoreV1().Pods(b.config.Namespace).GetLogs(podName, &corev1.PodLogOptions{
		Container:  containerName,
		LimitBytes: &limitBytes,
	})
	stream, err := req.Stream(ctx)
	if err != nil {
		return "", err
	}
	defer func() {
		if err := stream.Close(); err != nil {
			log.Warnf(ctx, "Failed to close log stream for %s/%s: %v", podName, containerName, err)
		}
	}()

	data, err := io.ReadAll(io.LimitReader(stream, maxLogBytes))
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (b *KubernetesBackend) deleteJob(ctx context.Context, jobName string) error {
	return b.deleteTaskJob(ctx, jobName, nil)
}

func normalizePullPolicy(policy string) corev1.PullPolicy {
	switch corev1.PullPolicy(policy) {
	case corev1.PullAlways, corev1.PullNever, corev1.PullIfNotPresent:
		return corev1.PullPolicy(policy)
	default:
		return corev1.PullIfNotPresent
	}
}

func envSliceFromMap(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	result := make([]string, 0, len(values))
	for _, key := range keys {
		result = append(result, fmt.Sprintf("%s=%s", key, values[key]))
	}
	return result
}

func envStringsToKubernetesEnv(entries []string) []corev1.EnvVar {
	result := make([]corev1.EnvVar, 0, len(entries))
	for _, entry := range entries {
		key, value, hasEquals := strings.Cut(entry, "=")
		if !hasEquals || key == "" {
			continue
		}
		result = append(result, corev1.EnvVar{Name: key, Value: value})
	}
	return result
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

// taskJobExecIDSuffixLen is how many trailing characters of the execution ID are
// appended after the full run ID in a task Job name. It disambiguates re-executions
// (follow-up/handoff) of the same run while keeping the Job name within Kubernetes'
// 63-character limit for the job-name label the controller stamps on Pods.
const taskJobExecIDSuffixLen = 8

// kubernetesTaskJobName builds the task Job name as oz-task-<run>-exec-<exec-suffix>.
// The Job controller appends a random suffix when it creates the task Pod, so the Pod
// name becomes oz-task-<run>-exec-<exec-suffix>-<random>. The full run ID is embedded so
// Jobs and Pods stay greppable by run, while a short execution-ID suffix keeps the name
// unique across re-executions of the same run. The run fragment is truncated only as a
// defensive fallback so the name stays within the 63-character limit; a standard
// 36-character UUID run ID always fits without truncation.
func kubernetesTaskJobName(runID, executionID string) string {
	execFragment := lastKubernetesIDFragment(executionID, taskJobExecIDSuffixLen)
	if execFragment == "" {
		execFragment = "exec"
	}

	const prefix, sep = "oz-task-", "-exec-"
	maxRunLen := 63 - len(prefix) - len(sep) - len(execFragment)
	if maxRunLen < 0 {
		maxRunLen = 0
	}
	runFragment := sanitizeKubernetesNameFragment(runID)
	if len(runFragment) > maxRunLen {
		runFragment = strings.Trim(runFragment[:maxRunLen], "-")
	}
	if runFragment == "" {
		runFragment = "run"
	}

	return prefix + runFragment + sep + execFragment
}

// lastKubernetesIDFragment returns a DNS-label-safe fragment built from the last n
// characters of the sanitized id. It returns an empty string when id has no usable
// characters, so callers can substitute a fallback.
func lastKubernetesIDFragment(id string, n int) string {
	sanitized := sanitizeKubernetesNameFragment(id)
	if len(sanitized) > n {
		sanitized = strings.Trim(sanitized[len(sanitized)-n:], "-")
	}
	return sanitized
}

func sanitizeKubernetesLabelValue(value string) string {
	var builder strings.Builder
	for _, r := range strings.ToLower(value) {
		switch {
		case r >= 'a' && r <= 'z':
			builder.WriteRune(r)
		case r >= '0' && r <= '9':
			builder.WriteRune(r)
		case r == '-', r == '_', r == '.':
			builder.WriteRune(r)
		default:
			builder.WriteRune('-')
		}
	}

	sanitized := strings.Trim(builder.String(), "-_.")
	if sanitized == "" {
		return "unknown"
	}
	if len(sanitized) > 63 {
		sanitized = sanitized[:63]
		sanitized = strings.TrimRight(sanitized, "-_.")
	}
	if sanitized == "" {
		return "unknown"
	}
	return sanitized
}

func sanitizeKubernetesNameFragment(value string) string {
	var builder strings.Builder
	for _, r := range strings.ToLower(value) {
		switch {
		case r >= 'a' && r <= 'z':
			builder.WriteRune(r)
		case r >= '0' && r <= '9':
			builder.WriteRune(r)
		default:
			builder.WriteRune('-')
		}
	}

	return strings.Trim(builder.String(), "-")
}

func kubernetesLabelHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return fmt.Sprintf("%x", sum[:8])
}

func taskExecutionID(params *TaskParams) string {
	if params == nil {
		return ""
	}
	return executionIDOrTaskID(params.TaskID, params.ExecutionID)
}

// executionIDOrTaskID is the execution identity a task Job is named after. Execution and
// cancellation must derive it identically, or a cancellation would target a Job that was
// never created.
func executionIDOrTaskID(taskID, executionID string) string {
	if executionID := strings.TrimSpace(executionID); executionID != "" {
		return executionID
	}
	return taskID
}

func kubernetesTaskWrapperScript(taskEnv []string, hasCredentialProxy bool) string {
	var lines []string
	for _, entry := range taskEnv {
		name, _, hasEquals := strings.Cut(entry, "=")
		if hasEquals && strings.HasPrefix(name, metadataEnvPrefix) {
			lines = append(lines, "readonly "+shellSingleQuote(name))
		}
	}
	if hasCredentialProxy {
		for _, name := range credentialProxyReadonlyEnvNames {
			lines = append(lines, "readonly "+shellSingleQuote(name))
		}
	}
	lines = append(lines,
		"if [ -f \"$OZ_ENVIRONMENT_FILE\" ]; then",
		"  set -a",
		"  . \"$OZ_ENVIRONMENT_FILE\"",
		"  set +a",
		"fi",
	)
	if hasCredentialProxy {
		lines = append(lines, "", credentialProxyContainerCASetupScript())
	}
	lines = append(lines, "", "exec /agent/entrypoint.sh \"$@\"")
	return strings.Join(lines, "\n")
}

func kubernetesSidecarMaterializationScript() string {
	return strings.Join([]string{
		"tar \\",
		"  --exclude=./target \\",
		"  --exclude=./proc \\",
		"  --exclude=./sys \\",
		"  --exclude=./dev \\",
		"  --exclude=./.dockerenv \\",
		"  --exclude=./var/run/secrets \\",
		"  --exclude=./run/secrets \\",
		"  -C / -cf - . | tar --no-same-owner --no-same-permissions -C /target -xf -",
	}, "\n")
}

// mergeKubernetesEnvVars merges base and override env var slices.
// Override entries take precedence on name conflict.
func mergeKubernetesEnvVars(base, override []corev1.EnvVar) []corev1.EnvVar {
	seen := make(map[string]int, len(base)+len(override))
	result := make([]corev1.EnvVar, 0, len(base)+len(override))
	for _, e := range base {
		seen[e.Name] = len(result)
		result = append(result, e)
	}
	for _, e := range override {
		if idx, ok := seen[e.Name]; ok {
			result[idx] = e
		} else {
			result = append(result, e)
		}
	}
	return result
}

// preflightResourceRequirements returns the cpu/memory requests and limits for
// the startup preflight Job containers. When the backend config supplies
// PreflightResources, those values are used. Otherwise the built-in defaults
// are returned.
func (b *KubernetesBackend) preflightResourceRequirements() corev1.ResourceRequirements {
	if b.config.PreflightResources != nil {
		return *b.config.PreflightResources
	}
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("10m"),
			corev1.ResourceMemory: resource.MustParse("16Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("64Mi"),
		},
	}
}

func rootSecurityContext() *corev1.SecurityContext {
	rootUser := int64(0)
	rootGroup := int64(0)
	return &corev1.SecurityContext{
		RunAsUser:  &rootUser,
		RunAsGroup: &rootGroup,
	}
}

func (b *KubernetesBackend) jobFailureError(job *batchv1.Job) error {
	details := []string{
		fmt.Sprintf("kubernetes Job %s in namespace %s failed", job.Name, b.objectNamespace(job.Namespace)),
	}
	for _, condition := range job.Status.Conditions {
		if condition.Type != batchv1.JobFailed || condition.Status != corev1.ConditionTrue {
			continue
		}
		if condition.Reason != "" {
			details = append(details, "Job reason: "+condition.Reason)
		}
		if condition.Message != "" {
			details = append(details, "Job message: "+condition.Message)
		}
		break
	}
	return fmt.Errorf("%s", strings.Join(details, ". "))
}

// TODO: Send these Kubernetes diagnostics to the server as structured failure
// details so the UI/API can format them without parsing this human-readable
// message string.
func (b *KubernetesBackend) containerTerminatedFailureError(pod *corev1.Pod, kind, containerName string, terminated *corev1.ContainerStateTerminated) error {
	message := fmt.Sprintf("%s %s in %s exited with code %d", kind, containerName, b.podContext(pod), terminated.ExitCode)
	if signal := exitSignalName(terminated); signal != "" {
		message = fmt.Sprintf("%s (%s)", message, signal)
	}
	details := append([]string{message}, b.podStatusDetails(pod, terminated.Reason, terminated.Message)...)
	if guidance := b.terminationGuidance(kind, terminated); guidance != "" {
		details = append(details, guidance)
	}
	return fmt.Errorf("%s", strings.Join(details, ". "))
}

func (b *KubernetesBackend) containerWaitingFailureError(pod *corev1.Pod, kind, containerName string, waiting *corev1.ContainerStateWaiting) error {
	message := fmt.Sprintf("%s %s in %s is waiting: %s", kind, containerName, b.podContext(pod), waitingMessage(waiting))
	return fmt.Errorf("%s", strings.Join(append([]string{message}, b.podStatusDetails(pod, waiting.Reason, waiting.Message)...), ". "))
}

func (b *KubernetesBackend) podConditionFailureError(pod *corev1.Pod, summary, reason, message string) error {
	details := []string{fmt.Sprintf("%s %s", b.podContext(pod), summary)}
	if reason != "" {
		details = append(details, "Pod reason: "+reason)
	}
	if message != "" {
		details = append(details, "Pod message: "+message)
	}
	return fmt.Errorf("%s", strings.Join(details, ". "))
}

func (b *KubernetesBackend) podEventFailureError(pod *corev1.Pod, summary string, event corev1.Event) error {
	details := []string{fmt.Sprintf("%s %s", b.podContext(pod), summary)}
	if event.Reason != "" {
		details = append(details, "Kubernetes event reason: "+event.Reason)
	}
	if event.Message != "" {
		details = append(details, "Kubernetes event message: "+event.Message)
	}
	return fmt.Errorf("%s", strings.Join(details, ". "))
}

func (b *KubernetesBackend) podFailureError(pod *corev1.Pod) error {
	details := []string{fmt.Sprintf("%s failed", b.podContext(pod))}
	return fmt.Errorf("%s", strings.Join(append(details, b.podStatusDetails(pod, "", "")...), ". "))
}

func (b *KubernetesBackend) podContext(pod *corev1.Pod) string {
	details := []string{"namespace " + b.objectNamespace(pod.Namespace)}
	if pod.Labels["job-name"] != "" {
		details = append(details, "job "+pod.Labels["job-name"])
	}
	return fmt.Sprintf("pod %s (%s)", pod.Name, strings.Join(details, ", "))
}

func (b *KubernetesBackend) objectNamespace(namespace string) string {
	if namespace != "" {
		return namespace
	}
	return b.config.Namespace
}

func (b *KubernetesBackend) podStatusDetails(pod *corev1.Pod, reason, message string) []string {
	var details []string
	if pod.Status.Phase != "" {
		details = append(details, "Pod phase: "+string(pod.Status.Phase))
	}
	if reason == "" {
		reason = pod.Status.Reason
	}
	if reason != "" {
		details = append(details, "Pod reason: "+reason)
	}
	if message == "" {
		message = pod.Status.Message
	}
	if message != "" {
		details = append(details, "Pod message: "+message)
	}
	return details
}

func (b *KubernetesBackend) terminationGuidance(kind string, terminated *corev1.ContainerStateTerminated) string {
	if exitSignalName(terminated) != "SIGTERM" {
		return ""
	}
	switch kind {
	case "container":
		return "SIGTERM usually means Kubernetes or the container runtime asked the task process to stop; check pod events and node activity for eviction, preemption, node drain, activeDeadlineSeconds, or manual deletion."
	case "init container":
		return "SIGTERM usually means Kubernetes or the container runtime asked the setup process to stop; check pod events and node activity for eviction, preemption, node drain, activeDeadlineSeconds, or manual deletion."
	default:
		return "SIGTERM usually means Kubernetes or the container runtime asked the process to stop; check pod events and node activity for eviction, preemption, node drain, activeDeadlineSeconds, or manual deletion."
	}
}

func exitSignalName(terminated *corev1.ContainerStateTerminated) string {
	if signal := signalName(terminated.Signal); signal != "" {
		return signal
	}
	return signalName(terminated.ExitCode - 128)
}

func signalName(signal int32) string {
	switch signal {
	case 1:
		return "SIGHUP"
	case 2:
		return "SIGINT"
	case 3:
		return "SIGQUIT"
	case 6:
		return "SIGABRT"
	case 9:
		return "SIGKILL"
	case 15:
		return "SIGTERM"
	default:
		if signal > 0 {
			return fmt.Sprintf("signal %d", signal)
		}
		return ""
	}
}

func (b *KubernetesBackend) shouldFailUnschedulablePod(pod *corev1.Pod) bool {
	if b.config.UnschedulableTimeout == nil || *b.config.UnschedulableTimeout <= 0 {
		return false
	}
	return time.Since(pod.CreationTimestamp.Time) >= *b.config.UnschedulableTimeout
}

func isImmediateContainerFailure(reason string) bool {
	switch reason {
	case "CreateContainerConfigError", "CreateContainerError", "ErrImagePull", "ImagePullBackOff", "InvalidImageName":
		return true
	default:
		return false
	}
}

func classifyJobFailure(job *batchv1.Job) metrics.TaskFailureReason {
	for _, condition := range job.Status.Conditions {
		if condition.Type != batchv1.JobFailed || condition.Status != corev1.ConditionTrue {
			continue
		}
		detail := strings.ToLower(condition.Reason + " " + condition.Message)
		if strings.Contains(detail, "deadline") {
			return metrics.TaskFailureReasonActiveDeadline
		}
	}
	return metrics.TaskFailureReasonJobFailed
}

func classifyWaitingReason(reason string, initContainer bool) metrics.TaskFailureReason {
	switch reason {
	case "ErrImagePull", "ImagePullBackOff":
		return metrics.TaskFailureReasonImagePull
	case "InvalidImageName":
		return metrics.TaskFailureReasonInvalidImage
	case "CreateContainerConfigError", "CreateContainerError":
		if initContainer {
			return metrics.TaskFailureReasonInitContainer
		}
		return metrics.TaskFailureReasonContainerCreate
	default:
		if initContainer {
			return metrics.TaskFailureReasonInitContainer
		}
		return metrics.TaskFailureReasonContainerWait
	}
}

func classifyTerminatedReason(reason string) metrics.TaskFailureReason {
	if reason == "OOMKilled" {
		return metrics.TaskFailureReasonContainerOOM
	}
	return metrics.TaskFailureReasonContainerExit
}

func waitingMessage(waiting *corev1.ContainerStateWaiting) string {
	if waiting.Message == "" {
		return waiting.Reason
	}
	return fmt.Sprintf("%s: %s", waiting.Reason, waiting.Message)
}

func jobComplete(job *batchv1.Job) bool {
	for _, condition := range job.Status.Conditions {
		if condition.Type == batchv1.JobComplete && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func jobFailed(job *batchv1.Job) bool {
	for _, condition := range job.Status.Conditions {
		if condition.Type == batchv1.JobFailed && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}
