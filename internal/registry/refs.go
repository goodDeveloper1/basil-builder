// Package registry provides helpers for pushing images to the Basil registry
// and for generating consistent image reference strings.
package registry

import (
	"fmt"
)

// Ref returns the full image reference for a final build.
//   - registryHost: e.g. "registry.basil.internal:5000"
//   - appName:      e.g. "my-api"
//   - version:      e.g. "1.2.0"
func Ref(registryHost, appName, version string) string {
	return fmt.Sprintf("%s/%s:%s", registryHost, appName, version)
}

// CheckpointRef returns the image reference for a template/deps checkpoint.
func CheckpointRef(registryHost, appName, version string) string {
	return fmt.Sprintf("%s/%s:%s-checkpoint", registryHost, appName, version)
}
