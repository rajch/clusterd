package network_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/rajch/clusterd/internal/platform"
	"github.com/rajch/clusterd/pkg/network"
	"github.com/rajch/clusterd/pkg/state"
)

// ── Mock store ────────────────────────────────────────────────────────────────

type mockStore struct {
	mu       sync.Mutex
	networks map[string]*state.NetworkRecord // keyed by ID
	subnets  map[string]string               // networkID → baseAddr
	leases   map[string][]state.LeaseRecord  // networkID → leases
	nextOctet int                            // subnet allocator counter
	// Inject errors for specific operations.
	allocErr  error
	createErr error
}

func newMockStore() *mockStore {
	return &mockStore{
		networks:  make(map[string]*state.NetworkRecord),
		subnets:   make(map[string]string),
		leases:    make(map[string][]state.LeaseRecord),
		nextOctet: 1,
	}
}

func (s *mockStore) CreateNetwork(_ context.Context, r state.NetworkRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.createErr != nil {
		return s.createErr
	}
	cp := r
	s.networks[r.ID] = &cp
	return nil
}

func (s *mockStore) GetNetwork(_ context.Context, id string) (*state.NetworkRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.networks[id]
	if !ok {
		return nil, nil
	}
	cp := *r
	return &cp, nil
}

func (s *mockStore) GetNetworkByClusterID(_ context.Context, clusterID string) (*state.NetworkRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.networks {
		if r.ClusterID == clusterID {
			cp := *r
			return &cp, nil
		}
	}
	return nil, nil
}

func (s *mockStore) ListNetworks(_ context.Context, f state.NetworkFilter) ([]state.NetworkRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []state.NetworkRecord
	for _, r := range s.networks {
		if f.ClusterID != "" && r.ClusterID != f.ClusterID {
			continue
		}
		if f.State != 0 && r.State != f.State {
			continue
		}
		if f.Platform != 0 && r.Platform != f.Platform {
			continue
		}
		out = append(out, *r)
	}
	return out, nil
}

func (s *mockStore) UpdateNetworkState(_ context.Context, id string, st int32, errMsg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.networks[id]
	if !ok {
		return fmt.Errorf("network %q not found", id)
	}
	r.State = st
	r.Error = errMsg
	return nil
}

func (s *mockStore) DeleteNetwork(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.networks, id)
	return nil
}

func (s *mockStore) AllocateSubnet(_ context.Context, networkID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.allocErr != nil {
		return "", s.allocErr
	}
	base := fmt.Sprintf("10.100.%d.0", s.nextOctet)
	s.nextOctet++
	s.subnets[networkID] = base
	return base, nil
}

func (s *mockStore) FreeSubnet(_ context.Context, networkID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.subnets, networkID)
	return nil
}

func (s *mockStore) UpsertLease(_ context.Context, l state.LeaseRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.leases[l.NetworkID] = append(s.leases[l.NetworkID], l)
	return nil
}

func (s *mockStore) ListLeases(_ context.Context, networkID string) ([]state.LeaseRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.leases[networkID], nil
}

func (s *mockStore) DeleteLeases(_ context.Context, networkID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.leases, networkID)
	return nil
}

func (s *mockStore) Close() error { return nil }

// ── Mock driver ───────────────────────────────────────────────────────────────

type mockDriver struct {
	mu           sync.Mutex
	bridges      map[string]bool // bridgeName → exists
	nats         map[string]bool // networkID → enabled
	reconcileErr error
	bridgeErr    error
	natErr       error
}

func newMockDriver() *mockDriver {
	return &mockDriver{
		bridges: make(map[string]bool),
		nats:    make(map[string]bool),
	}
}

func (d *mockDriver) BridgeName(networkID string) string {
	if len(networkID) > 11 {
		networkID = networkID[:11]
	}
	return fmt.Sprintf("cld-%s", networkID)
}

func (d *mockDriver) CreateBridge(_ context.Context, cfg platform.NetworkConfig) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.bridgeErr != nil {
		return d.bridgeErr
	}
	d.bridges[cfg.BridgeName] = true
	return nil
}

func (d *mockDriver) DestroyBridge(_ context.Context, cfg platform.NetworkConfig) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.bridges, cfg.BridgeName)
	return nil
}

func (d *mockDriver) EnableNAT(_ context.Context, cfg platform.NetworkConfig) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.natErr != nil {
		return d.natErr
	}
	d.nats[cfg.NetworkID] = true
	return nil
}

func (d *mockDriver) DisableNAT(_ context.Context, cfg platform.NetworkConfig) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.nats, cfg.NetworkID)
	return nil
}

func (d *mockDriver) Reconcile(ctx context.Context, cfg platform.NetworkConfig) error {
	if d.reconcileErr != nil {
		return d.reconcileErr
	}
	if err := d.CreateBridge(ctx, cfg); err != nil {
		return err
	}
	return d.EnableNAT(ctx, cfg)
}

// ── Tests ─────────────────────────────────────────────────────────────────────

func newManager(t *testing.T) (*network.Manager, *mockStore, *mockDriver) {
	t.Helper()
	store := newMockStore()
	driver := newMockDriver()
	return network.NewManager(store, driver), store, driver
}

func TestCreateNetwork_Basic(t *testing.T) {
	mgr, store, driver := newManager(t)
	ctx := context.Background()

	rec, err := mgr.CreateNetwork(ctx, network.CreateRequest{
		ClusterID: "test-cluster",
		Platform:  1, // Linux/KVM
	})
	if err != nil {
		t.Fatalf("CreateNetwork: %v", err)
	}

	if rec.ClusterID != "test-cluster" {
		t.Errorf("ClusterID = %q, want %q", rec.ClusterID, "test-cluster")
	}
	if rec.CIDR != "10.100.1.0/24" {
		t.Errorf("CIDR = %q, want %q", rec.CIDR, "10.100.1.0/24")
	}
	if rec.GatewayIP != "10.100.1.1" {
		t.Errorf("GatewayIP = %q, want %q", rec.GatewayIP, "10.100.1.1")
	}
	if rec.DHCPStart != "10.100.1.3" {
		t.Errorf("DHCPStart = %q, want %q", rec.DHCPStart, "10.100.1.3")
	}
	if rec.DHCPEnd != "10.100.1.22" {
		t.Errorf("DHCPEnd = %q, want %q", rec.DHCPEnd, "10.100.1.22")
	}
	if rec.State != state.NetworkStateActive {
		t.Errorf("State = %d, want Active (%d)", rec.State, state.NetworkStateActive)
	}
	if !driver.bridges[rec.BridgeName] {
		t.Errorf("bridge %q not created in driver", rec.BridgeName)
	}
	if !driver.nats[rec.ID] {
		t.Errorf("NAT not enabled for network %q", rec.ID)
	}
	_ = store // used implicitly via manager
}

func TestCreateNetwork_Idempotent(t *testing.T) {
	mgr, _, _ := newManager(t)
	ctx := context.Background()

	req := network.CreateRequest{ClusterID: "idem-cluster", Platform: 1}
	first, err := mgr.CreateNetwork(ctx, req)
	if err != nil {
		t.Fatalf("first CreateNetwork: %v", err)
	}
	second, err := mgr.CreateNetwork(ctx, req)
	if err != nil {
		t.Fatalf("second CreateNetwork: %v", err)
	}
	if first.ID != second.ID {
		t.Errorf("idempotency broken: got different IDs %q and %q", first.ID, second.ID)
	}
}

func TestCreateNetwork_DNSDomain_Generated(t *testing.T) {
	mgr, _, _ := newManager(t)
	ctx := context.Background()

	rec, err := mgr.CreateNetwork(ctx, network.CreateRequest{
		ClusterID: "My Cluster!",
		Platform:  1,
	})
	if err != nil {
		t.Fatalf("CreateNetwork: %v", err)
	}
	if !strings.HasSuffix(rec.DNSDomain, ".local") {
		t.Errorf("DNSDomain = %q, want *.local suffix", rec.DNSDomain)
	}
}

func TestCreateNetwork_DNSDomain_Explicit(t *testing.T) {
	mgr, _, _ := newManager(t)
	ctx := context.Background()

	rec, err := mgr.CreateNetwork(ctx, network.CreateRequest{
		ClusterID: "c1",
		Platform:  1,
		DNSDomain: "custom.example.com",
	})
	if err != nil {
		t.Fatalf("CreateNetwork: %v", err)
	}
	if rec.DNSDomain != "custom.example.com" {
		t.Errorf("DNSDomain = %q, want %q", rec.DNSDomain, "custom.example.com")
	}
}

func TestCreateNetwork_MissingClusterID(t *testing.T) {
	mgr, _, _ := newManager(t)
	_, err := mgr.CreateNetwork(context.Background(), network.CreateRequest{Platform: 1})
	if !errors.Is(err, network.ErrInvalidArgument) {
		t.Errorf("want ErrInvalidArgument, got %v", err)
	}
}

func TestCreateNetwork_MissingPlatform(t *testing.T) {
	mgr, _, _ := newManager(t)
	_, err := mgr.CreateNetwork(context.Background(), network.CreateRequest{ClusterID: "c1"})
	if !errors.Is(err, network.ErrInvalidArgument) {
		t.Errorf("want ErrInvalidArgument, got %v", err)
	}
}

func TestCreateNetwork_SubnetExhausted(t *testing.T) {
	mgr, store, _ := newManager(t)
	store.allocErr = errors.New("subnet pool exhausted")
	_, err := mgr.CreateNetwork(context.Background(), network.CreateRequest{
		ClusterID: "c1", Platform: 1,
	})
	if err == nil {
		t.Fatal("want error, got nil")
	}
}

func TestCreateNetwork_SubnetSequential(t *testing.T) {
	mgr, _, _ := newManager(t)
	ctx := context.Background()

	r1, _ := mgr.CreateNetwork(ctx, network.CreateRequest{ClusterID: "c1", Platform: 1})
	r2, _ := mgr.CreateNetwork(ctx, network.CreateRequest{ClusterID: "c2", Platform: 1})

	if r1.CIDR == r2.CIDR {
		t.Errorf("two clusters got the same CIDR: %s", r1.CIDR)
	}
}

func TestStopAndStartNetwork(t *testing.T) {
	mgr, _, driver := newManager(t)
	ctx := context.Background()

	rec, _ := mgr.CreateNetwork(ctx, network.CreateRequest{ClusterID: "c1", Platform: 1})

	stopped, err := mgr.StopNetwork(ctx, rec.ID)
	if err != nil {
		t.Fatalf("StopNetwork: %v", err)
	}
	if stopped.State != state.NetworkStateStopped {
		t.Errorf("after stop: State = %d, want Stopped", stopped.State)
	}
	if driver.bridges[rec.BridgeName] {
		t.Error("bridge should be gone after stop")
	}

	started, err := mgr.StartNetwork(ctx, rec.ID)
	if err != nil {
		t.Fatalf("StartNetwork: %v", err)
	}
	if started.State != state.NetworkStateActive {
		t.Errorf("after start: State = %d, want Active", started.State)
	}
	if !driver.bridges[rec.BridgeName] {
		t.Error("bridge should exist after start")
	}
}

func TestDeleteNetwork(t *testing.T) {
	mgr, store, _ := newManager(t)
	ctx := context.Background()

	rec, _ := mgr.CreateNetwork(ctx, network.CreateRequest{ClusterID: "c1", Platform: 1})

	if err := mgr.DeleteNetwork(ctx, rec.ID, false); err != nil {
		t.Fatalf("DeleteNetwork: %v", err)
	}
	got, _ := store.GetNetwork(ctx, rec.ID)
	if got != nil {
		t.Error("network should be gone from store after delete")
	}
	if _, exists := store.subnets[rec.ID]; exists {
		t.Error("subnet should be freed after delete")
	}
}

func TestGetNetwork_NotFound(t *testing.T) {
	mgr, _, _ := newManager(t)
	_, err := mgr.GetNetwork(context.Background(), "nonexistent")
	if !errors.Is(err, network.ErrNotFound) {
		t.Errorf("want ErrNotFound, got %v", err)
	}
}

func TestReconcileAll(t *testing.T) {
	mgr, _, driver := newManager(t)
	ctx := context.Background()

	// Create two networks and then simulate a daemon restart by wiping driver state.
	r1, _ := mgr.CreateNetwork(ctx, network.CreateRequest{ClusterID: "c1", Platform: 1})
	r2, _ := mgr.CreateNetwork(ctx, network.CreateRequest{ClusterID: "c2", Platform: 1})

	driver.bridges = make(map[string]bool) // simulate OS state lost on reboot
	driver.nats = make(map[string]bool)

	if err := mgr.ReconcileAll(ctx); err != nil {
		t.Fatalf("ReconcileAll: %v", err)
	}

	if !driver.bridges[r1.BridgeName] {
		t.Errorf("bridge for %s not restored after reconcile", r1.ID)
	}
	if !driver.bridges[r2.BridgeName] {
		t.Errorf("bridge for %s not restored after reconcile", r2.ID)
	}
}

func TestReconcileAll_PartialFailure(t *testing.T) {
	mgr, store, driver := newManager(t)
	ctx := context.Background()

	r1, _ := mgr.CreateNetwork(ctx, network.CreateRequest{ClusterID: "c1", Platform: 1})
	r2, _ := mgr.CreateNetwork(ctx, network.CreateRequest{ClusterID: "c2", Platform: 1})

	driver.bridges = make(map[string]bool)
	driver.nats = make(map[string]bool)
	driver.reconcileErr = errors.New("simulated driver failure")

	err := mgr.ReconcileAll(ctx)
	if err == nil {
		t.Fatal("want error from ReconcileAll, got nil")
	}

	// Both networks should be in ERROR state.
	for _, id := range []string{r1.ID, r2.ID} {
		rec, _ := store.GetNetwork(ctx, id)
		if rec.State != state.NetworkStateError {
			t.Errorf("network %s: want ERROR state after reconcile failure, got %d", id, rec.State)
		}
	}
}
