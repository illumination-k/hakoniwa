package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	"github.com/illumination-k/hakoniwa"
)

func load(t *testing.T, file string, env map[string]string) (*config, error) {
	t.Helper()
	path := ""
	if file != "" {
		path = filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(file), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return loadConfig(path, func(name string) (string, bool) {
		value, ok := env[name]
		return value, ok
	})
}

func TestEnvironmentOverridesFile(t *testing.T) {
	t.Parallel()
	c, err := load(t, `
s3_bucket: from-file
s3_path_style: true
sandbox_cpu: 250m
start_timeout_seconds: 60
api_keys: {acme: aa}
`, map[string]string{
		"HAKONIWA_S3_BUCKET":             "from-env",
		"HAKONIWA_START_TIMEOUT_SECONDS": "90",
		"HAKONIWA_API_KEYS":              `{"other":"bb"}`,
		"HAKONIWA_POD_TOKEN_SECRET":      "12345", // not a number
	})
	if err != nil {
		t.Fatal(err)
	}
	if s3 := c.s3(); s3.Bucket != "from-env" || !s3.UsePathStyle {
		t.Errorf("s3 = %+v", s3)
	}
	if got := c.limits().StartTimeout; got != 90*time.Second {
		t.Errorf("start timeout = %s", got)
	}
	if c.APIKeys["other"] != "bb" || c.PodTokenSecret != "12345" {
		t.Errorf("config = %+v", c)
	}
	k, err := c.kube("test")
	if err != nil || k.CPU.String() != "250m" || !k.Memory.IsZero() || k.Namespace != "hakoniwa-sandboxes" {
		t.Errorf("kube = %+v, %v", k, err)
	}
}

func TestSharedVolume(t *testing.T) {
	t.Parallel()
	const settings = "{shared_volume: %s, user_volume_storage_class: nfs, user_volume_size: 5Gi}"
	for _, test := range []struct {
		file string
		env  map[string]string
		want bool
	}{
		{file: "{}"},
		{file: fmt.Sprintf(settings, "off")},
		{file: fmt.Sprintf(settings, "on"), want: true},
		{file: fmt.Sprintf(settings, "off"), env: map[string]string{"HAKONIWA_SHARED_VOLUME": "true"}, want: true},
	} {
		c, err := load(t, test.file, test.env)
		if err != nil {
			t.Fatal(err)
		}
		k, err := c.kube("test")
		if err != nil || k.SharedVolume != test.want {
			t.Errorf("%s, %v: kube = %+v, %v", test.file, test.env, k, err)
		}
		if test.want && (k.UserVolumeStorageClass != "nfs" || k.UserVolumeSize.String() != "5Gi") {
			t.Errorf("%s: kube = %+v", test.file, k)
		}
	}
}

func TestSharedSweep(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		file string
		env  map[string]string
		want hakoniwa.SharedConfig
		// retention is that of snapshots, in days.
		retention int
	}{
		{file: "{}", want: hakoniwa.SharedConfig{SweepInterval: time.Hour}, retention: 30},
		{file: "shared_sweep_interval: 0", want: hakoniwa.SharedConfig{}, retention: 30},
		{
			file: "{shared_sweep_interval: 90m, shared_snapshot_retention_days: 7, shared_snapshot_max_bytes: 5, shared_sweep_parallel: 3, shared_sweep_max_attempts: 4}",
			want: hakoniwa.SharedConfig{SweepInterval: 90 * time.Minute, SnapshotBytes: 5, Parallel: 3, MaxAttempts: 4},

			retention: 7,
		},
		{
			file: "shared_sweep_interval: 0",
			env:  map[string]string{"HAKONIWA_SHARED_SWEEP_INTERVAL": "2s"},
			want: hakoniwa.SharedConfig{SweepInterval: 2 * time.Second},

			retention: 30,
		},
	} {
		c, err := load(t, test.file, test.env)
		if err != nil {
			t.Fatal(err)
		}
		if c.shared() != nil {
			t.Errorf("%s: sweeps without the shared volume", test.file)
		}
		if got, want := c.snapshotRetention(), time.Duration(test.retention)*24*time.Hour; got != want {
			t.Errorf("%s: snapshots are kept for %s without the shared volume, want %s", test.file, got, want)
		}
		c.SharedVolume = true
		if got := c.shared(); *got != test.want {
			t.Errorf("%s: %+v, want %+v", test.file, *got, test.want)
		}
	}
}

func TestInvalidConfig(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		file string
		env  map[string]string
	}{
		"unknown field":   {file: "s3_buckett: x"},
		"unknown storage": {file: "storage: gcs"},
		"negative":        {file: "max_generations: -1"},
		"removed setting": {file: "workspace_backing: user_volume"},
		"no unit":         {file: "shared_sweep_interval: 30"},
		"negative sweep":  {file: "shared_sweep_interval: -1h"},
		"no retention":    {file: "shared_snapshot_retention_days: 0"},
		"long retention":  {file: "shared_snapshot_retention_days: 99999999999"},
		"bad variable":    {env: map[string]string{"HAKONIWA_SHARED_SWEEP_INTERVAL": "often"}},
		"not a switch":    {file: "shared_volume: sometimes"},
		"few generations": {file: "{max_workspace_bytes: 1000, max_generation_bytes: 2999}"},
		"large workspace": {file: "max_workspace_bytes: 19327352832"},
		"small total":     {file: "max_generation_bytes: 2147483648"},
		"not a number":    {env: map[string]string{"HAKONIWA_MAX_GENERATIONS": "many"}},
	} {
		if c, err := load(t, test.file, test.env); err == nil {
			t.Errorf("%s: accepted as %+v", name, c)
		}
	}
	for name, file := range map[string]string{
		"default limits":            "",
		"default workspace":         "max_workspace_bytes: 17179869184",
		"three times the workspace": "{max_workspace_bytes: 1000, max_generation_bytes: 3000}",
	} {
		if _, err := load(t, file, nil); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	c, err := load(t, "sandbox_memory: lots", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.kube("test"); err == nil {
		t.Error("accepted a malformed quantity")
	}
	if _, err := loadConfig(filepath.Join(t.TempDir(), "missing"), os.LookupEnv); err == nil {
		t.Error("accepted a missing file")
	}
}

// The ConfigMaps in the repository must match the config struct.
func TestDeployedConfig(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"../../deploy/config.yaml", "../../test/e2e/manifests/config.yaml"} {
		content, err := os.ReadFile(path) //nolint:gosec // found in this repository
		if err != nil {
			t.Fatal(err)
		}
		var configMap corev1.ConfigMap
		if err = yaml.UnmarshalStrict(content, &configMap); err != nil {
			t.Fatal(err)
		}
		c, err := load(t, configMap.Data["config.yaml"], nil)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if _, err := c.kube("test"); err != nil || c.S3Bucket == "" || c.SandboxImage == "" || c.AgentImage == "" {
			t.Errorf("%s: %+v, %v", path, c, err)
		}
	}
}
