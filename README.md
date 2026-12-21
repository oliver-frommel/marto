# marto

A single-binary Go drop-in replacement for OpenStack Ironic tailored for [Metal3](https://metal3.io/).

## Design Goals

- **Drop-in Metal3 compatibility:** Implements the OpenStack Ironic v1 REST API surface (microversions `1.89`–`1.110`) consumed by unmodified upstream Metal3 Bare Metal Operator (BMO `v0.14` / `v0.15` / `main`) via Gophercloud v2.
- **Redfish + Virtual Media first:** Pure Layer-3 HTTPS bare-metal provisioning—no IPMI, PXE/iPXE, TFTP, or DHCP/dnsmasq required.
- **Dell iDRAC Tier-1 support:** First-class Redfish OEM quirks layer for Dell PowerEdge (iDRAC9/iDRAC10), including Lifecycle Controller job queues, BIOS registries, DUP firmware updates, and PERC hardware RAID.
- **Full Metal3 CRD parity:** Supports `BareMetalHost`, `HardwareData`, `DataImage`, `HostFirmwareSettings`, `HostFirmwareComponents`, RAID, hardware health (`1.109`), servicing, and deploy abort (`1.110`).
- **Pragmatic ramdisk path:** Works with both upstream Ironic Python Agent (IPA) **and** our built-in static Go ramdisk agent (`cmd/marto-agent`, ~6 MB static binary inside a ~25 MB initramfs via `deploy/ramdisk/Containerfile.initramfs`).

## Quick Start

```bash
make all
# Single-node SQLite + River durable workflows:
./bin/marto --listen :6385 --db sqlite://marto.db
# Multi-replica HA PostgreSQL + River durable workflows:
./bin/marto --listen :6385 --db postgres://marto:secret@pg-rw:5432/marto --max-concurrent-deploys 50
# Zero-reboot import from live OpenStack Ironic:
./bin/marto migrate-from-ironic --ironic-url https://ironic:6385 --db postgres://...
# Upgrade SQLite -> PostgreSQL HA:
./bin/marto db-migrate --from sqlite://marto.db --to postgres://...
```

Key endpoints:
- `GET /v1` — Ironic v1 API version discovery (`1.1`–`1.110`)
- `GET /v1/nodes`, `POST /v1/nodes`, `PATCH /v1/nodes/{id}`, `PUT /v1/nodes/{id}/states/{power,provision,raid}`, `GET/POST/DELETE /v1/nodes/{id}/vmedia`, `GET /v1/nodes/{id}/{inventory,bios,firmware}`
- `GET /healthz` — Liveness/readiness probe
- `GET /metrics` — Prometheus exposition metrics

## Architecture

- `cmd/marto` — Single binary control-plane entrypoint (`--listen`, `--db`, `--basic-auth-user/pass`, `--power-sync-interval`, `--max-concurrent-deploys`, `migrate-from-ironic`, `db-migrate`).
- `cmd/marto-agent` — Native static Go ramdisk agent replacing IPA (`internal/ramdisk`: `/sys` & `/proc` inventory, root-device hints, disk metadata wipe, streaming gzip/raw image writer, configdrive writer, UEFI/GRUB bootloader).
- `internal/domain` — Bare-metal domain models and Ironic provision state machine (`fsm.go`).
- `internal/engine` — Core node FSM orchestrator, per-node locking, swappable `Dispatcher` seam, sharded concurrent power/health sync, and BIOS/Firmware/RAID step orchestration.
- `internal/workflow` — Swappable River durable workflow engine (`riversqlite` for SQLite, `riverdatabasesql` for PostgreSQL HA) with automatic schema migrations, per-node uniqueness, and job cancellation.
- `internal/api/ironic` — Ironic v1 REST adapter, microversion negotiation, Basic Auth, RFC 6902 JSON Patch, and WSME/Pecan `error_message` envelopes.
- `internal/store` — Storage interface (`store.Store` / `store.SQLBacked` / `store.SyncClaimer`) with pure-Go SQLite WAL (`internal/store/sqlite`), PostgreSQL HA (`internal/store/postgres` via `pgx/v5`), and ephemeral in-memory (`internal/store/memory`) implementations.
- `internal/bmc` — BMC driver interface, deterministic mock driver (`internal/bmc/mock`), and Dell iDRAC Redfish quirks (`internal/bmc/redfish/idrac`).
- `internal/agent` — Ramdisk agent client interface decoupling IPA from a future native Go agent.
- `internal/media` — Virtual media HTTPS serving, image cache, ISO9660 configdrive, and dynamic IPA boot ISO interfaces.
- `internal/telemetry` — Zero-dependency Prometheus `/metrics` collector.
- `test/contract` — Wire-compatibility contract tests running real upstream `gophercloud/v2` clients against `marto` + SQLite WAL.
- `docs/bmo-api-contract.md` — Audited BMO / Gophercloud wire-contract reference.
