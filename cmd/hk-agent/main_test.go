//go:build linux

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/internal/agentapi"
	"github.com/illumination-k/hakoniwa/runtime/agentboot"
)

func TestConfigFromEnv(t *testing.T) {
	variables := agentboot.Environment(
		hakoniwa.SandboxSpec{Token: "token", SessionKey: "key", Epoch: 3},
		agentboot.Layout{WorkspaceDir: "/workspace", TmpDir: "/tmp", ArchiveDir: "/archive"},
	)
	environ := make([]string, 0, len(variables)+2)
	environ = append(environ, "PATH=/bin")
	for _, v := range variables {
		environ = append(environ, v.Name+"="+v.Value)
	}
	environ = append(environ, "OPTIONS=a=b")
	config, err := configFromEnv(environ)
	if err != nil {
		t.Fatal(err)
	}
	if want := (agentapi.Credentials{Token: "token", SessionKey: "key", Epoch: 3}); config.Credentials != want {
		t.Errorf("credentials = %+v, want %+v", config.Credentials, want)
	}
	if config.WorkspaceDir != "/workspace" || config.TmpDir != "/tmp" || config.ArchiveDir != "/archive" {
		t.Errorf("directories = %q, %q, %q", config.WorkspaceDir, config.TmpDir, config.ArchiveDir)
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
