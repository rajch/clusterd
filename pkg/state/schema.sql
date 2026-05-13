-- clusterd state store schema
-- Applied once on daemon first run via migration versioning (see schema_migrations).
-- WAL mode is enabled at connection time, not here.

PRAGMA foreign_keys = ON;

-- ─── Schema versioning ────────────────────────────────────────────────────────

CREATE TABLE IF NOT EXISTS schema_migrations (
    version     INTEGER PRIMARY KEY,
    applied_at  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
);

-- ─── Subnet allocations ───────────────────────────────────────────────────────
-- Tracks which /24 subnets have been handed out so the allocator never
-- assigns the same subnet twice. Independent of network lifecycle: a subnet
-- is reserved from CreateNetwork until DeleteNetwork.

CREATE TABLE IF NOT EXISTS subnet_allocations (
    -- The /24 base address, e.g. "10.100.1.0"
    base_addr   TEXT PRIMARY KEY,
    network_id  TEXT NOT NULL,
    allocated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
);

-- ─── Networks ─────────────────────────────────────────────────────────────────

CREATE TABLE IF NOT EXISTS networks (
    id          TEXT PRIMARY KEY,   -- daemon-generated UUID
    cluster_id  TEXT NOT NULL UNIQUE, -- caller-supplied idempotency key
    cidr        TEXT NOT NULL,      -- e.g. "10.100.1.0/24"
    gateway_ip  TEXT NOT NULL,      -- always .1
    dhcp_start  TEXT NOT NULL,      -- e.g. "10.100.1.3"
    dhcp_end    TEXT NOT NULL,      -- e.g. "10.100.1.22"
    dns_ip      TEXT NOT NULL,      -- daemon DNS listener (= gateway_ip for now)
    dns_domain  TEXT NOT NULL,      -- e.g. "cluster1.local"
    bridge_name TEXT NOT NULL,      -- OS-level bridge/switch name
    platform    INTEGER NOT NULL,   -- maps to Platform enum in proto
    state       INTEGER NOT NULL DEFAULT 2, -- 2 = STOPPED; matches NetworkState enum
    error       TEXT NOT NULL DEFAULT '',
    created_at  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
    updated_at  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
);

CREATE INDEX IF NOT EXISTS idx_networks_cluster_id ON networks(cluster_id);
CREATE INDEX IF NOT EXISTS idx_networks_state      ON networks(state);

-- ─── DHCP leases ──────────────────────────────────────────────────────────────
-- Written by the embedded DHCP server. Cleared on StopNetwork.
-- Provides the host with a stable MAC→IP→hostname mapping per cluster.

CREATE TABLE IF NOT EXISTS dhcp_leases (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    network_id  TEXT NOT NULL REFERENCES networks(id) ON DELETE CASCADE,
    mac_address TEXT NOT NULL,
    ip_address  TEXT NOT NULL,
    hostname    TEXT NOT NULL DEFAULT '',
    expires_at  TEXT NOT NULL,
    UNIQUE(network_id, mac_address)
);

CREATE INDEX IF NOT EXISTS idx_leases_network_id ON dhcp_leases(network_id);

-- ─── Trigger: updated_at ──────────────────────────────────────────────────────

CREATE TRIGGER IF NOT EXISTS networks_updated_at
AFTER UPDATE ON networks
BEGIN
    UPDATE networks SET updated_at = strftime('%Y-%m-%dT%H:%M:%SZ', 'now')
    WHERE id = NEW.id;
END;
