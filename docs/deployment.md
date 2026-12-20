# Deployment Guide (DRAFT)

How to build, install and verify the HostUp CSI driver. Everything lives in
the `kube-system` namespace under the `csi.hostup.se` driver name.

## Prerequisites

- **Kubernetes ≥ 1.34.** The sidecar pins in `deploy/` require it
  (external-provisioner v6 documents a 1.34 minimum); the manifests
  themselves use only `storage.k8s.io/v1` and `apps/v1`.
  **Support policy:** this driver targets the newest stable Kubernetes
  minor; the documented minimum will not be raised within a driver
  minor series (every v0.1.x runs on ≥ 1.34), and may only be raised in
  a driver minor/major bump with an explicit changelog entry.
- **HostUp account** with Cloud VPS (pay-as-you-go) enabled. Volumes attach
  only to pay-as-you-go Cloud VPSes.
- **Two HostUp API keys** (controller and node) with scopes `read:vm`,
  `write:storage` and `write:vm`. The rate limit (~300 requests / 5 min) is
  **per key**, so separate keys give each component its own allowance.
  Treat keys as powerful credentials: store them in Kubernetes Secrets and
  never commit or log them.
- **Container engine** (docker or podman) and push access to the image
  registry you choose (manifests default to
  `ghcr.io/snugmo/csi-driver-hostup`).

## 1. Build and push the image

```sh
make image VERSION=v0.1.0
# retag/push with your engine, e.g.:
docker push ghcr.io/snugmo/csi-driver-hostup:v0.1.0
```

The image carries the tools the node plugin shells out to
(`blkid`, `mkfs.ext4`/`mkfs.xfs`, `mount`, `umount`) — see `Containerfile`.

## 2. Configure secrets and the node→VPS mapping

```sh
# Replace the example files' placeholders first, or create directly:
kubectl -n kube-system create secret generic csi-hostup-controller-key \
  --from-literal=HOSTUP_API_KEY=<controller key>
kubectl -n kube-system create secret generic csi-hostup-node-key \
  --from-literal=HOSTUP_API_KEY=<node key>
```

Edit `deploy/configmap.example.yaml` so `HOSTUP_NODE_VPS` maps your
Kubernetes node names (as shown by `kubectl get nodes`) to HostUp VPS IDs
(`vps_…`, visible in the cloud.hostup.se control panel or
`GET /api/v2/vps`), then apply it. `HOSTUP_VPS_ID` is an optional
single-node fallback.

## 3. Install

```sh
kubectl apply -f deploy/rbac.yaml
kubectl apply -f deploy/csidriver.yaml
kubectl apply -f deploy/configmap.example.yaml   # after editing
kubectl apply -f deploy/controller.yaml
kubectl apply -f deploy/node.yaml
```

## 4. Verify

```sh
kubectl get csidriver csi.hostup.se
kubectl -n kube-system get pods -l app=csi-hostup-controller
kubectl -n kube-system get pods -l app=csi-hostup-node
# The hostname topology must be visible per node (WaitForFirstConsumer
# depends on it):
kubectl get csinode <node> -o jsonpath='{.drivers[?(@.name=="csi.hostup.se")].topology}'
kubectl describe csinode <node> | grep -A3 csi.hostup.se
```

Then exercise a PVC:

```sh
kubectl apply -f deploy/storageclass.yaml
cat <<'EOF' | kubectl apply -f -
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: hostup-test
spec:
  storageClassName: csi-hostup
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: 20Gi
---
apiVersion: v1
kind: Pod
metadata:
  name: hostup-test
spec:
  containers:
    - name: writer
      image: busybox
      command: ["sh", "-c", "echo hello > /data/test && sleep 3600"]
      volumeMounts:
        - name: data
          mountPath: /data
  volumes:
    - name: data
      persistentVolumeClaim:
        claimName: hostup-test
EOF
```

The volume appears in the HostUp panel as attached to the scheduled node's
VPS. Deleting the PVC (with the pod gone) deletes the HostUp volume.

## Troubleshooting

| Symptom | Likely cause |
|---|---|
| `CreateVolume` fails with `InvalidArgument` about the target VPS | `HOSTUP_NODE_VPS` has no entry for the scheduled node's name (must match `kubectl get nodes` exactly), or `HOSTUP_VPS_ID` is unset |
| Provisioning fails with a quota/limit error (`disk_limit_exceeded`, `cloud_access_disabled`) | Account disk allowance exhausted or Cloud VPS not enabled; check `GET /api/v2/vps/{id}/storage-quota` |
| Repeated 429s / slow provisioning | Rate limit (300 req / 5 min per key); verify controller and node use **separate** keys |
| `NodeStageVolume` times out waiting for the device | Hotplug delay; the documented HostUp remedy is a VPS restart. Check the by-id symlink pattern `/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_drive-scsi{N}` inside the node pod |
| `FailedPrecondition`: no free disk slot | A VPS takes at most 6 volume disks (`scsi1`–`scsi6`); detach unused volumes first |
| Driver pods `CrashLoopBackOff` with `HOSTUP_API_KEY must be set` | Secret missing or wrong key name (`HOSTUP_API_KEY` inside the Secret) |

## Known limitations (v0.1)

- Filesystem (ext4/xfs) RWO volumes only; no raw block, no RWX.
- No volume expansion (`allowVolumeExpansion: false`); deferred fast
  follow-up after v0.1.
- No snapshots or clones (not offered by the HostUp API).
- Cross-node moves are refused by the controller (the volume must be
  unpublished first; standard CSI ordering guarantees this).