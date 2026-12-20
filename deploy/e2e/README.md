# Virtual Bare-Metal E2E Harness (`sushy-tools` + Metal3 BMO)

This harness validates `sarcastic` against unmodified upstream Metal3 Bare Metal Operator (BMO `v0.15` / `main`) using Redfish Virtual Media.

## Components
1. **Virtual BMC (`sushy-tools`):** Emulates Redfish + Virtual Media backed by local QEMU/libvirt VMs (or static mock mode for fast CI runs).
2. **`sarcastic`:** Runs on `:6385` with Basic Auth matching BMO's `ironic-credentials` Secret.
3. **Upstream Metal3 BMO:** Deployed in a `kind` cluster configured with:
   - `IRONIC_ENDPOINT=http://<host-ip>:6385/v1/`
   - `DEPLOY_KERNEL_URL` / `DEPLOY_RAMDISK_URL` pointing at upstream IPA images (for Phase 3+).

## Planned Automated CI Matrix
- **Contract Suite (`test/contract`):** Runs `gophercloud/v2/openstack/baremetal/v1` client calls directly against `sarcastic` (nodes, ports, microversions `1.89`–`1.110`, vmedia, bios, firmware, raid).
- **OEM Fixtures (`internal/bmc/redfish/idrac`):** Replays recorded Dell iDRAC9 & iDRAC10 Redfish responses (LC Jobs, BiosRegistry, UpdateService DUPs, PERC Storage).
- **Live E2E (`test/e2e`):** Registers a `BareMetalHost` (`redfish-virtualmedia://` / `idrac-redfish://`), inspects, provisions `live-iso` and disk images, exercises `DataImage` & `HostFirmwareSettings`, and deprovisions.
