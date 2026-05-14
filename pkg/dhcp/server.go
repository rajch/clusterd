// Package dhcp provides a per-cluster embedded DHCP server.
//
// Each Server instance binds to a single bridge interface and serves only
// VMs attached to that bridge. Isolation is enforced at the kernel socket
// level via SO_BINDTODEVICE — packets from other interfaces are rejected by
// the kernel before they reach the server.
//
// Lease persistence: MAC→IP assignments are stored in the state store and
// survive daemon restarts and network stop/start cycles. A VM always receives
// the same IP as long as it presents the same MAC address, regardless of
// the order in which VMs boot.
package dhcp

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/insomniacslk/dhcp/dhcpv4/server4"

	"github.com/rajch/clusterd/pkg/state"
)

const (
	// leaseDuration is intentionally long: we want stable addresses, not churn.
	leaseDuration = 24 * time.Hour
)

// Config holds the per-network parameters the DHCP server needs.
// All fields are populated from state.NetworkRecord before calling New.
type Config struct {
	NetworkID string
	IfaceName string // bridge interface name (BridgeName from record)
	Subnet    string // CIDR, e.g. "10.100.1.0/24"
	GatewayIP string // .1 address; also used as DNS server IP
	DHCPStart string // first address in the pool, e.g. "10.100.1.3"
	DHCPEnd   string // last address in the pool, e.g. "10.100.1.22"
	DNSDomain string // domain search option, e.g. "cluster1.local"
}

// Server is a per-cluster DHCP server. Start and Stop are safe to call from
// any goroutine. A Server must not be reused after Stop.
type Server struct {
	cfg   Config
	store state.Store
	inner *server4.Server

	// pool is an ordered list of all assignable IPs in the pool, derived
	// from DHCPStart–DHCPEnd. Built once in New.
	pool []net.IP

	// mu guards inMemory.
	mu       sync.Mutex
	inMemory map[string]net.IP // MAC string → assigned IP (cache of store)
}

// New creates a Server from cfg. It does not bind any socket; call Start for that.
func New(cfg Config, store state.Store) (*Server, error) {
	pool, err := buildPool(cfg.DHCPStart, cfg.DHCPEnd)
	if err != nil {
		return nil, fmt.Errorf("dhcp: build pool: %w", err)
	}
	return &Server{
		cfg:      cfg,
		store:    store,
		pool:     pool,
		inMemory: make(map[string]net.IP),
	}, nil
}

// Start binds the DHCP socket to the bridge interface and begins serving.
// It starts a background goroutine and returns immediately.
// ctx cancellation triggers a clean shutdown.
func (s *Server) Start(ctx context.Context) error {
	// Pre-load existing leases from the store into the in-memory cache so
	// that MAC→IP lookups are fast and do not require a store round-trip on
	// every packet.
	if err := s.loadLeases(ctx); err != nil {
		return fmt.Errorf("dhcp: load existing leases: %w", err)
	}

	handler := func(conn net.PacketConn, peer net.Addr, req *dhcpv4.DHCPv4) {
		s.handle(ctx, conn, peer, req)
	}

	srv, err := server4.NewServer(
		s.cfg.IfaceName,
		nil, // listen address; nil → library uses 0.0.0.0:67
		handler,
	)
	if err != nil {
		return fmt.Errorf("dhcp: bind on %s: %w", s.cfg.IfaceName, err)
	}
	s.inner = srv

	go func() {
		if err := srv.Serve(); err != nil {
			// Serve returns when the socket is closed; only log if unexpected.
			slog.Debug("dhcp server stopped", "iface", s.cfg.IfaceName, "err", err)
		}
	}()

	// Stop when context is cancelled.
	go func() {
		<-ctx.Done()
		s.Stop()
	}()

	slog.Info("dhcp server started",
		"network_id", s.cfg.NetworkID,
		"iface", s.cfg.IfaceName,
		"pool_start", s.cfg.DHCPStart,
		"pool_end", s.cfg.DHCPEnd,
	)
	return nil
}

// Stop shuts down the server. Idempotent.
func (s *Server) Stop() {
	if s.inner != nil {
		s.inner.Close()
	}
}

// ── Packet handler ────────────────────────────────────────────────────────────

func (s *Server) handle(ctx context.Context, conn net.PacketConn, peer net.Addr, req *dhcpv4.DHCPv4) {
	mac := req.ClientHWAddr.String()

	switch req.MessageType() {
	case dhcpv4.MessageTypeDiscover:
		ip, err := s.assignIP(ctx, mac)
		if err != nil {
			slog.Warn("dhcp: could not assign IP for DISCOVER",
				"mac", mac, "network_id", s.cfg.NetworkID, "err", err)
			return
		}
		reply, err := s.buildReply(req, ip, dhcpv4.MessageTypeOffer)
		if err != nil {
			slog.Warn("dhcp: build OFFER failed", "mac", mac, "err", err)
			return
		}
		if _, err := conn.WriteTo(reply.ToBytes(), peer); err != nil {
			slog.Warn("dhcp: send OFFER failed", "mac", mac, "err", err)
		}

	case dhcpv4.MessageTypeRequest:
		ip, err := s.assignIP(ctx, mac)
		if err != nil {
			slog.Warn("dhcp: could not assign IP for REQUEST",
				"mac", mac, "network_id", s.cfg.NetworkID, "err", err)
			s.sendNAK(conn, peer, req)
			return
		}
		reply, err := s.buildReply(req, ip, dhcpv4.MessageTypeAck)
		if err != nil {
			slog.Warn("dhcp: build ACK failed", "mac", mac, "err", err)
			return
		}
		if _, err := conn.WriteTo(reply.ToBytes(), peer); err != nil {
			slog.Warn("dhcp: send ACK failed", "mac", mac, "err", err)
			return
		}
		// Persist the confirmed lease.
		s.persistLease(ctx, mac, ip, req.HostName())

	case dhcpv4.MessageTypeRelease:
		// We keep the lease record for MAC persistence; just log.
		slog.Debug("dhcp: RELEASE received (lease retained for MAC persistence)",
			"mac", mac, "network_id", s.cfg.NetworkID)
	}
}

// ── IP assignment ─────────────────────────────────────────────────────────────

// assignIP returns the IP for mac, reusing a prior assignment if one exists,
// or picking the lowest free IP in the pool.
func (s *Server) assignIP(ctx context.Context, mac string) (net.IP, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Existing assignment (in-memory cache, pre-loaded from store).
	if ip, ok := s.inMemory[mac]; ok {
		return ip, nil
	}

	// Find lowest pool IP not already assigned.
	assigned := make(map[string]bool, len(s.inMemory))
	for _, ip := range s.inMemory {
		assigned[ip.String()] = true
	}
	for _, ip := range s.pool {
		if !assigned[ip.String()] {
			s.inMemory[mac] = ip
			return ip, nil
		}
	}
	return nil, fmt.Errorf("dhcp pool exhausted for network %s", s.cfg.NetworkID)
}

// ── Reply construction ────────────────────────────────────────────────────────

func (s *Server) buildReply(req *dhcpv4.DHCPv4, ip net.IP, msgType dhcpv4.MessageType) (*dhcpv4.DHCPv4, error) {
	_, ipNet, err := net.ParseCIDR(s.cfg.Subnet)
	if err != nil {
		return nil, fmt.Errorf("parse subnet: %w", err)
	}
	gw := net.ParseIP(s.cfg.GatewayIP).To4()
	dns := net.ParseIP(s.cfg.GatewayIP).To4() // gateway doubles as DNS for now

	reply, err := dhcpv4.NewReplyFromRequest(req,
		dhcpv4.WithMessageType(msgType),
		dhcpv4.WithYourIP(ip.To4()),
		dhcpv4.WithOption(dhcpv4.OptSubnetMask(ipNet.Mask)),
		dhcpv4.WithOption(dhcpv4.OptRouter(gw)),
		dhcpv4.WithOption(dhcpv4.OptDNS(dns)),
		dhcpv4.WithDomainSearchList(s.cfg.DNSDomain),
		dhcpv4.WithOption(dhcpv4.OptIPAddressLeaseTime(leaseDuration)),
		dhcpv4.WithServerIP(gw),
	)
	if err != nil {
		return nil, err
	}
	return reply, nil
}

func (s *Server) sendNAK(conn net.PacketConn, peer net.Addr, req *dhcpv4.DHCPv4) {
	nak, err := dhcpv4.NewReplyFromRequest(req,
		dhcpv4.WithMessageType(dhcpv4.MessageTypeNak),
	)
	if err != nil {
		return
	}
	_, _ = conn.WriteTo(nak.ToBytes(), peer)
}

// ── Persistence ───────────────────────────────────────────────────────────────

func (s *Server) persistLease(ctx context.Context, mac string, ip net.IP, hostname string) {
	l := state.LeaseRecord{
		NetworkID:  s.cfg.NetworkID,
		MACAddress: mac,
		IPAddress:  ip.String(),
		Hostname:   hostname,
		ExpiresAt:  time.Now().Add(leaseDuration).UTC().Format(time.RFC3339),
	}
	if err := s.store.UpsertLease(ctx, l); err != nil {
		slog.Warn("dhcp: failed to persist lease",
			"mac", mac, "ip", ip, "network_id", s.cfg.NetworkID, "err", err)
	}
}

func (s *Server) loadLeases(ctx context.Context) error {
	leases, err := s.store.ListLeases(ctx, s.cfg.NetworkID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, l := range leases {
		ip := net.ParseIP(l.IPAddress).To4()
		if ip == nil {
			continue
		}
		s.inMemory[l.MACAddress] = ip
	}
	return nil
}

// ── Pool builder ──────────────────────────────────────────────────────────────

// buildPool returns an ordered slice of all IPs from start to end inclusive.
func buildPool(start, end string) ([]net.IP, error) {
	startIP := net.ParseIP(start).To4()
	endIP := net.ParseIP(end).To4()
	if startIP == nil || endIP == nil {
		return nil, fmt.Errorf("invalid pool bounds: %s–%s", start, end)
	}

	var pool []net.IP
	for ip := cloneIP(startIP); !ipAfter(ip, endIP); incrementIP(ip) {
		pool = append(pool, cloneIP(ip))
	}
	if len(pool) == 0 {
		return nil, fmt.Errorf("empty pool: start %s is after end %s", start, end)
	}
	return pool, nil
}

func cloneIP(ip net.IP) net.IP {
	c := make(net.IP, len(ip))
	copy(c, ip)
	return c
}

func incrementIP(ip net.IP) {
	for i := len(ip) - 1; i >= 0; i-- {
		ip[i]++
		if ip[i] != 0 {
			break
		}
	}
}

// ipAfter reports whether a is strictly after b.
func ipAfter(a, b net.IP) bool {
	for i := range a {
		if a[i] > b[i] {
			return true
		}
		if a[i] < b[i] {
			return false
		}
	}
	return false // equal
}
