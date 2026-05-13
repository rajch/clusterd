//go:build windows

// Package windows implements platform.NetworkDriver using the Host Network
// Service (HNS) API.
package windows

import (
	"context"
	"fmt"

	"github.com/rajch/clusterd/internal/platform"
)

// Driver implements platform.NetworkDriver for Windows/Hyper-V.
type Driver struct{}

var _ platform.NetworkDriver = (*Driver)(nil)

func New() *Driver { return &Driver{} }

func (d *Driver) BridgeName(networkID string) string {
	// HNS network names have no length restriction; use full ID for clarity.
	return fmt.Sprintf("clusterd-%s", networkID)
}

func (d *Driver) CreateBridge(ctx context.Context, cfg platform.NetworkConfig) error {
	// TODO: create HNS internal switch via hcsshim or direct HNS API call.
	return nil
}

func (d *Driver) DestroyBridge(ctx context.Context, cfg platform.NetworkConfig) error {
	// TODO: delete HNS network by name; no-op if not found.
	return nil
}

func (d *Driver) EnableNAT(ctx context.Context, cfg platform.NetworkConfig) error {
	// TODO: create HNS NAT policy for cfg.CIDR.
	return nil
}

func (d *Driver) DisableNAT(ctx context.Context, cfg platform.NetworkConfig) error {
	// TODO: remove HNS NAT policy.
	return nil
}

func (d *Driver) Reconcile(ctx context.Context, cfg platform.NetworkConfig) error {
	if err := d.CreateBridge(ctx, cfg); err != nil {
		return err
	}
	return d.EnableNAT(ctx, cfg)
}
