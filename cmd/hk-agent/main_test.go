//go:build linux

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/illumination-k/hakoniwa/internal/agentapi"
)

func TestConfigFromEnv(t *testing.T) {
	config, err := configFromEnv([]string{
		"PATH=/bin",
		"HK_POD_TOKEN=token",
		"HK_SESSION_KEY=key",
		"HK_EPOCH=3",
		"HK_WORKSPACE_DIR=/workspace",
		"HK_TMP_DIR=/tmp",
		"HK_ARCHIVE_DIR=/archive",
		"HK_WORKSPACE_REUSED=true",
		"OPTIONS=a=b",
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := (agentapi.Credentials{Token: "token", SessionKey: "key", Epoch: 3}); config.Credentials != want {
		t.Errorf("credentials = %+v, want %+v", config.Credentials, want)
	}
	if config.WorkspaceDir != "/workspace" || config.TmpDir != "/tmp" || config.ArchiveDir != "/archive" {
		t.Errorf("directories = %q, %q, %q", config.WorkspaceDir, config.TmpDir, config.ArchiveDir)
	}
	if !config.WorkspaceReused {
		t.Error("the workspace does not count as reused")
	}
	// Commands must not see the token.
	if want := []string{"PATH=/bin", "OPTIONS=a=b"}; !slices.Equal(config.Env, want) {
		t.Errorf("command environment = %q, want %q", config.Env, want)
	}
	if _, err := configFromEnv(nil); err == nil {
		t.Error("accepted an environment without an epoch")
	}
}

func TestInstall(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hk-agent")
	if err := install(path); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(self) //nolint:gosec // its own path
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path) //nolint:gosec // written by the test
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Error("the copy differs")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o555 != 0o555 {
		t.Errorf("mode = %s, want it to be executable by everyone", info.Mode())
	}
}
