//go:build windows

package daemon

import (
	"github.com/rajch/clusterd/internal/platform"
	"github.com/rajch/clusterd/internal/platform/windows"
)

func newPlatformDriver() (platform.NetworkDriver, error) {
	return windows.New(), nil
}
