package config

import (
	"fmt"
	"os"
	"strconv"
)

// Config holds all configuration for the Builder service.
type Config struct {
	// HTTP server
	Port int

	// Docker daemon socket path
	DockerHost string

	// Registry where built images and checkpoints are pushed
	RegistryHost     string
	RegistryUser     string
	RegistryPassword string

	// Temporary workspace for extracted build contexts
	WorkspaceDir string

	// Maximum upload size in bytes (default 512 MB)
	MaxUploadBytes int64
}

// Load reads configuration from environment variables with sensible defaults.
func Load() (*Config, error) {
	port, err := intEnv("BUILDER_PORT", 8080)
	if err != nil {
		return nil, fmt.Errorf("invalid BUILDER_PORT: %w", err)
	}

	maxUpload, err := int64Env("BUILDER_MAX_UPLOAD_MB", 512)
	if err != nil {
		return nil, fmt.Errorf("invalid BUILDER_MAX_UPLOAD_MB: %w", err)
	}

	cfg := &Config{
		Port:             port,
		DockerHost:       getEnv("DOCKER_HOST", "unix:///var/run/docker.sock"),
		RegistryHost:     requireEnv("REGISTRY_HOST"),
		RegistryUser:     getEnv("REGISTRY_USER", ""),
		RegistryPassword: getEnv("REGISTRY_PASSWORD", ""),
		WorkspaceDir:     getEnv("BUILDER_WORKSPACE_DIR", "/tmp/basil-builder"),
		MaxUploadBytes:   maxUpload * 1024 * 1024,
	}

	return cfg, nil
}

func getEnv(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return fallback
}

func requireEnv(key string) string {
	v := os.Getenv(key)
	if v == "" {
		fmt.Fprintf(os.Stderr, "warning: required env var %s is not set\n", key)
	}
	return v
}

func intEnv(key string, fallback int) (int, error) {
	v, ok := os.LookupEnv(key)
	if !ok {
		return fallback, nil
	}
	return strconv.Atoi(v)
}

func int64Env(key string, fallback int64) (int64, error) {
	v, ok := os.LookupEnv(key)
	if !ok {
		return fallback, nil
	}
	return strconv.ParseInt(v, 10, 64)
}
