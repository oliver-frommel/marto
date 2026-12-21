# HA & Scale Architecture (100–1,000+ Bare-Metal Servers)

This document defines the planned evolution of `sarcastic` from single-instance SQLite (v1) to a multi-replica, high-availability (HA) control plane designed for **100–1,000+ Dell PowerEdge (iDRAC9/iDRAC10)** servers—incorporating operational lessons from large-scale Metal3/Go bare-metal deployments (including Mistral Compute's *Unironic* architecture).

---

## 1. Design Principles

1. **Eliminate Single Points of Failure without adding control-plane sprawl:** Use **PostgreSQL HA** (e.g., CloudNativePG) as the single stateful dependency—avoiding heavy external orchestrators like Temporal.
2. **Transactional durability:** Node state transitions (`nodes.provision_state`) and workflow step checkpoints commit in the **same SQL transaction** (no dual-write races).
3. **Never trust a BMC that returns `200`/`204`:** Every Redfish mutation uses a **Write → Read-Back Verify → Retry / Recover** loop.
4. **SKU-aware workflows & self-healing:** Model provisioning and remediation as explicit step graphs with automated BMC recovery branches (e.g., Dell iDRAC `Manager.Reset` + stale LC Job cleanup).
5. **Avoid network traps at scale:** Pool Redfish TCP/TLS connections, prefer direct L3 routing over SNAT to avoid `conntrack`/SNAT exhaustion, and embed static `network_data.json` into virtual media ISOs so provisioning has **zero DHCP dependency**.

---

## 2. Target HA Topology

```mermaid
flowchart TB
    BMO["Metal3 BMO (Active/Standby)"] --> SVC["K8s Service / LoadBalancer (:6385)"]
    SVC --> S1["sarcastic replica 1\n(Stateless API + Workers)"]
    SVC --> S2["sarcastic replica 2\n(Stateless API + Workers)"]
    SVC --> S3["sarcastic replica 3\n(Stateless API + Workers)"]

    S1 & S2 & S3 --> PG["PostgreSQL HA (CloudNativePG)\nNodes, Ports, Inventory, ConfigDrives,\nDurable Workflows (River / SKIP LOCKED)"]
    S1 & S2 & S3 --> OBJ["Object Storage (S3 / MinIO / Ceph RGW)\nOS Images, IPA ISOs, Dell DUPs"]
    S1 & S2 & S3 -->|"Direct L3 Routable (No SNAT)\nPooled HTTP/TLS + X-Auth-Token"| IDRAC["100–1,000 Dell iDRAC9/10 BMCs"]
    IDRAC -.->|"Virtual Media HTTPS"| OBJ
    IDRAC -.->|"Stateless ConfigDrive / Boot ISO"| SVC
```

### Removing Both SPoFs
1. **Database SPoF → PostgreSQL HA (`internal/store/postgres` via `pgx/v5`):**
   - Implements the existing `store.Store` interface alongside `internal/store/sqlite` (`--db sqlite://...` for dev/edge, `--db postgres://...` for HA).
   - Replaces in-process `Engine.nodeLocks` with Postgres row-level locking (`SELECT ... FOR UPDATE`) and unique workflow keys per `node_uuid`.
2. **Media SPoF → Stateless Serving + Object Storage:**
   - **Small per-node artifacts** (`configdrive.iso`, per-node dynamic boot ISO overlays): stored in Postgres `BYTEA` (or S3) so *any* `sarcastic` replica serves `/media/nodes/<uuid>/configdrive.iso` identically.
   - **Large artifacts** (IPA ISO ~500 MB, OS images 2–5 GB, Dell `.EXE` DUPs): served from **S3 / MinIO / Ceph RGW** (direct or presigned HTTPS URLs) or an HTTP caching proxy, with a global concurrency cap (`--max-concurrent-deploys`) to protect rack uplinks.

---

## 3. Swappable Durable Workflow Engine (River on SQLite & PostgreSQL)

At 100–1,000 servers, worst-case concurrency is ~1,000 active workflows, ~17 IPA heartbeats/sec, and ~17 power-sync polls/sec—well within a single Postgres primary's comfort zone (<5% CPU).

Because [River](https://riverqueue.com/) supports **both SQLite and PostgreSQL** behind swappable drivers, `sarcastic` can run **one unified set of durable workflow workers** across local dev, edge clusters, and multi-replica HA deployments:

| Deployment Mode | Go DB Driver | River Driver | Transaction Type | Notes |
| :--- | :--- | :--- | :--- | :--- |
| **SQLite** (dev / CI / edge) | `modernc.org/sqlite` | `riversqlite.New(*sql.DB)` | `*sql.Tx` | Single writer (`SetMaxOpenConns(1)`), WAL + `busy_timeout=5000` |
| **PostgreSQL HA (Unified `*sql.Tx`)** | `pgx/v5/stdlib` | `riverdatabasesql.New(*sql.DB)` | `*sql.Tx` | Identical `*river.Client[*sql.Tx]` type as SQLite; ~1s polling |
| **PostgreSQL HA (Native `pgx`)** | `pgx/v5/pgxpool` | `riverpgxv5.New(*pgxpool.Pool)` | `pgx.Tx` | Adds `LISTEN/NOTIFY` instant wakeups (wrapped behind store tx helper) |

### Key Capabilities Shared Across Both Backends
- **Transactional consistency:** `riverClient.InsertTx(ctx, tx, jobArgs, nil)` commits the `nodes.provision_state` update and workflow enqueue atomically inside the same SQL transaction.
- **Per-BMC exclusivity:** River `UniqueOpts{ByArgs: true}` on `node_uuid` guarantees at most one active workflow talks to a given Dell iDRAC across all replicas.
- **Non-blocking long waits:** `river.JobSnooze(15 * time.Second)` frees the worker and DB connection while polling Dell LC Jobs (`JID_*`) or waiting on IPA callbacks.
- **Cancellation (`abort` `1.110`):** `riverClient.JobCancelTx(ctx, tx, jobID)` cancels in-flight deployments durably across replicas.
- **Automatic crash recovery:** Replaces `Engine.RecoverOnStartup` completely—if Pod 1 crashes mid-Dell LC Job, Pod 2 rescues the expired lease and finishes `HostFirmwareSettings` or deployment cleanly.

*(For bare-metal operations lasting 30 seconds to 30 minutes, `riverdatabasesql`'s ~1s poll interval is negligible, making `*river.Client[*sql.Tx]` with `riversqlite` + `riverdatabasesql` the simplest zero-boilerplate choice selectable via `--db sqlite://...` vs `--db postgres://...`.)*

---

## 4. Hardening Against Real-World BMC & Network Failure Modes

### 4.1 "Don't Trust a BMC That Says Yes" (Read-Back Verification)
Every BMC driver write becomes an idempotent **Write → Read-Back Verify → Retry** step:

| Operation | Read-Back Verification Check | Escalation / Recovery |
| :--- | :--- | :--- |
| `AttachVirtualMedia` | `GET VirtualMedia/{slot}` confirms `Inserted == true && Image == expectedURL` | Eject → wait 3s → re-insert; after 2 failures trigger BMC recovery |
| `SetBootDevice` | `GET System.Boot` confirms `BootSourceOverrideTarget` & `Mode` match | Retry with fresh `ETag`; fallback to OEM boot source order if needed |
| `SetPowerState` | Poll `GET System.PowerState` until state actually changes | Escalate `GracefulShutdown` → `ForceOff` after timeout |
| `ApplyBIOSSettings` | After LC Job `Completed`, re-read `/Bios` and diff every requested key | Re-queue failed attributes or fail with exact mismatched keys in `last_error` |

### 4.2 SKU-Specific Workflow Graphs & Automated Dell iDRAC Recovery
Model hardware profiles by Redfish `Manufacturer` + `Model` + iDRAC generation (e.g., `dell-idrac9`, `dell-idrac10`) with automated recovery branches before failing a node:
1. **Stuck Virtual Media / `JCP001` LC Job Wedge:**
   - Clear stale `New`/`Scheduled` jobs under `/Managers/iDRAC.Embedded.1/Jobs`.
   - If still wedged, invoke `/Managers/iDRAC.Embedded.1/Actions/Manager.Reset` (`GracefulRestart`), snooze workflow for 90–120s until Redfish responds, then retry the failed step.
2. **Per-BMC Session Protection:**
   - Enforce a strict **one-active-workflow-per-`node_uuid`** lock across all replicas so Dell iDRAC's low concurrent session limit (~4–6 sessions) is never exhausted.

### 4.3 Preventing SNAT / `conntrack` Exhaustion & Slow Power Sync
1. **HTTP Connection & Redfish Session Pooling:**
   - Replace per-call `http.Transport` construction in `internal/bmc/redfish/client.go` with a shared, pooled `http.Transport` (`MaxIdleConnsPerHost`, HTTP keep-alive) plus cached Redfish `X-Auth-Token` sessions (`POST /redfish/v1/SessionService/Sessions`) to avoid TLS + Basic Auth handshake overhead on every poll.
2. **Sharded Power & Health Sync:**
   - Track `next_sync_at` on `nodes`. Each replica runs a bounded worker pool (e.g., 30 workers) claiming due nodes via `WHERE maintenance = FALSE AND next_sync_at <= NOW() FOR UPDATE SKIP LOCKED LIMIT 50`. Across 3 replicas, syncing 1,000 iDRACs takes ~2–3 seconds.
3. **Avoid SNAT on OOB Traffic:**
   - Route `sarcastic` pod traffic directly to the OOB management VLAN (BGP pod CIDR or `hostNetwork: true`) instead of masquerading through a shared NAT gateway.

### 4.4 Zero-DHCP Provisioning (Immune to DHCP Storms)
- Because `sarcastic` uses **Redfish Virtual Media** (no PXE), provisioning already avoids TFTP/PXE DHCP chains.
- Embedding per-node static `network_data.json` (from Metal3 BMH / `PreprovisioningImage`) into the dynamic IPA boot ISO allows IPA to configure networking and call `/v1/lookup` with **zero DHCP dependency**, isolating bare-metal provisioning from Kea/DHCP storms caused by unaddressed BMC or DPU ports.

---

## 5. Incremental Migration Plan (v1 → v2 Swappable HA)

| Step | Scope | Code Impact |
| :--- | :--- | :--- |
| **1. Pool Redfish Transport & Sessions** | Reuse `http.Transport` + `X-Auth-Token` sessions; add Write → Verify read-back loops and Dell iDRAC `Manager.Reset` recovery. | `internal/bmc/redfish/` |
| **2. Unified River Workflows (`*sql.Tx`)** | Replace in-process `Engine` goroutines with River workers (`riversqlite` first so existing SQLite dev/CI stays zero-infra), using transactional `InsertTx`. | `internal/engine/`, `internal/workflow/`, `internal/store/` |
| **3. Swappable Postgres Store** | Add `internal/store/postgres` (`pgx/v5/stdlib` + `riverdatabasesql`, or `riverpgxv5`) behind `store.Store`, selectable via `--db sqlite://...` or `--db postgres://...`, plus sharded `SKIP LOCKED` power sync. | `internal/store/postgres/`, `cmd/sarcastic/` |
| **4. Stateless Media & S3 Backend** | Store small per-node `configdrive.iso` blobs in DB/S3; add S3/HTTP-cache image backend and `--max-concurrent-deploys`. | `internal/media/` |
| **5. Multi-Replica K8s Manifests & Ironic Importer** | Add `Deployment (replicas: 3)` + CloudNativePG `Cluster` manifest + `sarcastic migrate-from-ironic` importer for zero-reboot cutovers from OpenStack Ironic. | `deploy/k8s/`, `cmd/sarcastic/` |
