//go:build windows

package driver

import (
	"github.com/rajch/clusterd/internal/platform"
	"github.com/rajch/clusterd/internal/platform/windows"
)

// New returns the platform network driver for the current OS.
func New() (platform.NetworkDriver, error) {
	return windows.New(), nil
}
