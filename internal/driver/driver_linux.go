//go:build linux

package driver

import (
	"github.com/rajch/clusterd/internal/platform"
	"github.com/rajch/clusterd/internal/platform/linux"
)

// New returns the platform network driver for the current OS.
func New() (platform.NetworkDriver, error) {
	return linux.New(), nil
}
