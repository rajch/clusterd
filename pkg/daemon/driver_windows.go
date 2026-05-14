//go:build windows

package daemon

import (
	"github.com/rajch/clusterd/internal/driver"
	"github.com/rajch/clusterd/internal/platform"
)

func newPlatformDriver() (platform.NetworkDriver, error) {
	return driver.New()
}
