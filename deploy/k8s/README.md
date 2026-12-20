# Deploying `sarcastic` as a Drop-In Replacement for Ironic in Metal3

1. **Build & push the container image:**
   ```bash
   docker build -f deploy/Containerfile -t ghcr.io/sarcastic-metal/sarcastic:latest .
   docker push ghcr.io/sarcastic-metal/sarcastic:latest
   ```

2. **Deploy `sarcastic`:**
   Update `SARCASTIC_API_URL`, `SARCASTIC_MEDIA_BASE_URL` (reachable from your Dell iDRAC BMCs and bare-metal provisioning network), and `ironic-credentials` in `deploy/k8s/sarcastic.yaml`, then apply:
   ```bash
   kubectl apply -f deploy/k8s/sarcastic.yaml
   ```

3. **Point Metal3 Bare Metal Operator (BMO `v0.14` / `v0.15` / `main`) at `sarcastic`:**
   Configure BMO's `ironic` ConfigMap / environment:
   ```yaml
   IRONIC_ENDPOINT: http://sarcastic.baremetal-operator-system.svc.cluster.local:6385/v1/
   IRONIC_CACERT_FILE: "" # or mount TLS CA if --tls-cert/--tls-key are enabled
   ```
   Ensure BMO mounts the same `ironic-credentials` Secret for HTTP Basic Auth.

4. **Create a Dell PowerEdge `BareMetalHost`:**
   ```yaml
   apiVersion: metal3.io/v1alpha1
   kind: BareMetalHost
   metadata:
     name: dell-r650-01
     namespace: baremetal-operator-system
   spec:
     online: true
     bootMACAddress: aa:bb:cc:dd:ee:01
     bmc:
       address: idrac-redfish://10.0.0.10/redfish/v1/Systems/System.Embedded.1
       credentialsName: dell-r650-01-bmc-secret
       disableCertificateVerification: true
   ```
