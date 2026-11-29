# iSCSI CSI: stale `/dev/sdX` makes NodeUnstageVolume fail forever

Hit on 2026-11-29 during the Talos v1.14.7 roll. Cost ~40 minutes and left the
Postgres cluster with no replicas until it was cleared.

## Symptom chain

It never looks like a storage problem from the top:

1. tuppr stalls, repeating `Failed to drain node … Cannot evict pod storage/pg-cnpg-N:
   Cannot evict pod as it would violate the pod's disruption budget.`
2. CNPG cluster sits at `2/3`, `disruptionsAllowed=0` on both `pg-cnpg` and
   `pg-cnpg-primary`.
3. The recreated CNPG instance pod is stuck `Init:0/2` on its new node with
   `FailedAttachVolume … Multi-Attach error for volume "pvc-…"`.
4. `iscsi-attach-reaper` logs the truth but does not act (it runs `dry-run=true`):
   `node p3 still reports iqn.pvc-… in volumesInUse with no consuming pod; extending grace to 1800s`

## Root cause

`iscsi.stevevaradi.me` driver, `NodeUnstageVolume`:

```
iscsi_util.go:151  Unmount skipped: /var/lib/kubelet/pods/<uid>/volumes/kubernetes.io~csi/pvc-…/mount not found
iscsi_util.go:169  loading ISCSI connection info from /var/lib/iscsi-csi/iscsi-iqn.pvc-….json
iscsi.go:501       An error occurred while looking info about SCSI devices: lsblk: /dev/sdc: not a block device
utils.go:67        GRPC error: code = Internal … lsblk: /dev/sdb: not a block device (exit status 32)
```

The driver resolves the device from a **`/dev/sdX` name recorded in its own JSON state**
(`/var/lib/iscsi-csi/iscsi-iqn.<vol>.json`). iSCSI drive letters are not stable across a node
reboot or a rescan — p3 came back with `sdd`/`sde` where the file still said `sdb`/`sdc`. `lsblk`
exits 32, the driver returns `Internal`, and the failure is permanent because the recorded name
never becomes valid again.

Consequences cascade:

- kubelet: `UnmountVolume.TearDown failed … No retries permitted until … (durationBeforeRetry 2m2s)`
  — retried forever, never succeeds.
- `node.status.volumesInUse` on the old node keeps the volume, so the attach/detach controller
  never deletes the `VolumeAttachment`.
- The new node therefore cannot attach the RWO volume → `Multi-Attach error`.
- The CNPG replica can't start → PDB allows 0 disruptions → tuppr can't drain the next node.

## Diagnose

```sh
# 1. which node still claims it
kubectl get node <old-node> -o jsonpath='{.status.volumesInUse}' | tr ',' '\n' | grep <pv-hash>

# 2. the attachment that will not go away
kubectl get volumeattachment | grep <pv-hash>          # note the NODE column

# 3. what the driver actually says (the lsblk line is the signature)
kubectl -n storage logs <iscsi-csi-node-pod-on-that-node> -c iscsi-plugin --tail=200 | grep -i lsblk

# 4. prove the recorded name is stale
kubectl -n storage exec <iscsi-csi-node-pod> -c iscsi-plugin -- ls /sys/block | tr '\n' ' '
kubectl -n storage exec <iscsi-csi-node-pod> -c iscsi-plugin -- \
  cat /var/lib/iscsi-csi/iscsi-iqn.pvc-<hash>.json
```

Do **not** just delete the `VolumeAttachment`: kubelet still reports the volume in use, so the
attach/detach controller will re-create it, and if the old node still has the iSCSI session open
you get a genuine dual-attach.

## Remedy that worked

Reboot the node holding the stale state. It clears kubelet's volume manager, the dead iSCSI
sessions, and the driver's stale device names in one step:

```sh
talosctl -n <node-ip> reboot
```

Within a minute: `volumesInUse` empties, the stale `VolumeAttachment` is replaced by one pointing
at the node where the pod actually runs, the pod attaches and starts, CNPG returns to `3/3`,
`disruptionsAllowed` goes back to 1, and tuppr resumes on its own.

`talosctl restart kubelet` is **not** an option — kubelet is a Talos service, not a container
(`error: container "kubelet" not found`).

## Proper fix (still to do)

In the driver's unstage path, a missing device must be treated as *already detached*, not as an
error:

- resolve by session/IQN (`iscsiadm -m session` + the `/sys/class/iscsi_session/*/` mapping) rather
  than by a persisted `/dev/sdX`;
- if `lsblk` reports "not a block device", log and return OK;
- and consider having `iscsi-attach-reaper` act on its own finding instead of running
  `dry-run=true` with a 1800 s grace.

## Why this keeps happening during upgrades

Any node reboot can move the letters, and a Talos roll reboots every node. Each CNPG instance
eviction then depends on a clean unstage on the node that is about to be upgraded. So the roll is
effectively serialized behind this bug: fix it in the driver and the whole class of stall goes
away.
