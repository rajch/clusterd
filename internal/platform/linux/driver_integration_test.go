//go:build integration

package linux_test

// Integration tests for the Linux network driver.
//
// Requirements:
//   - Must run as root (or with CAP_NET_ADMIN + CAP_NET_RAW).
//   - Requires a Linux kernel with bridge and nftables support.
//   - Run with: go test -tags integration ./internal/platform/linux/
//
// Each test is self-contained: it creates any OS resources it needs and
// removes them in a t.Cleanup, so failures in one test do not pollute others.
// Cleanup runs even if the test panics.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"testing"

	"github.com/google/nftables"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/rajch/clusterd/internal/platform"
	linuxdriver "github.com/rajch/clusterd/internal/platform/linux"
)

// ── Helpers ───────────────────────────────────────────────────────────────────

func requireRoot(t *testing.T) {
	t.Helper()
	if os.Getuid() != 0 {
		t.Skip("integration test requires root; skipping")
	}
}

// testConfig returns a NetworkConfig using a unique name and a non-overlapping
// /24 from the test range 10.200.x.0 (distinct from the production 10.100.x.0
// pool so tests never collide with real clusterd state).
func testConfig(t *testing.T, octet int) platform.NetworkConfig {
	t.Helper()
	d := linuxdriver.New()
	// Use a short, deterministic network ID so bridge name fits in 15 chars.
	networkID := fmt.Sprintf("t%02d", octet)
	cidr := fmt.Sprintf("10.200.%d.0/24", octet)
	gw := fmt.Sprintf("10.200.%d.1", octet)
	return platform.NetworkConfig{
		NetworkID:  networkID,
		CIDR:       cidr,
		GatewayIP:  gw,
		BridgeName: d.BridgeName(networkID),
	}
}

// cleanupBridge forcibly removes a bridge by name; ignores errors (best-effort
// cleanup). Called from t.Cleanup so the test environment stays tidy.
func cleanupBridge(name string) {
	link, err := netlink.LinkByName(name)
	if err != nil {
		return // already gone
	}
	_ = netlink.LinkDel(link)
}

// cleanupNAT removes all rules tagged with networkID from the clusterd table.
func cleanupNAT(networkID string) {
	conn := &nftables.Conn{}
	table := &nftables.Table{Name: "clusterd", Family: nftables.TableFamilyIPv4}
	chain := &nftables.Chain{Name: "postrouting", Table: table}
	rules, err := conn.GetRules(table, chain)
	if err != nil {
		return
	}
	for _, r := range rules {
		if string(r.UserData) == networkID {
			_ = conn.DelRule(r)
		}
	}
	_ = conn.Flush()
}

// bridgeExists reports whether a network interface with the given name exists.
func bridgeExists(name string) bool {
	_, err := netlink.LinkByName(name)
	return err == nil
}

// bridgeHasIP reports whether the interface has the given IP (in any prefix).
func bridgeHasIP(name, ip string) bool {
	link, err := netlink.LinkByName(name)
	if err != nil {
		return false
	}
	addrs, err := netlink.AddrList(link, netlink.FAMILY_V4)
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if a.IP.String() == ip {
			return true
		}
	}
	return false
}

// bridgeIsUp reports whether the interface flags include net.FlagUp.
func bridgeIsUp(name string) bool {
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return false
	}
	return iface.Flags&net.FlagUp != 0
}

// natRulesForID returns the number of nftables rules tagged with networkID.
func natRulesForID(networkID string) int {
	conn := &nftables.Conn{}
	table := &nftables.Table{Name: "clusterd", Family: nftables.TableFamilyIPv4}
	chain := &nftables.Chain{Name: "postrouting", Table: table}
	rules, err := conn.GetRules(table, chain)
	if err != nil {
		return 0
	}
	count := 0
	for _, r := range rules {
		if string(r.UserData) == networkID {
			count++
		}
	}
	return count
}

// ── Tests ─────────────────────────────────────────────────────────────────────

func TestCreateBridge(t *testing.T) {
	requireRoot(t)
	d := linuxdriver.New()
	ctx := context.Background()
	cfg := testConfig(t, 1)

	t.Cleanup(func() { cleanupBridge(cfg.BridgeName) })

	if err := d.CreateBridge(ctx, cfg); err != nil {
		t.Fatalf("CreateBridge: %v", err)
	}
	if !bridgeExists(cfg.BridgeName) {
		t.Errorf("bridge %s does not exist after CreateBridge", cfg.BridgeName)
	}
	if !bridgeHasIP(cfg.BridgeName, cfg.GatewayIP) {
		t.Errorf("bridge %s does not have IP %s", cfg.BridgeName, cfg.GatewayIP)
	}
	if !bridgeIsUp(cfg.BridgeName) {
		t.Errorf("bridge %s is not UP after CreateBridge", cfg.BridgeName)
	}
}

func TestCreateBridge_Idempotent(t *testing.T) {
	requireRoot(t)
	d := linuxdriver.New()
	ctx := context.Background()
	cfg := testConfig(t, 2)

	t.Cleanup(func() { cleanupBridge(cfg.BridgeName) })

	if err := d.CreateBridge(ctx, cfg); err != nil {
		t.Fatalf("first CreateBridge: %v", err)
	}
	if err := d.CreateBridge(ctx, cfg); err != nil {
		t.Fatalf("second CreateBridge (idempotent): %v", err)
	}
	// IP should still be assigned exactly once (kernel deduplicates).
	link, _ := netlink.LinkByName(cfg.BridgeName)
	addrs, _ := netlink.AddrList(link, netlink.FAMILY_V4)
	count := 0
	for _, a := range addrs {
		if a.IP.String() == cfg.GatewayIP {
			count++
		}
	}
	if count != 1 {
		t.Errorf("expected gateway IP assigned exactly once, found %d times", count)
	}
}

func TestDestroyBridge(t *testing.T) {
	requireRoot(t)
	d := linuxdriver.New()
	ctx := context.Background()
	cfg := testConfig(t, 3)

	t.Cleanup(func() { cleanupBridge(cfg.BridgeName) })

	if err := d.CreateBridge(ctx, cfg); err != nil {
		t.Fatalf("CreateBridge: %v", err)
	}
	if err := d.DestroyBridge(ctx, cfg); err != nil {
		t.Fatalf("DestroyBridge: %v", err)
	}
	if bridgeExists(cfg.BridgeName) {
		t.Errorf("bridge %s still exists after DestroyBridge", cfg.BridgeName)
	}
}

func TestDestroyBridge_NotExist(t *testing.T) {
	requireRoot(t)
	d := linuxdriver.New()
	ctx := context.Background()
	cfg := testConfig(t, 4)
	// Do not create the bridge; DestroyBridge must be a no-op.
	if err := d.DestroyBridge(ctx, cfg); err != nil {
		t.Fatalf("DestroyBridge on non-existent bridge: %v", err)
	}
}

func TestEnableNAT(t *testing.T) {
	requireRoot(t)
	d := linuxdriver.New()
	ctx := context.Background()
	cfg := testConfig(t, 5)

	t.Cleanup(func() { cleanupNAT(cfg.NetworkID) })

	if err := d.EnableNAT(ctx, cfg); err != nil {
		t.Fatalf("EnableNAT: %v", err)
	}
	if n := natRulesForID(cfg.NetworkID); n != 1 {
		t.Errorf("expected 1 NAT rule for %s, found %d", cfg.NetworkID, n)
	}
}

func TestEnableNAT_Idempotent(t *testing.T) {
	requireRoot(t)
	d := linuxdriver.New()
	ctx := context.Background()
	cfg := testConfig(t, 6)

	t.Cleanup(func() { cleanupNAT(cfg.NetworkID) })

	if err := d.EnableNAT(ctx, cfg); err != nil {
		t.Fatalf("first EnableNAT: %v", err)
	}
	if err := d.EnableNAT(ctx, cfg); err != nil {
		t.Fatalf("second EnableNAT: %v", err)
	}
	// Must not accumulate duplicate rules.
	if n := natRulesForID(cfg.NetworkID); n != 1 {
		t.Errorf("expected 1 NAT rule after two EnableNAT calls, found %d", n)
	}
}

func TestDisableNAT(t *testing.T) {
	requireRoot(t)
	d := linuxdriver.New()
	ctx := context.Background()
	cfg := testConfig(t, 7)

	t.Cleanup(func() { cleanupNAT(cfg.NetworkID) })

	if err := d.EnableNAT(ctx, cfg); err != nil {
		t.Fatalf("EnableNAT: %v", err)
	}
	if err := d.DisableNAT(ctx, cfg); err != nil {
		t.Fatalf("DisableNAT: %v", err)
	}
	if n := natRulesForID(cfg.NetworkID); n != 0 {
		t.Errorf("expected 0 NAT rules after DisableNAT, found %d", n)
	}
}

func TestDisableNAT_NotExist(t *testing.T) {
	requireRoot(t)
	d := linuxdriver.New()
	ctx := context.Background()
	cfg := testConfig(t, 8)
	// No EnableNAT call; DisableNAT must be a no-op.
	if err := d.DisableNAT(ctx, cfg); err != nil {
		t.Fatalf("DisableNAT on non-existent rule: %v", err)
	}
}

func TestReconcile(t *testing.T) {
	requireRoot(t)
	d := linuxdriver.New()
	ctx := context.Background()
	cfg := testConfig(t, 9)

	t.Cleanup(func() {
		cleanupBridge(cfg.BridgeName)
		cleanupNAT(cfg.NetworkID)
	})

	if err := d.Reconcile(ctx, cfg); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !bridgeExists(cfg.BridgeName) {
		t.Errorf("bridge %s does not exist after Reconcile", cfg.BridgeName)
	}
	if !bridgeHasIP(cfg.BridgeName, cfg.GatewayIP) {
		t.Errorf("bridge %s missing gateway IP after Reconcile", cfg.BridgeName)
	}
	if n := natRulesForID(cfg.NetworkID); n != 1 {
		t.Errorf("expected 1 NAT rule after Reconcile, found %d", n)
	}
}

func TestReconcile_Idempotent(t *testing.T) {
	requireRoot(t)
	d := linuxdriver.New()
	ctx := context.Background()
	cfg := testConfig(t, 10)

	t.Cleanup(func() {
		cleanupBridge(cfg.BridgeName)
		cleanupNAT(cfg.NetworkID)
	})

	if err := d.Reconcile(ctx, cfg); err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}
	if err := d.Reconcile(ctx, cfg); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if n := natRulesForID(cfg.NetworkID); n != 1 {
		t.Errorf("expected 1 NAT rule after two Reconcile calls, found %d", n)
	}
}

func TestMultipleNetworks(t *testing.T) {
	requireRoot(t)
	d := linuxdriver.New()
	ctx := context.Background()
	cfg1 := testConfig(t, 11)
	cfg2 := testConfig(t, 12)

	t.Cleanup(func() {
		cleanupBridge(cfg1.BridgeName)
		cleanupNAT(cfg1.NetworkID)
		cleanupBridge(cfg2.BridgeName)
		cleanupNAT(cfg2.NetworkID)
	})

	if err := d.Reconcile(ctx, cfg1); err != nil {
		t.Fatalf("Reconcile cfg1: %v", err)
	}
	if err := d.Reconcile(ctx, cfg2); err != nil {
		t.Fatalf("Reconcile cfg2: %v", err)
	}

	// Both bridges exist.
	if !bridgeExists(cfg1.BridgeName) {
		t.Errorf("bridge %s missing", cfg1.BridgeName)
	}
	if !bridgeExists(cfg2.BridgeName) {
		t.Errorf("bridge %s missing", cfg2.BridgeName)
	}

	// Both have their own NAT rule.
	if n := natRulesForID(cfg1.NetworkID); n != 1 {
		t.Errorf("cfg1: expected 1 NAT rule, found %d", n)
	}
	if n := natRulesForID(cfg2.NetworkID); n != 1 {
		t.Errorf("cfg2: expected 1 NAT rule, found %d", n)
	}

	// DisableNAT for cfg1 must not affect cfg2.
	if err := d.DisableNAT(ctx, cfg1); err != nil {
		t.Fatalf("DisableNAT cfg1: %v", err)
	}
	if n := natRulesForID(cfg1.NetworkID); n != 0 {
		t.Errorf("cfg1: expected 0 NAT rules after disable, found %d", n)
	}
	if n := natRulesForID(cfg2.NetworkID); n != 1 {
		t.Errorf("cfg2: NAT rule removed when only cfg1 was disabled — isolation broken")
	}

	// DestroyBridge for cfg1 must not affect cfg2.
	if err := d.DestroyBridge(ctx, cfg1); err != nil {
		t.Fatalf("DestroyBridge cfg1: %v", err)
	}
	if bridgeExists(cfg1.BridgeName) {
		t.Errorf("bridge %s still exists after destroy", cfg1.BridgeName)
	}
	if !bridgeExists(cfg2.BridgeName) {
		t.Errorf("bridge %s was removed when only cfg1 was destroyed — isolation broken", cfg2.BridgeName)
	}
}

// TestBridgeName verifies the name stays within the 15-char Linux interface limit.
func TestBridgeName(t *testing.T) {
	d := linuxdriver.New()
	// Does not require root; purely a string operation.
	tests := []struct {
		id      string
		wantLen int // max
	}{
		{"short", 15},
		{"exactly-eleven", 15},
		{"this-is-a-very-long-network-id-that-exceeds-limit", 15},
	}
	for _, tc := range tests {
		name := d.BridgeName(tc.id)
		if len(name) > tc.wantLen {
			t.Errorf("BridgeName(%q) = %q (%d chars), exceeds %d", tc.id, name, len(name), tc.wantLen)
		}
	}
}

// TestIPForwardingEnabled checks that CreateBridge enables IPv4 forwarding.
func TestIPForwardingEnabled(t *testing.T) {
	requireRoot(t)
	d := linuxdriver.New()
	ctx := context.Background()
	cfg := testConfig(t, 13)

	t.Cleanup(func() { cleanupBridge(cfg.BridgeName) })

	if err := d.CreateBridge(ctx, cfg); err != nil {
		t.Fatalf("CreateBridge: %v", err)
	}

	data, err := os.ReadFile("/proc/sys/net/ipv4/ip_forward")
	if err != nil {
		t.Fatalf("read ip_forward: %v", err)
	}
	if len(data) == 0 || data[0] != '1' {
		t.Errorf("ip_forward = %q, want '1'", data)
	}
}

// TestDestroyBridge_ErrHandling verifies that ENODEV from the kernel (bridge
// deleted externally between our lookup and delete) is treated as success.
// We simulate this by deleting the bridge manually between calls.
func TestDestroyBridge_RaceIdempotent(t *testing.T) {
	requireRoot(t)
	d := linuxdriver.New()
	ctx := context.Background()
	cfg := testConfig(t, 14)

	t.Cleanup(func() { cleanupBridge(cfg.BridgeName) })

	if err := d.CreateBridge(ctx, cfg); err != nil {
		t.Fatalf("CreateBridge: %v", err)
	}

	// Delete via netlink directly (simulates external removal).
	link, err := netlink.LinkByName(cfg.BridgeName)
	if err != nil {
		t.Fatalf("lookup bridge for manual delete: %v", err)
	}
	if err := netlink.LinkDel(link); err != nil && !errors.Is(err, unix.ENODEV) {
		t.Fatalf("manual bridge delete: %v", err)
	}

	// DestroyBridge on an already-gone bridge must succeed.
	if err := d.DestroyBridge(ctx, cfg); err != nil {
		t.Fatalf("DestroyBridge after external removal: %v", err)
	}
}
