package config

import (
	"os"
	"testing"
)

// setEnv sets environment variables for the duration of a test and restores
// them (or unsets them) in t.Cleanup.
func setEnv(t *testing.T, pairs ...string) {
	t.Helper()
	for i := 0; i < len(pairs)-1; i += 2 {
		key, val := pairs[i], pairs[i+1]
		prev, existed := os.LookupEnv(key)
		os.Setenv(key, val)
		t.Cleanup(func() {
			if existed {
				os.Setenv(key, prev)
			} else {
				os.Unsetenv(key)
			}
		})
	}
}

func unsetEnv(t *testing.T, keys ...string) {
	t.Helper()
	for _, key := range keys {
		prev, existed := os.LookupEnv(key)
		os.Unsetenv(key)
		t.Cleanup(func() {
			if existed {
				os.Setenv(key, prev)
			}
		})
	}
}

// ─── defaults ─────────────────────────────────────────────────────────────────

func TestLoad_Defaults(t *testing.T) {
	// Clear all Builder env vars so defaults kick in.
	unsetEnv(t,
		"BUILDER_PORT", "DOCKER_HOST", "REGISTRY_HOST",
		"REGISTRY_USER", "REGISTRY_PASSWORD",
		"BUILDER_WORKSPACE_DIR", "BUILDER_MAX_UPLOAD_MB",
	)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}

	if cfg.Port != 8080 {
		t.Errorf("Port = %d; want 8080", cfg.Port)
	}
	if cfg.DockerHost != "unix:///var/run/docker.sock" {
		t.Errorf("DockerHost = %q; want unix:///var/run/docker.sock", cfg.DockerHost)
	}
	if cfg.WorkspaceDir != "/tmp/basil-builder" {
		t.Errorf("WorkspaceDir = %q; want /tmp/basil-builder", cfg.WorkspaceDir)
	}
	// Default 512 MB in bytes
	const wantBytes = 512 * 1024 * 1024
	if cfg.MaxUploadBytes != wantBytes {
		t.Errorf("MaxUploadBytes = %d; want %d", cfg.MaxUploadBytes, wantBytes)
	}
}

// ─── custom values ────────────────────────────────────────────────────────────

func TestLoad_CustomPort(t *testing.T) {
	setEnv(t, "BUILDER_PORT", "9090")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if cfg.Port != 9090 {
		t.Errorf("Port = %d; want 9090", cfg.Port)
	}
}

func TestLoad_CustomRegistryHost(t *testing.T) {
	setEnv(t, "REGISTRY_HOST", "my-registry.example.com:5000")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if cfg.RegistryHost != "my-registry.example.com:5000" {
		t.Errorf("RegistryHost = %q; want my-registry.example.com:5000", cfg.RegistryHost)
	}
}

func TestLoad_CustomMaxUploadMB(t *testing.T) {
	setEnv(t, "BUILDER_MAX_UPLOAD_MB", "128")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	const want = 128 * 1024 * 1024
	if cfg.MaxUploadBytes != want {
		t.Errorf("MaxUploadBytes = %d; want %d", cfg.MaxUploadBytes, want)
	}
}

func TestLoad_CustomWorkspaceDir(t *testing.T) {
	setEnv(t, "BUILDER_WORKSPACE_DIR", "/var/basil/builds")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if cfg.WorkspaceDir != "/var/basil/builds" {
		t.Errorf("WorkspaceDir = %q; want /var/basil/builds", cfg.WorkspaceDir)
	}
}

func TestLoad_RegistryCredentials(t *testing.T) {
	setEnv(t,
		"REGISTRY_USER", "basil-ci",
		"REGISTRY_PASSWORD", "s3cr3t",
	)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if cfg.RegistryUser != "basil-ci" {
		t.Errorf("RegistryUser = %q; want basil-ci", cfg.RegistryUser)
	}
	if cfg.RegistryPassword != "s3cr3t" {
		t.Errorf("RegistryPassword = %q; want s3cr3t", cfg.RegistryPassword)
	}
}

func TestLoad_DockerHostOverride(t *testing.T) {
	setEnv(t, "DOCKER_HOST", "tcp://docker.basil.internal:2376")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if cfg.DockerHost != "tcp://docker.basil.internal:2376" {
		t.Errorf("DockerHost = %q; want tcp://docker.basil.internal:2376", cfg.DockerHost)
	}
}

// ─── invalid values ───────────────────────────────────────────────────────────

func TestLoad_InvalidPort_ReturnsError(t *testing.T) {
	setEnv(t, "BUILDER_PORT", "not-a-number")

	_, err := Load()
	if err == nil {
		t.Fatal("expected error for invalid BUILDER_PORT, got nil")
	}
}

func TestLoad_InvalidMaxUploadMB_ReturnsError(t *testing.T) {
	setEnv(t, "BUILDER_MAX_UPLOAD_MB", "abc")

	_, err := Load()
	if err == nil {
		t.Fatal("expected error for invalid BUILDER_MAX_UPLOAD_MB, got nil")
	}
}

func TestLoad_ZeroPort_UsesZero(t *testing.T) {
	// Port 0 is technically valid (OS assigns one); Load should not error.
	setEnv(t, "BUILDER_PORT", "0")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if cfg.Port != 0 {
		t.Errorf("Port = %d; want 0", cfg.Port)
	}
}

func TestLoad_MaxUploadMBConvertedToBytes(t *testing.T) {
	setEnv(t, "BUILDER_MAX_UPLOAD_MB", "1")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if cfg.MaxUploadBytes != 1024*1024 {
		t.Errorf("MaxUploadBytes = %d; want %d (1 MB)", cfg.MaxUploadBytes, 1024*1024)
	}
}
