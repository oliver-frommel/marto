# Deploying `sarcastic` as a Drop-In Replacement for Ironic in Metal3

## Option A: Single-Node SQLite + River (Dev / Lab / Edge)
```bash
kubectl apply -f deploy/k8s/sarcastic.yaml
```

## Option B: Multi-Replica HA (100–1,000+ Servers, CloudNativePG + River)
1. Install [CloudNativePG](https://cloudnative-pg.io/) in the management cluster and create the 3-node PostgreSQL HA cluster:
   ```bash
   kubectl apply -f deploy/k8s/ha/postgres-cnpg.yaml
   ```
2. Deploy 3 stateless `sarcastic` replicas (per-node `configdrive.iso` & `boot.iso` are stored in Postgres and served statelessly with HTTP Range support by every replica):
   ```bash
   kubectl apply -f deploy/k8s/ha/sarcastic-ha.yaml
   ```
   *(For 100–1,000 Dell iDRACs, route `sarcastic` pod traffic directly to the OOB VLAN without SNAT, and serve large OS/IPA images from S3/MinIO or an HTTP cache.)*

---

## Zero-Reboot Migration from Existing OpenStack Ironic
1. Pause Metal3 BMO reconciliation (`kubectl scale deploy/baremetal-operator-controller-manager --replicas=0`).
2. Import live nodes, ports, inventories, BIOS, and firmware into `sarcastic`:
   ```bash
   sarcastic migrate-from-ironic \
     --ironic-url https://old-ironic:6385 \
     --ironic-user metal3 --ironic-pass "$IRONIC_PASS" \
     --db postgres://sarcastic:...@sarcastic-pg-rw:5432/sarcastic
   ```
3. Point BMO's `IRONIC_ENDPOINT` at `http(s)://sarcastic.baremetal-operator-system.svc.cluster.local:6385/v1/` and scale BMO back to `1`.
4. BMO reconciles every `BareMetalHost` against the imported `active` node UUIDs without rebooting running servers.

## Upgrading `sarcastic` SQLite → PostgreSQL HA
```bash
sarcastic db-migrate \
  --from sqlite:///data/sarcastic.db \
  --to postgres://sarcastic:...@sarcastic-pg-rw:5432/sarcastic
```
