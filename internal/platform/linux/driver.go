//go:build linux

// Package linux implements platform.NetworkDriver using:
//   - github.com/vishvananda/netlink for bridge management
//   - github.com/google/nftables for NAT (masquerade) rules
package linux

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/rajch/clusterd/internal/platform"
)

const (
	// nftTableName is the single nftables table clusterd owns.
	nftTableName = "clusterd"
	// nftChainName is the postrouting chain for masquerade rules.
	nftChainName = "postrouting"
)

// Driver implements platform.NetworkDriver for Linux.
type Driver struct{}

var _ platform.NetworkDriver = (*Driver)(nil)

func New() *Driver { return &Driver{} }

// BridgeName returns a stable ≤15-char Linux interface name.
func (d *Driver) BridgeName(networkID string) string {
	if len(networkID) > 11 {
		networkID = networkID[:11]
	}
	return fmt.Sprintf("cld-%s", networkID)
}

// CreateBridge creates a Linux bridge, assigns the gateway IP, and brings it up.
// Idempotent: succeeds if the bridge already exists with the correct config.
func (d *Driver) CreateBridge(ctx context.Context, cfg platform.NetworkConfig) error {
	la := netlink.NewLinkAttrs()
	la.Name = cfg.BridgeName

	br := &netlink.Bridge{LinkAttrs: la}
	if err := netlink.LinkAdd(br); err != nil {
		if !errors.Is(err, unix.EEXIST) {
			return fmt.Errorf("add bridge %s: %w", cfg.BridgeName, err)
		}
		// Bridge exists; re-fetch so we can assign the address.
	}

	link, err := netlink.LinkByName(cfg.BridgeName)
	if err != nil {
		return fmt.Errorf("lookup bridge %s: %w", cfg.BridgeName, err)
	}

	// Assign gateway IP (e.g. "10.100.1.1/24") to the bridge.
	_, ipNet, err := net.ParseCIDR(cfg.CIDR)
	if err != nil {
		return fmt.Errorf("parse CIDR %s: %w", cfg.CIDR, err)
	}
	gwAddr := &netlink.Addr{
		IPNet: &net.IPNet{
			IP:   net.ParseIP(cfg.GatewayIP),
			Mask: ipNet.Mask,
		},
	}
	if err := netlink.AddrAdd(link, gwAddr); err != nil && !errors.Is(err, unix.EEXIST) {
		return fmt.Errorf("assign IP to bridge %s: %w", cfg.BridgeName, err)
	}

	if err := netlink.LinkSetUp(link); err != nil {
		return fmt.Errorf("bring up bridge %s: %w", cfg.BridgeName, err)
	}

	return enableIPForwarding()
}

// DestroyBridge removes the bridge. No-op if it does not exist.
func (d *Driver) DestroyBridge(ctx context.Context, cfg platform.NetworkConfig) error {
	link, err := netlink.LinkByName(cfg.BridgeName)
	if err != nil {
		// netlink.LinkByName returns netlink.LinkNotFoundError for a missing
		// interface, not unix.ENODEV. Handle both for safety.
		var notFound netlink.LinkNotFoundError
		if errors.As(err, &notFound) || errors.Is(err, unix.ENODEV) {
			return nil // already gone
		}
		return fmt.Errorf("lookup bridge %s: %w", cfg.BridgeName, err)
	}
	if err := netlink.LinkDel(link); err != nil && !errors.Is(err, unix.ENODEV) {
		return fmt.Errorf("delete bridge %s: %w", cfg.BridgeName, err)
	}
	return nil
}

// EnableNAT installs a masquerade rule for cfg.CIDR in the clusterd nftables table.
// Idempotent: any existing rule tagged with cfg.NetworkID is removed before the
// new rule is added, so repeated calls never accumulate duplicate rules.
func (d *Driver) EnableNAT(ctx context.Context, cfg platform.NetworkConfig) error {
	conn := &nftables.Conn{}

	table, chain := d.ensureTable(conn)

	// Remove any pre-existing rule for this network before adding the new one.
	// We need a separate Conn to read current rules; the write Conn's batch
	// is not yet flushed so GetRules reflects actual kernel state.
	if err := d.removeNATRules(cfg.NetworkID); err != nil {
		return fmt.Errorf("remove stale NAT rules for %s: %w", cfg.NetworkID, err)
	}

	_, ipNet, err := net.ParseCIDR(cfg.CIDR)
	if err != nil {
		return fmt.Errorf("parse CIDR %s: %w", cfg.CIDR, err)
	}

	// Rule: ip saddr <CIDR> masquerade
	// Expressed as: [ payload load 4b @ network header + 12 => reg 1 ]
	//               [ bitwise mask=<mask> xor=0 ]
	//               [ cmp eq reg 1 <network addr> ]
	//               [ masq ]
	srcIP := ipNet.IP.To4()
	mask := ipNet.Mask

	conn.AddRule(&nftables.Rule{
		Table: table,
		Chain: chain,
		Exprs: []expr.Any{
			// Load source IP into register 1
			&expr.Payload{
				DestRegister: 1,
				Base:         expr.PayloadBaseNetworkHeader,
				Offset:       12,
				Len:          4,
			},
			// Apply subnet mask
			&expr.Bitwise{
				SourceRegister: 1,
				DestRegister:   1,
				Len:            4,
				Mask:           []byte(mask),
				Xor:            []byte{0, 0, 0, 0},
			},
			// Compare masked result to network address
			&expr.Cmp{
				Op:       expr.CmpOpEq,
				Register: 1,
				Data:     []byte(srcIP),
			},
			// Masquerade
			&expr.Masq{},
		},
		UserData: []byte(cfg.NetworkID), // tag rule with network ID for removal
	})

	return conn.Flush()
}

// DisableNAT removes masquerade rules tagged with cfg.NetworkID.
func (d *Driver) DisableNAT(ctx context.Context, cfg platform.NetworkConfig) error {
	return d.removeNATRules(cfg.NetworkID)
}

// Reconcile re-applies bridge and NAT from stored config. Idempotent.
func (d *Driver) Reconcile(ctx context.Context, cfg platform.NetworkConfig) error {
	if err := d.CreateBridge(ctx, cfg); err != nil {
		return err
	}
	return d.EnableNAT(ctx, cfg)
}

// ── Helpers ───────────────────────────────────────────────────────────────────

// removeNATRules deletes all nftables rules in the clusterd postrouting chain
// that are tagged with networkID. No-op if the table or chain does not exist.
func (d *Driver) removeNATRules(networkID string) error {
	conn := &nftables.Conn{}
	table := &nftables.Table{Name: nftTableName, Family: nftables.TableFamilyIPv4}
	chain := &nftables.Chain{Name: nftChainName, Table: table}

	rules, err := conn.GetRules(table, chain)
	if err != nil {
		// Table/chain not yet in kernel; nothing to remove.
		return nil
	}
	changed := false
	for _, rule := range rules {
		if string(rule.UserData) == networkID {
			if err := conn.DelRule(rule); err != nil {
				return fmt.Errorf("delete NAT rule for %s: %w", networkID, err)
			}
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return conn.Flush()
}

// ensureTable returns (or creates) the clusterd nftables table and postrouting chain.
func (d *Driver) ensureTable(conn *nftables.Conn) (*nftables.Table, *nftables.Chain) {
	table := conn.AddTable(&nftables.Table{
		Name:   nftTableName,
		Family: nftables.TableFamilyIPv4,
	})
	prio := nftables.ChainPriorityNATSource
	chain := conn.AddChain(&nftables.Chain{
		Name:     nftChainName,
		Table:    table,
		Type:     nftables.ChainTypeNAT,
		Hooknum:  nftables.ChainHookPostrouting,
		Priority: prio,
	})
	return table, chain
}

// enableIPForwarding writes 1 to /proc/sys/net/ipv4/ip_forward.
func enableIPForwarding() error {
	return os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1\n"), 0644)
}

// hostToNetworkOrder converts a 4-byte IP to network byte order uint32.
// Kept for reference; unused at runtime but documents the byte ordering intent.
func hostToNetworkOrder(ip net.IP) uint32 {
	ip = ip.To4()
	return binary.BigEndian.Uint32(ip)
}

// suppress unused import warning for binary package during early dev
var _ = binary.BigEndian
