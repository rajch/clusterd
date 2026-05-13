//go:build linux

package daemon

import (
	"github.com/rajch/clusterd/internal/platform"
	"github.com/rajch/clusterd/internal/platform/linux"
)

func newPlatformDriver() (platform.NetworkDriver, error) {
	return linux.New(), nil
}
