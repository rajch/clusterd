# clusterd — Project Briefing (Iteration 1)

This document captures project goals, all design decisions, current implementation
status, and known issues. It is intended to be pasted into a new conversation along
with the codebase archive to resume work with full context.

---

## 1. Project Goal

Build a cross-platform tool to quickly and reliably create clusters of virtual
machines on a developer's workstation. The tool must:

- Support **Linux** (primary) and **Windows** (primary), with macOS as a
  future nice-to-have.
- Support multiple hypervisors: **QEMU/KVM** on Linux, **Hyper-V** on Windows,
  **VirtualBox** on all platforms (lower priority).
- Give each cluster a **private, isolated virtual network** with NAT access to
  the host's upstream network, and stable IP addresses that survive reboots.
- Manage **1–10 VMs per cluster**, created from pre-configured images.
- Be generic at the cluster level: the workload inside (Kubernetes, Nomad, etc.)
  is not the library's concern, beyond knowing VM up/down state and being able
  to run commands via SSH.

The immediate motivation is that VirtualBox's NAT Network feature (previously
used for isolation) has become unreliable in recent versions, and Hyper-V's
Default Switch does not provide isolation or stable IPs.

---

## 2. Architecture Decisions

### 2.1 Host daemon (`clusterd`)

**Decision:** The core of the system is a host-side daemon, not a pure library.

**Rationale:**
- The daemon owns the network layer (bridge, DHCP, DNS, NAT) independently of
  any hypervisor's native networking, which is the root cause of existing
  brittleness.
- Being a singleton eliminates concurrent-write problems with the state store.
- It is the natural home for future background tasks (health probes, reconcile
  on reboot).

**Current scope of the daemon (v1):**
- Create and manage one isolated virtual network per cluster.
- Embedded DHCP server per cluster network (implemented).
- Embedded DNS server per cluster network (planned; not yet implemented).
- NAT to the host's upstream network.
- Persist all state in SQLite.
- gRPC control plane over Unix socket (Linux) / named pipe (Windows).

**Explicitly deferred:**
- L7 proxy.
- Agent relay / control plane tunneling.
- Host-side DNS resolution of VM hostnames (deferred to v2; host reaches VMs
  by IP for now).
- Auto-restart of VMs on reboot (manual restart with state recovery is
  sufficient for v1).
- macOS / Lima support.

### 2.2 Language: Go

Kept from the author's existing project. Rationale: excellent cross-compilation,
strong ecosystem for all required primitives (netlink, nftables, gRPC, SQLite),
and docker-machine / Lima / Terraform driver patterns are all Go precedents.

### 2.3 Layered design

```
protobuf schema                         (proto/network/v1/network.proto)
       ↓
daemon gRPC handler layer               (pkg/network/handler.go — future)
       ↓
Manager layer — business logic          (pkg/network/manager.go)
       ↓
Store interface + SQLite implementation (pkg/state/)
Platform driver interface + impls       (internal/platform/)
DHCP server (per cluster)               (pkg/dhcp/)
```

The Manager has no knowledge of gRPC or proto types. It works with plain Go
types defined in `pkg/state`. This makes it fully testable without a gRPC
stack or OS dependencies.

The gRPC handler layer (mapping proto ↔ Go types, returning status codes) will
be added later as `pkg/network/handler.go`.

### 2.4 Control plane: gRPC over local socket

**Decision:** gRPC over Unix socket (Linux) / named pipe (Windows).

Named pipe on Windows is currently stubbed as TCP loopback (`127.0.0.1:7843`)
pending `npipe` package integration.

### 2.5 Go client library

A thin gRPC client wrapper with auto-launch logic will be provided as a Go
package. Deferred until gRPC handler is implemented.

### 2.6 State store: SQLite (WAL mode)

**Decision:** SQLite with WAL mode, single writer connection (`SetMaxOpenConns(1)`).

WAL mode allows concurrent reads. Schema is embedded in the binary via
`//go:embed schema.sql`.

### 2.7 Networking on Linux: own the bridge, not libvirt

**Decision:** The daemon creates and owns Linux bridges directly via netlink,
and manages NAT rules via nftables. No libvirt dependency.

### 2.8 Networking on Windows: HNS API

The Windows driver creates an internal Hyper-V switch via the HNS
(Host Network Service) API. Implementation is currently stubbed.

### 2.9 DHCP

- **Implementation:** Embedded in the daemon using `insomniacslk/dhcp`.
- **Per-network isolation:** Each DHCP server binds to its bridge interface
  via `SO_BINDTODEVICE` at the kernel level. Packets from other interfaces
  (including the host's upstream interface and other cluster bridges) are
  dropped by the kernel before reaching the process. Verified against
  library source: `interfaces/bindtodevice_linux.go` calls `unix.BindToDevice`.
- **MAC-based persistent leases:** VM IP addresses are stable across reboots
  and across reboots in different orders. The DHCP server checks the store
  for an existing MAC→IP mapping before allocating a new address.
- **Lease persistence:** Leases survive network stop/start cycles. They are
  only removed when the network is deleted (via `ON DELETE CASCADE` in SQLite).
  `stopNetwork` deliberately does NOT call `DeleteLeases`.
- **Lifecycle:** One `dhcp.Server` instance per active network, owned by the
  Manager. Started in `startNetwork`/`ReconcileAll`, stopped in `stopNetwork`.
  Manager holds `map[string]*dhcp.Server` guarded by a mutex.

### 2.10 DNS

- Embedded DNS server planned using `miekg/dns`. Not yet implemented.
- Per-cluster DNS domain supported (e.g. `cluster1.local`).

### 2.11 Subnet allocation

- Pool: `10.100.1.0/24` through `10.100.254.0/24` (254 clusters maximum).
- Each cluster gets a `/24` (254 addresses; ~20 used for VMs).
- Address layout within each `/24`:
  - `.1` — gateway (host bridge IP)
  - `.2` — reserved
  - `.3–.22` — VM DHCP pool (20 addresses)
  - rest — unallocated
- Allocation is sequential and persisted in the `subnet_allocations` table.
- Idempotent: same `cluster_id` always returns the same network.

### 2.12 Network lifecycle

Networks have four states: `ACTIVE`, `STOPPED`, `ERROR`, `UNSPECIFIED`.

- `CreateNetwork` — allocate subnet, persist, bring up immediately.
- `StartNetwork` — reconcile SQLite state → OS (bridge, NAT, DHCP). Called
  automatically for all known networks on daemon start.
- `StopNetwork` — tear down OS state; SQLite record and leases preserved.
- `DeleteNetwork` — stop (best-effort) + remove from SQLite + free subnet.
  Leases removed via CASCADE.

All driver operations are idempotent. Reconcile errors on daemon startup are
non-fatal: logged, recorded as `ERROR` state per network, daemon continues.

### 2.13 VM attachment to cluster networks

- **Linux/KVM:** QEMU VMs attach via TAP interfaces to the daemon's Linux
  bridge. Verified manually end-to-end. The TAP interface must be created
  and attached to the bridge before the VM is started:
  ```
  ip tuntap add dev tap0 mode tap
  ip link set tap0 up
  ip link set tap0 master <bridge>
  ```
  QEMU is then launched with `-netdev tap,id=net0,ifname=tap0,script=no,downscript=no`
  and `-device virtio-net-pci,netdev=net0`.
- **Windows/Hyper-V:** VMs attach to an HNS internal switch. Requires HNS
  API work (stubbed).
- **VirtualBox (Linux):** Host-only adapter pointed at the daemon's bridge.
  Lower priority.

### 2.14 Host-to-VM communication

The gateway IP (`.1`) on the bridge is assigned to the host's bridge interface,
so the host can reach any VM by IP as soon as the bridge is up. Host-side
hostname resolution (DNS) is deferred to v2.

### 2.15 Root / capabilities requirement (Linux)

The daemon requires root or the following Linux capabilities:
- `CAP_NET_ADMIN` — bridge management via netlink, IP assignment, interface up.
- `CAP_NET_RAW` — nftables operations.
- `CAP_DAC_OVERRIDE` — writing to `/proc/sys/net/ipv4/ip_forward`.

For v1, running as root is acceptable. Before production, this should be
tightened to a dedicated service user with `AmbientCapabilities` in the
systemd unit file. **To be revisited before production.**

### 2.16 Image registry

Helm-style: any HTTP server hosting an index file is a registry. **Not yet
started.**

### 2.17 VM management

Generic: library needs to know if a VM is up/down, run health probes, execute
commands via SSH. **Not yet started.**

### 2.18 Shared driver constructor

**Decision:** `internal/driver/` package with build-tagged `New()` function,
shared by both `pkg/daemon` and `cmd/clusterdctl`. Avoids duplication of the
platform driver constructor.

### 2.19 Debug CLI (`clusterdctl` embedded mode)

`clusterdctl` embeds the Manager directly (no gRPC) for local
testing/debugging. **It must not be run concurrently with the daemon for
write operations** (`network create`, `network delete`). Read-only commands
(`network list`, `network leases`) are safe to run while the daemon is active
(SQLite WAL allows concurrent readers).

When the gRPC handler is implemented, `clusterdctl` will be refactored to be
a pure gRPC client and the embedded mode will be removed.

---

## 3. Current Implementation Status

### Completed

| File | Description |
|---|---|
| `proto/network/v1/network.proto` | Full gRPC service + message definitions |
| `internal/platform/driver.go` | `NetworkDriver` interface + `NetworkConfig` struct |
| `internal/platform/linux/driver.go` | Linux driver: netlink bridge + nftables NAT (complete) |
| `internal/platform/linux/driver_integration_test.go` | 14 integration tests; `//go:build integration`; requires root |
| `internal/platform/windows/driver.go` | Windows driver: HNS stub (compiles, not implemented) |
| `internal/driver/driver_linux.go` | Shared build-tagged driver constructor (Linux) |
| `internal/driver/driver_windows.go` | Shared build-tagged driver constructor (Windows) |
| `pkg/state/store.go` | `Store` interface, `NetworkRecord`, `LeaseRecord`, state constants |
| `pkg/state/schema.sql` | SQLite schema: networks, subnet_allocations, dhcp_leases |
| `pkg/state/sqlite.go` | Full SQLite implementation of `Store` |
| `pkg/network/manager.go` | Network `Manager`: all business logic, DHCP lifecycle, no gRPC dependencies |
| `pkg/network/manager_test.go` | 13 platform-independent tests via in-memory mocks |
| `pkg/dhcp/server.go` | Embedded DHCP server: MAC-persistent leases, SO_BINDTODEVICE isolation |
| `pkg/daemon/daemon.go` | Daemon entrypoint: signal handling, store+driver init, reconcile |
| `pkg/daemon/driver_linux.go` | Build-tagged Linux driver constructor (delegates to internal/driver) |
| `pkg/daemon/driver_windows.go` | Build-tagged Windows driver constructor (delegates to internal/driver) |
| `cmd/clusterd/main.go` | Daemon binary entrypoint |
| `cmd/clusterdctl/main.go` | CLI binary entrypoint |
| `cmd/clusterdctl/cmd/root.go` | Cobra root command; embedded Manager init; `--db` flag |
| `cmd/clusterdctl/cmd/network.go` | `network create/list/delete/leases` subcommands |
| `cmd/clusterdctl/cmd/platform.go` | Platform enum helper for CLI |
| `Makefile` | `proto`, `build`, `lint` targets |
| `go.mod` | Module `github.com/rajch/clusterd`, go 1.22 |

### Not yet started

- `pkg/network/handler.go` — gRPC handler wrapping the Manager
- `pkg/vm/` — VM lifecycle management
- `pkg/image/` — Image registry client and local cache
- `pkg/ssh/client.go` — SSH client helpers (file exists, package stub only)
- Embedded DNS server
- Windows HNS driver implementation
- Named pipe listener for Windows gRPC
- Auto-launch client logic

### Known issues / TODOs

- Windows named pipe: currently stubbed as TCP loopback `127.0.0.1:7843`.
- Schema migration: `schema_migrations` table exists but migration versioning
  logic is not yet implemented — full schema applied idempotently on every
  startup via `CREATE TABLE IF NOT EXISTS`.
- `pkg/ssh/client.go` is a package stub only.
- **Linux driver integration tests** require root on a Linux host with bridge
  and nftables support. Run with:
  `sudo go test -tags integration ./internal/platform/linux/`
- **`manager_test.go` uses only mock driver** — does not exercise real Linux
  driver or DHCP server. Manager-level integration tests deferred until after
  DNS is wired.
- **Root/capabilities:** daemon requires root on Linux for v1. To be tightened
  to `AmbientCapabilities` in systemd unit before production.
- **DHCP server not tested on Windows** — `SO_BINDTODEVICE` is Linux-specific;
  the `insomniacslk/dhcp` library uses a different mechanism on Windows
  (`bindtodevice_bsd.go` pattern). Needs verification when Windows driver is
  implemented.

---

## 4. Key Dependencies

| Package | Purpose |
|---|---|
| `github.com/vishvananda/netlink` | Linux bridge management |
| `github.com/google/nftables` | Linux NAT (nftables masquerade rules) |
| `modernc.org/sqlite` | SQLite driver (pure Go, no CGo) |
| `github.com/google/uuid` | Network ID generation |
| `github.com/insomniacslk/dhcp` | Embedded DHCP server |
| `github.com/miekg/dns` | Embedded DNS server (not yet wired) |
| `github.com/spf13/cobra` | CLI argument parsing |
| `google.golang.org/grpc` | gRPC server and client |
| `google.golang.org/protobuf` | Proto generated code |
| `golang.org/x/crypto` | SSH client |

---

## 5. Suggested Next Steps (in order)

1. **Embedded DNS server** — per-cluster domain resolution using `miekg/dns`,
   same lifecycle pattern as DHCP (Manager-owned, per-network).
2. **Manual VM testing with DNS** — verify VM hostnames resolve within cluster.
3. **Windows HNS driver implementation** — so both primary platforms have
   working network drivers. Manual VM testing on Windows to follow.
4. **Write gRPC handler** (`pkg/network/handler.go`) — thin proto↔Go mapping
   over the Manager.
5. **Wire gRPC into daemon** — register handler, serve on socket/pipe.
6. **Refactor `clusterdctl`** to pure gRPC client; remove embedded mode.
7. **Implement auto-launch client** — Go library that starts the daemon if not
   running.
8. **VM management** (`pkg/vm/`) — lifecycle, SSH exec, health probe.
9. **Image management** (`pkg/image/`) — registry index, download, cache,
   integrity check.
10. **Systemd unit file** — with `AmbientCapabilities` to drop full root
    requirement.
    