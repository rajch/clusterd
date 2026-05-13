# clusterd — Project Briefing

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
- Embedded DHCP server per cluster network (planned; not yet implemented).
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

A C library wrapper was considered and rejected as too much effort relative to
benefit. A well-designed CLI with structured output is sufficient for
non-Go consumers.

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
```

The Manager has no knowledge of gRPC or proto types. It works with plain Go
types defined in `pkg/state`. This makes it fully testable without a gRPC
stack or OS dependencies.

The gRPC handler layer (mapping proto ↔ Go types, returning status codes) will
be added later as `pkg/network/handler.go`. The same pattern will apply to
future VM and image management packages.

### 2.4 Control plane: gRPC over local socket

**Decision:** gRPC over Unix socket (Linux) / named pipe (Windows).

**Rationale:** Works identically on both platforms. Proto files are
self-documenting. The CLI and Go library both become thin gRPC clients.
If remote management is ever needed, nothing changes structurally.

Named pipe on Windows is currently stubbed as TCP loopback (`127.0.0.1:7843`)
pending `npipe` package integration.

### 2.5 Go client library

A thin gRPC client wrapper with auto-launch logic will be provided as a Go
package. The daemon binary must be co-located with the library's consumers
(documented deployment requirement).

Auto-launch behavior: connect → if failed, locate and launch daemon binary →
wait for socket → retry. System service installation is deferred; the daemon
is designed to support it without internal changes.

### 2.6 State store: SQLite (WAL mode)

**Decision:** SQLite with WAL mode, single writer connection (`SetMaxOpenConns(1)`).

**Rationale:** Replaces the brittle locked-JSON-file approach in the existing
tool. WAL mode allows concurrent reads. `SetMaxOpenConns(1)` serialises writes
at the Go level. No daemon required just for state safety — but the daemon
provides it as a side effect anyway.

Schema is embedded in the binary via `//go:embed schema.sql`.

### 2.7 Networking on Linux: own the bridge, not libvirt

**Decision:** The daemon creates and owns Linux bridges directly via netlink,
and manages NAT rules via nftables. No libvirt dependency.

**Rationale:** Once the daemon owns the network layer, libvirt's network
management is redundant. Libvirt (or direct QEMU CLI) may still be used for
VM lifecycle on Linux, but not for networking.

### 2.8 Networking on Windows: HNS API

The Windows driver creates an internal Hyper-V switch via the HNS
(Host Network Service) API. Implementation is currently stubbed.

### 2.9 DHCP and DNS

- **Linux:** Embedded in the daemon using `insomniacslk/dhcp` and `miekg/dns`.
  This replaces any dependency on dnsmasq.
- **Windows:** Same embedded approach; avoids needing a host-side dnsmasq process.
- **Static IPs:** Where DHCP is not yet implemented, VMs will use static IP
  assignment via cloud-init or equivalent. This also solves the Hyper-V
  reboot/IP-change problem.
- **Per-cluster DNS domain:** Supported (e.g. `cluster1.local`). If not
  supplied by the caller, generated from cluster ID. Implementation pending
  (DNS server not yet written).

### 2.10 Subnet allocation

- Pool: `10.100.1.0/24` through `10.100.254.0/24` (254 clusters maximum).
- Each cluster gets a `/24` (254 addresses; ~20 used for VMs).
- Address layout within each `/24`:
  - `.1` — gateway (host bridge IP)
  - `.2` — reserved
  - `.3–.22` — VM DHCP pool (20 addresses)
  - rest — unallocated
- Allocation is sequential and persisted in the `subnet_allocations` table.
- Idempotent: same `cluster_id` always returns the same network.

### 2.11 Network lifecycle

Networks have four states: `ACTIVE`, `STOPPED`, `ERROR`, `UNSPECIFIED`.

- `CreateNetwork` — allocate subnet, persist, bring up immediately.
- `StartNetwork` — reconcile SQLite state → OS (bridge, NAT). Called
  automatically for all known networks on daemon start.
- `StopNetwork` — tear down OS state; SQLite record preserved.
- `DeleteNetwork` — stop (best-effort) + remove from SQLite + free subnet.

All driver operations are idempotent. Reconcile errors on daemon startup are
non-fatal: logged, recorded as `ERROR` state per network, daemon continues.

### 2.12 VM attachment to cluster networks

- **Linux/KVM:** QEMU VMs attach via TAP interfaces to the daemon's Linux bridge.
  This is standard KVM networking; no friction.
- **Windows/Hyper-V:** VMs attach to an HNS internal switch connected to the
  daemon's NAT layer. Requires HNS API work (stubbed).
- **VirtualBox (Linux):** Host-only adapter pointed at the daemon's bridge. Works
  but VirtualBox networking APIs are version-sensitive.

### 2.13 Host-to-VM communication

The gateway IP (`.1`) on the bridge is assigned to the host's bridge interface,
so the host can reach any VM by IP as soon as the bridge is up. No additional
mechanism is needed for v1. Host-side hostname resolution (DNS) is deferred to v2.

### 2.14 Image registry

Helm-style: any HTTP server hosting an index file is a registry. The index
catalogs images and their download URLs. Images are in OVA, VHDX, and qcow2
formats (produced by Hashicorp Packer). Local cache with integrity verification
is in scope. **Not yet started.**

### 2.15 VM management

Generic: the library needs to know if a VM is up/down, run health probes, and
execute commands inside the VM OS (assumed Linux). Control mechanism: SSH.
An agent (REST/gRPC) was considered but SSH provides sufficient flexibility
for v1. **Not yet started.**

---

## 3. Current Implementation Status

### Completed

| File | Description |
|---|---|
| `proto/network/v1/network.proto` | Full gRPC service + message definitions |
| `internal/platform/driver.go` | `NetworkDriver` interface + `NetworkConfig` struct |
| `internal/platform/linux/driver.go` | Linux driver: netlink bridge + nftables NAT (complete) |
| `internal/platform/windows/driver.go` | Windows driver: HNS stub (compiles, not implemented) |
| `pkg/state/store.go` | `Store` interface, `NetworkRecord`, `LeaseRecord`, state constants |
| `pkg/state/schema.sql` | SQLite schema: networks, subnet_allocations, dhcp_leases |
| `pkg/state/sqlite.go` | Full SQLite implementation of `Store` |
| `pkg/network/manager.go` | Network `Manager`: all business logic, no gRPC dependencies |
| `pkg/network/manager_test.go` | 13 platform-independent tests via in-memory mocks |
| `pkg/daemon/daemon.go` | Daemon entrypoint: signal handling, store+driver init, reconcile |
| `pkg/daemon/driver_linux.go` | Build-tagged Linux driver constructor |
| `pkg/daemon/driver_windows.go` | Build-tagged Windows driver constructor |
| `cmd/clusterd/main.go` | Daemon binary entrypoint |
| `cmd/clusterdctl/main.go` | CLI binary entrypoint (stub) |
| `cmd/clusterdctl/cmd/root.go` | Cobra root command (stub) |
| `Makefile` | `proto`, `build`, `lint` targets |
| `go.mod` | Module `github.com/rajch/clusterd`, go 1.22 |

### Not yet started

- `pkg/network/handler.go` — gRPC handler wrapping the Manager
- `pkg/vm/` — VM lifecycle management
- `pkg/image/` — Image registry client and local cache
- `pkg/ssh/client.go` — SSH client helpers (file exists, package stub only)
- Embedded DHCP server
- Embedded DNS server
- Windows HNS driver implementation
- Named pipe listener for Windows gRPC
- Auto-launch client logic
- CLI commands beyond root stub

### Known issues / TODOs

- Windows named pipe: currently stubbed as TCP loopback `127.0.0.1:7843`.
- `nftables.ChainPriorityNATSource` priority field: required a fix in
  `internal/platform/linux/driver.go` (the `&` operator was incorrectly
  applied). Now compiles correctly.
- Schema migration: `schema_migrations` table exists but migration versioning
  logic is not yet implemented in `sqlite.go` — the full schema is applied
  idempotently on every startup via `CREATE TABLE IF NOT EXISTS`.
- `pkg/ssh/client.go` is a package stub only.
- **Linux driver has no tests.** The Manager tests in `pkg/network/manager_test.go`
  use only the in-memory `mockDriver` and never exercise the real Linux driver.
  The Linux driver requires integration tests that run with root privileges on a
  Linux host, create real bridges and nftables rules, and clean up after themselves.
  These should live in `internal/platform/linux/driver_integration_test.go` with
  build tag `//go:build integration` so they are excluded from `go test ./...`
  by default and run explicitly via
  `go test -tags integration ./internal/platform/linux/`.

---

## 4. Key Dependencies

| Package | Purpose |
|---|---|
| `github.com/vishvananda/netlink` | Linux bridge management |
| `github.com/google/nftables` | Linux NAT (nftables masquerade rules) |
| `modernc.org/sqlite` | SQLite driver (pure Go, no CGo) |
| `github.com/google/uuid` | Network ID generation |
| `github.com/insomniacslk/dhcp` | Embedded DHCP server (not yet wired) |
| `github.com/miekg/dns` | Embedded DNS server (not yet wired) |
| `github.com/spf13/cobra` | CLI argument parsing |
| `google.golang.org/grpc` | gRPC server and client |
| `google.golang.org/protobuf` | Proto generated code |
| `golang.org/x/crypto` | SSH client |

---

## 5. Suggested Next Steps (in order)

1. **Write Linux driver integration tests** — `internal/platform/linux/driver_integration_test.go` with `//go:build integration`; requires root on Linux.
2. **Implement Windows HNS driver** — so both primary platforms have working
   network drivers.
3. **Wire embedded DHCP server** — so VMs actually get addresses from the
   daemon.
4. **Wire embedded DNS server** — per-cluster domain resolution.
5. **Write gRPC handler** (`pkg/network/handler.go`) — thin proto↔Go mapping
   over the Manager.
6. **Wire gRPC into daemon** — register handler, serve on socket/pipe.
7. **Implement auto-launch client** — Go library that starts the daemon if not
   running.
8. **Add CLI commands** — `network create`, `network list`, `network delete`,
   `network leases`.
9. **VM management** (`pkg/vm/`) — lifecycle, SSH exec, health probe.
10. **Image management** (`pkg/image/`) — registry index, download, cache,
   integrity check.
   