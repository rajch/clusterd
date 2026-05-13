// Package state manages persistent cluster/network state in SQLite (WAL mode).
// A single Store instance is safe for concurrent use; SQLite serialises writes.
package state

import "context"

// NetworkState constants mirror the proto NetworkState enum values.
// Defined here so non-gRPC code (managers, tests) need not import proto packages.
const (
	NetworkStateUnspecified int32 = 0
	NetworkStateActive      int32 = 1
	NetworkStateStopped     int32 = 2
	NetworkStateError       int32 = 3
)

// NetworkRecord mirrors the networks table. Field names match the proto
// Network message for easy mapping.
type NetworkRecord struct {
	ID         string
	ClusterID  string
	CIDR       string
	GatewayIP  string
	DHCPStart  string
	DHCPEnd    string
	DNSIP      string
	DNSDomain  string
	BridgeName string
	Platform   int32 // proto Platform enum value
	State      int32 // proto NetworkState enum value
	Error      string
	CreatedAt  string
	UpdatedAt  string
}

// LeaseRecord mirrors the dhcp_leases table.
type LeaseRecord struct {
	NetworkID  string
	MACAddress string
	IPAddress  string
	Hostname   string
	ExpiresAt  string
}

// Store is the interface the daemon uses to read and write state.
// The SQLite implementation lives in sqlite.go.
type Store interface {
	// Network operations
	CreateNetwork(ctx context.Context, r NetworkRecord) error
	GetNetwork(ctx context.Context, id string) (*NetworkRecord, error)
	GetNetworkByClusterID(ctx context.Context, clusterID string) (*NetworkRecord, error)
	ListNetworks(ctx context.Context, filter NetworkFilter) ([]NetworkRecord, error)
	UpdateNetworkState(ctx context.Context, id string, state int32, errMsg string) error
	DeleteNetwork(ctx context.Context, id string) error

	// Subnet allocator
	AllocateSubnet(ctx context.Context, networkID string) (baseAddr string, err error)
	FreeSubnet(ctx context.Context, networkID string) error

	// DHCP leases
	UpsertLease(ctx context.Context, l LeaseRecord) error
	ListLeases(ctx context.Context, networkID string) ([]LeaseRecord, error)
	DeleteLeases(ctx context.Context, networkID string) error

	Close() error
}

// NetworkFilter is used by ListNetworks; zero values mean "no filter".
type NetworkFilter struct {
	ClusterID string
	State     int32
	Platform  int32
}
