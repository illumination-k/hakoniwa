package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/yaml"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/objectstore/azureblob"
	"github.com/illumination-k/hakoniwa/objectstore/s3"
	"github.com/illumination-k/hakoniwa/runtime/kube"
)

// config is the configuration of "hakoniwa serve". Every field can be in the
// YAML file under its JSON name, and in the environment as envPrefix plus that
// name in upper case, which wins. Anything but strings is JSON there. Secrets
// belong in the environment.
type config struct {
	ListenAddr string `json:"listen_addr"`
	// APIKeys maps namespaces to the hex SHA-256 of their API key.
	APIKeys map[string]string `json:"api_keys"`
	// PodTokenSecret is random and has at least 32 characters. Changing it
	// cuts off all running sandboxes.
	PodTokenSecret string `json:"pod_token_secret"`

	// InstanceID identifies this installation. The first start records it in the
	// bucket, and a server with another one refuses to start. If it is empty, the
	// one in the bucket is used, which is random at first.
	InstanceID string `json:"instance_id"`

	// Storage is "s3" or "azureblob". Credentials for S3 come from the usual
	// AWS variables or the workload identity. Azure does not verify the SHA-256 of
	// uploads, only their size is checked. Wrong content is noticed by a restore,
	// and by then later generations may share it.
	Storage           string `json:"storage"`
	S3Bucket          string `json:"s3_bucket"`
	S3Region          string `json:"s3_region"`
	S3Endpoint        string `json:"s3_endpoint"`
	S3PresignEndpoint string `json:"s3_presign_endpoint"`
	S3PathStyle       bool   `json:"s3_path_style"`
	AzureContainerURL string `json:"azure_container_url"`
	AzureAccountName  string `json:"azure_account_name"`
	AzureAccountKey   string `json:"azure_account_key"`

	// The rest of the sandbox settings and limits have the defaults of
	// kube.Config and hakoniwa.Limits.
	SandboxNamespace    string `json:"sandbox_namespace"`
	SandboxImage        string `json:"sandbox_image"`
	AgentImage          string `json:"agent_image"`
	RuntimeClass        string `json:"runtime_class"`
	SandboxCPU          string `json:"sandbox_cpu"`
	SandboxMemory       string `json:"sandbox_memory"`
	WorkspaceVolumeSize string `json:"workspace_volume_size"`
	TmpVolumeSize       string `json:"tmp_volume_size"`
	ArchiveVolumeSize   string `json:"archive_volume_size"`
	// SharedVolume, which is off by default, gives sandboxes /shared/user and
	// /shared/session on one ReadWriteMany volume per namespace, of this storage
	// class and size. YAML has on and off for it, the environment only true and
	// false.
	SharedVolume           bool   `json:"shared_volume"`
	UserVolumeStorageClass string `json:"user_volume_storage_class"`
	UserVolumeSize         string `json:"user_volume_size"`
	// The rest is only used with SharedVolume, for what destroyed sessions leave in
	// /shared/session. SharedSweepInterval, such as 30m, is how often it is replaced
	// by a snapshot (1h); 0 turns that off. Snapshots are deleted after
	// SharedSnapshotRetentionDays (30) in any case, even without SharedVolume. 0
	// stands for the defaults of hakoniwa.SharedConfig in the others.
	SharedSweepInterval         duration `json:"shared_sweep_interval"`
	SharedSweepParallel         int      `json:"shared_sweep_parallel"`
	SharedSweepMaxAttempts      int      `json:"shared_sweep_max_attempts"`
	SharedSnapshotRetentionDays int64    `json:"shared_snapshot_retention_days"`
	SharedSnapshotMaxBytes      int64    `json:"shared_snapshot_max_bytes"`

	ActiveDeadlineSeconds int64 `json:"active_deadline_seconds"`

	// MaxGenerationBytes must be at least three times MaxWorkspaceBytes.
	MaxWorkspaceBytes        int64 `json:"max_workspace_bytes"`
	MaxWorkspaceFiles        int64 `json:"max_workspace_files"`
	MaxGenerations           int   `json:"max_generations"`
	MaxGenerationBytes       int64 `json:"max_generation_bytes"`
	StartTimeoutSeconds      int64 `json:"start_timeout_seconds"`
	CheckpointTimeoutSeconds int64 `json:"checkpoint_timeout_seconds"`
	RestoreTimeoutSeconds    int64 `json:"restore_timeout_seconds"`

	// MaxSandboxes is per namespace. SandboxLifetimeSeconds must be less than
	// ActiveDeadlineSeconds.
	MaxSandboxes           int   `json:"max_sandboxes"`
	SandboxLifetimeSeconds int64 `json:"sandbox_lifetime_seconds"`
	MinIdleTimeoutSeconds  int64 `json:"min_idle_timeout_seconds"`
	SweepIntervalSeconds   int64 `json:"sweep_interval_seconds"`

	LeaseNamespace string `json:"lease_namespace"`
	LeaseName      string `json:"lease_name"`
}

const envPrefix = "HAKONIWA_"

// maxRetentionDays is more than anybody needs and far from overflowing.
const maxRetentionDays = 36500

// duration is written as in "1h30m", or 0.
type duration time.Duration

// UnmarshalJSON also accepts the number 0, which is how YAML has it.
func (d *duration) UnmarshalJSON(data []byte) error {
	parsed, err := time.ParseDuration(strings.Trim(string(data), `"`))
	*d = duration(parsed)
	return err
}

// loadConfig reads the file, if any, and then the environment.
func loadConfig(path string, lookupEnv func(string) (string, bool)) (*config, error) {
	c := &config{
		ListenAddr:       ":8080",
		Storage:          "s3",
		SandboxNamespace: "hakoniwa-sandboxes",
		LeaseNamespace:   "hakoniwa-system",
		LeaseName:        "hakoniwa-server",

		SharedSweepInterval:         duration(time.Hour),
		SharedSnapshotRetentionDays: 30,
	}
	if path != "" {
		content, err := os.ReadFile(path) //nolint:gosec // named by whoever starts the server
		if err != nil {
			return nil, err
		}
		if err := yaml.UnmarshalStrict(content, c); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	fields := reflect.ValueOf(c).Elem()
	for i := range fields.NumField() {
		name := envPrefix + strings.ToUpper(fields.Type().Field(i).Tag.Get("json"))
		value, ok := lookupEnv(name)
		if !ok {
			continue
		}
		if field := fields.Field(i); field.Kind() == reflect.String {
			field.SetString(value)
		} else if d, ok := reflect.TypeAssert[*duration](field.Addr()); ok {
			if err := d.UnmarshalJSON([]byte(value)); err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
		} else if err := json.Unmarshal([]byte(value), field.Addr().Interface()); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
	}
	return c, c.validate()
}

// validate checks what is not checked where it is used.
func (c *config) validate() error {
	var errs []error
	for name, value := range map[string]int64{
		"active_deadline_seconds":    c.ActiveDeadlineSeconds,
		"max_workspace_bytes":        c.MaxWorkspaceBytes,
		"max_workspace_files":        c.MaxWorkspaceFiles,
		"max_generations":            int64(c.MaxGenerations),
		"max_generation_bytes":       c.MaxGenerationBytes,
		"start_timeout_seconds":      c.StartTimeoutSeconds,
		"checkpoint_timeout_seconds": c.CheckpointTimeoutSeconds,
		"restore_timeout_seconds":    c.RestoreTimeoutSeconds,
		"max_sandboxes":              int64(c.MaxSandboxes),
		"sandbox_lifetime_seconds":   c.SandboxLifetimeSeconds,
		"min_idle_timeout_seconds":   c.MinIdleTimeoutSeconds,
		"sweep_interval_seconds":     c.SweepIntervalSeconds,
		"shared_sweep_interval":      int64(c.SharedSweepInterval),
		"shared_sweep_parallel":      int64(c.SharedSweepParallel),
		"shared_sweep_max_attempts":  int64(c.SharedSweepMaxAttempts),
		"shared_snapshot_max_bytes":  c.SharedSnapshotMaxBytes,
	} {
		if value < 0 {
			errs = append(errs, fmt.Errorf("%s is negative", name))
		}
	}
	// 0 could be taken for both "at once" and "never".
	if days := c.SharedSnapshotRetentionDays; days < 1 || days > maxRetentionDays {
		errs = append(errs, fmt.Errorf("shared_snapshot_retention_days is not between 1 and %d", maxRetentionDays))
	}
	if c.Storage != "s3" && c.Storage != "azureblob" {
		errs = append(errs, fmt.Errorf("storage %q is neither s3 nor azureblob", c.Storage))
	}
	// Either may be the default.
	if limits := c.limits().WithDefaults(); limits.GenerationBytes/3 < limits.WorkspaceBytes {
		errs = append(errs, fmt.Errorf("max_generation_bytes %d is less than three times max_workspace_bytes %d", limits.GenerationBytes, limits.WorkspaceBytes))
	}
	return errors.Join(errs...)
}

func (c *config) s3() s3.Config {
	return s3.Config{
		Bucket:          c.S3Bucket,
		Region:          c.S3Region,
		Endpoint:        c.S3Endpoint,
		PresignEndpoint: c.S3PresignEndpoint,
		UsePathStyle:    c.S3PathStyle,
	}
}

func (c *config) azure() azureblob.Config {
	return azureblob.Config{ContainerURL: c.AzureContainerURL, AccountName: c.AzureAccountName, AccountKey: c.AzureAccountKey}
}

func (c *config) limits() hakoniwa.Limits {
	return hakoniwa.Limits{
		WorkspaceBytes:    c.MaxWorkspaceBytes,
		WorkspaceFiles:    c.MaxWorkspaceFiles,
		Generations:       c.MaxGenerations,
		GenerationBytes:   c.MaxGenerationBytes,
		Sandboxes:         c.MaxSandboxes,
		SandboxLifetime:   time.Duration(c.SandboxLifetimeSeconds) * time.Second,
		MinIdleTimeout:    time.Duration(c.MinIdleTimeoutSeconds) * time.Second,
		StartTimeout:      time.Duration(c.StartTimeoutSeconds) * time.Second,
		CheckpointTimeout: time.Duration(c.CheckpointTimeoutSeconds) * time.Second,
		RestoreTimeout:    time.Duration(c.RestoreTimeoutSeconds) * time.Second,
	}
}

// snapshotRetention applies with and without the shared volume.
func (c *config) snapshotRetention() time.Duration {
	return time.Duration(c.SharedSnapshotRetentionDays) * 24 * time.Hour
}

// shared returns nil without the shared volume.
func (c *config) shared() *hakoniwa.SharedConfig {
	if !c.SharedVolume {
		return nil
	}
	return &hakoniwa.SharedConfig{
		SweepInterval: time.Duration(c.SharedSweepInterval),
		SnapshotBytes: c.SharedSnapshotMaxBytes,
		Parallel:      c.SharedSweepParallel,
		MaxAttempts:   c.SharedSweepMaxAttempts,
	}
}

func (c *config) kube(instanceID string) (kube.Config, error) {
	k := kube.Config{
		Namespace:        c.SandboxNamespace,
		InstanceID:       instanceID,
		Image:            c.SandboxImage,
		AgentImage:       c.AgentImage,
		RuntimeClassName: c.RuntimeClass,
		ActiveDeadline:   time.Duration(c.ActiveDeadlineSeconds) * time.Second,

		SharedVolume:           c.SharedVolume,
		UserVolumeStorageClass: c.UserVolumeStorageClass,
	}
	for _, field := range []struct {
		name, value string
		quantity    *resource.Quantity
	}{
		{"sandbox_cpu", c.SandboxCPU, &k.CPU},
		{"sandbox_memory", c.SandboxMemory, &k.Memory},
		{"workspace_volume_size", c.WorkspaceVolumeSize, &k.WorkspaceSize},
		{"tmp_volume_size", c.TmpVolumeSize, &k.TmpSize},
		{"archive_volume_size", c.ArchiveVolumeSize, &k.ArchiveSize},
		{"user_volume_size", c.UserVolumeSize, &k.UserVolumeSize},
	} {
		if field.value == "" {
			continue
		}
		quantity, err := resource.ParseQuantity(field.value)
		if err != nil || quantity.Sign() <= 0 {
			return k, fmt.Errorf("%s: %q is not a positive quantity", field.name, field.value)
		}
		*field.quantity = quantity
	}
	return k, nil
}
