# Metal3 BMO ↔ Ironic v1 Wire Contract

This document tracks the exact OpenStack Ironic v1 HTTP API surface, microversions, error envelopes, and Dell iDRAC Redfish behaviors required for drop-in compatibility with Metal3 Bare Metal Operator (`v0.14` / `v0.15` / `main`).

## 1. Microversion Negotiation

BMO discovers supported API microversions via `GET /` and `GET /v1`, then sends one of:
- `X-OpenStack-Ironic-API-Version: <major>.<minor>`
- `OpenStack-API-Version: baremetal <major>.<minor>`

Responses MUST echo `X-OpenStack-Ironic-API-Version` and `OpenStack-API-Version` (and return `406 Not Acceptable` if the requested version is outside `[min_version, max_version]`).

| Microversion | BMO Capability | Implementation Phase |
| :--- | :--- | :---: |
| `1.89` (Required floor) | `POST/DELETE /v1/nodes/{id}/vmedia` (`DataImage`) + baseline BMO | Phase 2 |
| `1.93` | `GET /v1/nodes/{id}/vmedia` | Phase 2 |
| `1.95` | `disable_power_off` node field | Phase 2 |
| `1.109` | Node `health` field (`OK`, `Warning`, `Critical`, `None`) | Phase 2/4 |
| `1.110` | `abort` during `DEPLOYWAIT` | Phase 3 |

## 2. Error Envelope Format (Gophercloud Requirement)

Gophercloud parses Ironic errors expecting `error_message` to be a **JSON-encoded string** containing `faultstring` and `faultcode`:

```json
{
  "error_message": "{\"faultcode\": \"Client\", \"faultstring\": \"Node not found\", \"debuginfo\": null}"
}
```

## 3. Required REST Endpoints

### Discovery & Health
- `GET /` — API versions list
- `GET /v1` — v1 version object (`min_version`, `max_version`) and resource links
- `GET /healthz` — Kubernetes liveness/readiness probe

### Nodes & Ports
- `GET /v1/nodes`, `GET /v1/nodes/detail` (supports `?fields=`, `?provision_state=`, `?maintenance=`, `?marker=`, `?limit=`)
- `POST /v1/nodes`
- `GET /v1/nodes/{id}` (lookup by UUID or Name)
- `PATCH /v1/nodes/{id}` (RFC 6902 JSON Patch array: `add`, `replace`, `remove`)
- `DELETE /v1/nodes/{id}`
- `GET /v1/nodes/{id}/validate`
- `PUT /v1/nodes/{id}/maintenance`, `DELETE /v1/nodes/{id}/maintenance`
- `GET /v1/ports`, `POST /v1/ports`, `GET /v1/nodes/{id}/ports`, `PATCH /v1/ports/{id}`, `DELETE /v1/ports/{id}`

### Power, Provisioning & Boot
- `PUT /v1/nodes/{id}/states/power` (`target`: `power on`, `power off`, `rebooting`, `soft power off`, `soft rebooting`)
- `PUT /v1/nodes/{id}/states/provision` (`target`: `manage`, `provide`, `inspect`, `clean`, `active`, `deleted`, `abort`, `service`, `adopt`; optional `configdrive`, `clean_steps`, `deploy_steps`, `service_steps`)
- `GET /v1/nodes/{id}/boot_device`, `PUT /v1/nodes/{id}/boot_device`

### Virtual Media, Inspection, BIOS, Firmware & RAID
- `GET/POST/DELETE /v1/nodes/{id}/vmedia`
- `GET /v1/nodes/{id}/inventory`
- `GET /v1/nodes/{id}/bios`, `GET /v1/nodes/{id}/bios/{setting}`
- `GET /v1/nodes/{id}/firmware`
- `PUT /v1/nodes/{id}/states/raid`

### IPA Ramdisk Callbacks
- `POST /v1/lookup`
- `POST /v1/heartbeat/{uuid}`
- `POST /v1/continue_inspection`

## 4. Dell iDRAC (Tier-1) Redfish Notes
- **Driver / BMC URLs:** `idrac-redfish://`, `redfish-virtualmedia://`, `redfish://` (Ironic driver names `idrac`, `redfish`).
- **Lifecycle Controller Jobs:** `/redfish/v1/Managers/iDRAC.Embedded.1/Jobs` must be created, rebooted, and polled for BIOS settings, PERC RAID, and DUP firmware updates. Stale pending jobs must be cleared before scheduling new ones.
- **Virtual Media:** `/redfish/v1/Managers/iDRAC.Embedded.1/VirtualMedia/CD` (and `RemovableDisk` for secondary `DataImage`).
- **BIOS Registry:** `/redfish/v1/Systems/System.Embedded.1/Bios` + Registry for `FirmwareSchema` metadata; patch `/Bios/Settings` with `@Redfish.SettingsApplyTime: OnReset`.
- **Firmware Updates:** `/redfish/v1/UpdateService/FirmwareInventory` + `SimpleUpdate` staging `.EXE` DUPs via `sarcastic` HTTPS media server.
- **Hardware Health:** `/redfish/v1/Systems/System.Embedded.1` `Status.HealthRollup` -> node `health`.
