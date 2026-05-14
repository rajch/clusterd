// Package network provides cluster network management.
// The Manager type contains all business logic and depends only on interfaces,
// making it fully testable without OS or gRPC dependencies.
package network

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/google/uuid"

	"github.com/rajch/clusterd/internal/platform"
	"github.com/rajch/clusterd/pkg/dhcp"
	"github.com/rajch/clusterd/pkg/state"
)

// ── Errors ────────────────────────────────────────────────────────────────────

var (
	ErrNotFound        = errors.New("network not found")
	ErrAlreadyExists   = errors.New("network already exists for cluster")
	ErrInvalidArgument = errors.New("invalid argument")
)

// ── Request / Result types ────────────────────────────────────────────────────

// CreateRequest contains the caller-supplied parameters for CreateNetwork.
type CreateRequest struct {
	ClusterID string // required
	Platform  int32  // required; matches state/proto Platform enum
	DNSDomain string // optional; generated from ClusterID if empty
}

// NetworkFilter is re-exported from state for callers that don't import state directly.
type NetworkFilter = state.NetworkFilter

// ── Manager ───────────────────────────────────────────────────────────────────

// Manager orchestrates network lifecycle: creation, start, stop, deletion,
// and startup reconciliation. It has no knowledge of gRPC or proto types.
type Manager struct {
	store  state.Store
	driver platform.NetworkDriver

	// dhcpMu guards dhcpServers.
	dhcpMu      sync.Mutex
	dhcpServers map[string]*dhcp.Server // network ID → running DHCP server
}

// NewManager returns a Manager wired to the given store and platform driver.
func NewManager(store state.Store, driver platform.NetworkDriver) *Manager {
	return &Manager{
		store:       store,
		driver:      driver,
		dhcpServers: make(map[string]*dhcp.Server),
	}
}

// CreateNetwork creates a new isolated network for the given cluster.
// Idempotent: returns the existing network if one already exists for ClusterID.
func (m *Manager) CreateNetwork(ctx context.Context, req CreateRequest) (*state.NetworkRecord, error) {
	if req.ClusterID == "" {
		return nil, fmt.Errorf("%w: cluster_id is required", ErrInvalidArgument)
	}
	if req.Platform == 0 {
		return nil, fmt.Errorf("%w: platform is required", ErrInvalidArgument)
	}

	// Idempotency check.
	existing, err := m.store.GetNetworkByClusterID(ctx, req.ClusterID)
	if err != nil {
		return nil, fmt.Errorf("lookup cluster network: %w", err)
	}
	if existing != nil {
		return existing, nil
	}

	id := uuid.NewString()

	baseAddr, err := m.store.AllocateSubnet(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("allocate subnet: %w", err)
	}

	prefix := baseAddr[:len(baseAddr)-1] // "10.100.3." from "10.100.3.0"
	rec := state.NetworkRecord{
		ID:         id,
		ClusterID:  req.ClusterID,
		CIDR:       prefix + "0/24",
		GatewayIP:  prefix + "1",
		DHCPStart:  prefix + "3",
		DHCPEnd:    prefix + "22",
		DNSIP:      prefix + "1",
		DNSDomain:  dnsDomain(req),
		BridgeName: m.driver.BridgeName(id),
		Platform:   req.Platform,
		State:      state.NetworkStateStopped,
	}

	if err := m.store.CreateNetwork(ctx, rec); err != nil {
		_ = m.store.FreeSubnet(ctx, id)
		return nil, fmt.Errorf("persist network: %w", err)
	}

	if err := m.startNetwork(ctx, &rec); err != nil {
		slog.Warn("network created but failed to start", "id", id, "err", err)
	}

	return m.store.GetNetwork(ctx, id)
}

// StartNetwork brings up OS-level resources for a stopped or errored network.
func (m *Manager) StartNetwork(ctx context.Context, id string) (*state.NetworkRecord, error) {
	rec, err := m.getRecord(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := m.startNetwork(ctx, rec); err != nil {
		return nil, err
	}
	return m.store.GetNetwork(ctx, id)
}

// StopNetwork tears down OS-level resources while preserving persisted state.
// DHCP leases are intentionally preserved so VMs receive the same IP on restart.
func (m *Manager) StopNetwork(ctx context.Context, id string) (*state.NetworkRecord, error) {
	rec, err := m.getRecord(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := m.stopNetwork(ctx, rec); err != nil {
		return nil, err
	}
	return m.store.GetNetwork(ctx, id)
}

// DeleteNetwork stops and permanently removes a network.
// DHCP leases are removed via ON DELETE CASCADE in the store schema.
func (m *Manager) DeleteNetwork(ctx context.Context, id string, force bool) error {
	rec, err := m.getRecord(ctx, id)
	if err != nil {
		return err
	}
	if force || rec.State == state.NetworkStateActive {
		_ = m.stopNetwork(ctx, rec) // best-effort; proceed regardless
	}
	if err := m.store.DeleteNetwork(ctx, id); err != nil {
		return fmt.Errorf("delete network: %w", err)
	}
	if err := m.store.FreeSubnet(ctx, id); err != nil {
		slog.Warn("failed to free subnet", "network_id", id, "err", err)
	}
	return nil
}

// GetNetwork returns the current record for a network by ID.
func (m *Manager) GetNetwork(ctx context.Context, id string) (*state.NetworkRecord, error) {
	return m.getRecord(ctx, id)
}

// ListNetworks returns all networks matching the filter.
func (m *Manager) ListNetworks(ctx context.Context, f NetworkFilter) ([]state.NetworkRecord, error) {
	return m.store.ListNetworks(ctx, f)
}

// ListLeases returns active DHCP leases for a network.
func (m *Manager) ListLeases(ctx context.Context, networkID string) ([]state.LeaseRecord, error) {
	return m.store.ListLeases(ctx, networkID)
}

// ReconcileAll re-applies OS state for all known networks.
// Intended to be called once on daemon startup.
// All networks are attempted; first error is returned but processing continues.
func (m *Manager) ReconcileAll(ctx context.Context) error {
	records, err := m.store.ListNetworks(ctx, NetworkFilter{})
	if err != nil {
		return fmt.Errorf("list networks for reconcile: %w", err)
	}
	var firstErr error
	for i := range records {
		rec := &records[i]
		if err := m.driver.Reconcile(ctx, toPlatformConfig(rec)); err != nil {
			slog.Error("reconcile failed", "network_id", rec.ID, "err", err)
			_ = m.store.UpdateNetworkState(ctx, rec.ID, state.NetworkStateError, err.Error())
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if err := m.startDHCP(ctx, rec); err != nil {
			slog.Error("dhcp start failed on reconcile", "network_id", rec.ID, "err", err)
			_ = m.store.UpdateNetworkState(ctx, rec.ID, state.NetworkStateError, err.Error())
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		_ = m.store.UpdateNetworkState(ctx, rec.ID, state.NetworkStateActive, "")
		slog.Info("network reconciled", "network_id", rec.ID, "cluster_id", rec.ClusterID)
	}
	return firstErr
}

// ── Internal helpers ──────────────────────────────────────────────────────────

func (m *Manager) startNetwork(ctx context.Context, rec *state.NetworkRecord) error {
	if err := m.driver.Reconcile(ctx, toPlatformConfig(rec)); err != nil {
		_ = m.store.UpdateNetworkState(ctx, rec.ID, state.NetworkStateError, err.Error())
		return fmt.Errorf("start network %s: %w", rec.ID, err)
	}
	if err := m.startDHCP(ctx, rec); err != nil {
		_ = m.store.UpdateNetworkState(ctx, rec.ID, state.NetworkStateError, err.Error())
		return fmt.Errorf("start dhcp for network %s: %w", rec.ID, err)
	}
	return m.store.UpdateNetworkState(ctx, rec.ID, state.NetworkStateActive, "")
}

func (m *Manager) stopNetwork(ctx context.Context, rec *state.NetworkRecord) error {
	// Stop DHCP server first (no more leases handed out).
	m.stopDHCP(rec.ID)

	cfg := toPlatformConfig(rec)
	if err := m.driver.DisableNAT(ctx, cfg); err != nil {
		slog.Warn("disable NAT failed", "network_id", rec.ID, "err", err)
	}
	if err := m.driver.DestroyBridge(ctx, cfg); err != nil {
		_ = m.store.UpdateNetworkState(ctx, rec.ID, state.NetworkStateError, err.Error())
		return fmt.Errorf("stop network %s: %w", rec.ID, err)
	}
	// Leases are intentionally NOT deleted here — they persist across
	// stop/start cycles so VMs always receive the same IP for their MAC.
	return m.store.UpdateNetworkState(ctx, rec.ID, state.NetworkStateStopped, "")
}

// startDHCP creates and starts a DHCP server for rec. If one is already
// running for this network (e.g. double-reconcile), it is stopped first.
func (m *Manager) startDHCP(ctx context.Context, rec *state.NetworkRecord) error {
	m.stopDHCP(rec.ID) // stop any previous instance

	srv, err := dhcp.New(dhcp.Config{
		NetworkID: rec.ID,
		IfaceName: rec.BridgeName,
		Subnet:    rec.CIDR,
		GatewayIP: rec.GatewayIP,
		DHCPStart: rec.DHCPStart,
		DHCPEnd:   rec.DHCPEnd,
		DNSDomain: rec.DNSDomain,
	}, m.store)
	if err != nil {
		return err
	}
	if err := srv.Start(ctx); err != nil {
		return err
	}

	m.dhcpMu.Lock()
	m.dhcpServers[rec.ID] = srv
	m.dhcpMu.Unlock()
	return nil
}

// stopDHCP stops and removes the DHCP server for networkID. No-op if none running.
func (m *Manager) stopDHCP(networkID string) {
	m.dhcpMu.Lock()
	srv, ok := m.dhcpServers[networkID]
	if ok {
		delete(m.dhcpServers, networkID)
	}
	m.dhcpMu.Unlock()

	if ok {
		srv.Stop()
	}
}

func (m *Manager) getRecord(ctx context.Context, id string) (*state.NetworkRecord, error) {
	rec, err := m.store.GetNetwork(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("lookup network: %w", err)
	}
	if rec == nil {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	return rec, nil
}

func toPlatformConfig(r *state.NetworkRecord) platform.NetworkConfig {
	return platform.NetworkConfig{
		NetworkID:  r.ID,
		CIDR:       r.CIDR,
		GatewayIP:  r.GatewayIP,
		BridgeName: r.BridgeName,
	}
}

func dnsDomain(req CreateRequest) string {
	if req.DNSDomain != "" {
		return req.DNSDomain
	}
	return sanitizeDomain(req.ClusterID) + ".local"
}

func sanitizeDomain(s string) string {
	out := make([]byte, 0, len(s))
	for _, c := range []byte(s) {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-':
			out = append(out, c)
		case c >= 'A' && c <= 'Z':
			out = append(out, c+32)
		default:
			out = append(out, '-')
		}
	}
	return string(out)
}
