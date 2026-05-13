// Package platform defines the interface that each OS/hypervisor network
// driver must implement.
//
// A driver is responsible for OS-level network plumbing only:
//   - creating and destroying a virtual bridge or switch per cluster
//   - applying and removing NAT rules so VMs reach the host's upstream network
//
// DHCP and DNS are handled by the daemon itself and are not driver concerns.
package platform

import "context"

// NetworkConfig is the input a driver needs to set up a cluster network.
// All values are populated by the daemon from its state store before calling
// any driver method.
type NetworkConfig struct {
	// NetworkID is the stable, daemon-generated network identifier.
	NetworkID string

	// CIDR is the cluster subnet, e.g. "10.100.1.0/24".
	CIDR string

	// GatewayIP is the host-side bridge IP, always the .1 address.
	GatewayIP string

	// BridgeName is the OS-level name to use for the bridge or switch.
	// Daemon generates this deterministically from NetworkID.
	// e.g. "cld-br0" on Linux, a GUID-derived name on Windows.
	BridgeName string
}

// NetworkDriver is implemented once per supported platform (Linux, Windows).
// All methods must be idempotent: calling them on already-existing state
// must succeed without error.
type NetworkDriver interface {
	// CreateBridge creates the virtual bridge or internal switch for the
	// cluster and assigns GatewayIP to it. The bridge must be brought up
	// and ready to accept VM attachments before returning.
	CreateBridge(ctx context.Context, cfg NetworkConfig) error

	// DestroyBridge removes the bridge and any associated host-side
	// interfaces. Called by DeleteNetwork. Must succeed even if the bridge
	// does not exist (idempotent teardown).
	DestroyBridge(ctx context.Context, cfg NetworkConfig) error

	// EnableNAT installs masquerade/NAT rules so traffic from the cluster
	// subnet is forwarded to the host's default upstream interface.
	EnableNAT(ctx context.Context, cfg NetworkConfig) error

	// DisableNAT removes the NAT rules installed by EnableNAT.
	DisableNAT(ctx context.Context, cfg NetworkConfig) error

	// Reconcile re-applies the full network configuration from cfg.
	// Called for every known network on daemon start.
	// Implementations should call CreateBridge + EnableNAT internally,
	// relying on their idempotency.
	Reconcile(ctx context.Context, cfg NetworkConfig) error

	// BridgeName returns the OS-level name the driver will use for the
	// bridge, given a network ID. Allows the daemon to populate
	// NetworkConfig.BridgeName before persisting state.
	BridgeName(networkID string) string
}
