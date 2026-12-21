#!/usr/bin/env bash
set -euo pipefail

# Spins up a local kind cluster running unmodified upstream Metal3 Bare Metal Operator (BMO)
# wired directly to marto + PostgreSQL 16 + idrac-sim (or sushy-tools) on macOS/Linux.
#
# Prerequisites: docker, kind, kubectl, go

CLUSTER_NAME="${CLUSTER_NAME:-marto-e2e}"
BMO_REF="${BMO_REF:-release-0.15}"
PG_CONTAINER="marto-e2e-pg"

echo "==> 1. Building marto and idrac-sim..."
make build build-sim

echo "==> 2. Starting PostgreSQL 16 container (${PG_CONTAINER})..."
docker rm -f "${PG_CONTAINER}" >/dev/null 2>&1 || true
docker run -d --name "${PG_CONTAINER}" \
  -e POSTGRES_USER=marto \
  -e POSTGRES_PASSWORD=marto \
  -e POSTGRES_DB=marto \
  -p 5432:5432 \
  postgres:16 >/dev/null

until docker exec "${PG_CONTAINER}" pg_isready -U marto >/dev/null 2>&1; do
  sleep 1
done

echo "==> 3. Starting idrac-sim (:8443) and marto (:6385 backed by Postgres + River)..."
./bin/idrac-sim --listen :8443 >/tmp/marto-idrac-sim.log 2>&1 &
SIM_PID=$!
./bin/marto \
  --listen :6385 \
  --db "postgres://marto:marto@localhost:5432/marto?sslmode=disable" \
  --basic-auth-user metal3 \
  --basic-auth-pass marto-secret \
  --api-url "http://host.docker.internal:6385" \
  --media-base-url "http://host.docker.internal:6385/media" \
  >/tmp/marto-server.log 2>&1 &
MARTO_PID=$!

cleanup() {
  echo "==> Cleaning up background processes..."
  kill "${MARTO_PID}" "${SIM_PID}" 2>/dev/null || true
}
trap cleanup EXIT

until curl -sf http://localhost:6385/healthz >/dev/null; do
  sleep 1
done

echo "==> 4. Creating kind cluster (${CLUSTER_NAME})..."
if ! kind get clusters | grep -qx "${CLUSTER_NAME}"; then
  kind create cluster --name "${CLUSTER_NAME}"
fi

echo "==> 5. Installing upstream Metal3 BMO CRDs & controller (${BMO_REF})..."
kubectl apply -k "https://github.com/metal3-io/baremetal-operator/config/default?ref=${BMO_REF}"

kubectl -n baremetal-operator-system create secret generic ironic-credentials \
  --from-literal=username=metal3 \
  --from-literal=password=marto-secret \
  --dry-run=client -o yaml | kubectl apply -f -

kubectl -n baremetal-operator-system set env deployment/baremetal-operator-controller-manager \
  IRONIC_ENDPOINT="http://host.docker.internal:6385/v1/" \
  DEPLOY_KERNEL_URL="http://host.docker.internal:6385/media/ipa.kernel" \
  DEPLOY_RAMDISK_URL="http://host.docker.internal:6385/media/ipa.initramfs"

echo "==> 6. Applying sample BareMetalHost & HostFirmwareSettings..."
kubectl apply -f deploy/e2e/bmh-sample.yaml

echo "==> Ready! Watch BMO reconcile against marto:"
echo "    kubectl -n baremetal-operator-system get bmh,hfs -w"
echo "    Logs: /tmp/marto-server.log & /tmp/marto-idrac-sim.log"
echo "    Press Ctrl+C to stop marto and idrac-sim."
wait
