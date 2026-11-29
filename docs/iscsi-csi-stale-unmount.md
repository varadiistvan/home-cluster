# iSCSI CSI: stale `/dev/sdX` makes `NodeUnpublishVolume` fail forever

Hit on 2026-11-29 during the Talos v1.14.7 roll. Cost ~40 minutes and left the
Postgres cluster with no replicas until it was cleared.

Driver: `harbor.stevevaradi.me/stevevaradi/csi-driver-iscsi:v2.14.0`, a fork of
`github.com/kubernetes-csi/csi-driver-iscsi` vendored at
`self-built/images/csi-driver-iscsi/`. Line numbers below are that tree.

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

The teardown path is `NodeUnpublishVolume` — `NodeStageVolume`/`NodeUnstageVolume` are
deliberate no-ops in this fork (`pkg/iscsi/nodeserver.go:85-91`), so all of it happens in
`DetachDisk`:

```
nodeserver.go:78    iscsiutil.DetachDisk(*diskUnmounter, targetPath)
iscsi_util.go:170   iscsiLib.GetConnectorFromFile(iscsiInfoPath)
iscsi.go:696        GetSCSIDevices([]string{c.MountTargetDevice.GetPath()}, false)
iscsi.go:499        lsblk(devicePaths, strict=false)
```

The connector state persisted at `/var/lib/iscsi-csi/iscsi-iqn.<vol>.json` stores the device
**by kernel-assigned name**:

```go
// pkg/iscsilib/iscsi.go:76-86
MountTargetDevice *Device  `json:"mount_target_device"`
Devices           []Device `json:"devices"`

// pkg/iscsilib/iscsi.go:59-66, 765-771
type Device struct { Name string; Hctl string; … }   // Name == "sdb"
func (d *Device) GetPath() string { return filepath.Join("/dev", d.Name) }
```

iSCSI drive letters are not stable across a reboot or rescan — p3 came back with `sdd`/`sde`
where the file still said `sdb`/`sdc`. `GetConnectorFromFile` re-validates that path with
`lsblk`, which fails:

```go
// pkg/iscsilib/iscsi.go:534-538
if ee, ok := err.(*exec.ExitError); ok {
    if strict || ee.ExitCode() != 64 {   // tolerate only *partial* results
        return nil, err
    }
}
```

`lsblk` exits **64** when *some* of the named devices exist and **32** when *none* do. Unpublish
passes exactly one path, so a stale name always produces 32, never 64 — the non-strict tolerance
cannot fire. `GetConnectorFromFile` returns the error, and `DetachDisk` turns anything that is not
`os.ErrNotExist` into a permanent gRPC failure:

```go
// pkg/iscsi/iscsi_util.go:170-179
connector, cerr := iscsiLib.GetConnectorFromFile(iscsiInfoPath)
if cerr != nil {
    if errors.Is(cerr, os.ErrNotExist) {
        _ = bestEffortLogoutByIQN(c.VolName)      // escape hatch: only for a *missing* file
    } else {
        return status.Error(codes.Internal, cerr.Error())   // <-- stale device lands here
    }
}
```

Observed as:

```
iscsi_util.go:151  Unmount skipped: …/pvc-…/mount not found
iscsi_util.go:169  loading ISCSI connection info from /var/lib/iscsi-csi/iscsi-iqn.pvc-….json
iscsi.go:501       An error occurred while looking info about SCSI devices: lsblk: /dev/sdc: not a block device
utils.go:67        GRPC error: code = Internal … lsblk: /dev/sdb: not a block device (exit status 32)
```

The failure is permanent because the recorded name never becomes valid again.

Consequences cascade:

- kubelet: `UnmountVolume.TearDown failed … No retries permitted until … (durationBeforeRetry 2m2s)`
  — retried forever, never succeeds.
- `node.status.volumesInUse` on the old node keeps the volume, so the attach/detach controller
  never deletes the `VolumeAttachment`.
- The new node therefore cannot attach the RWO volume → `Multi-Attach error`.
- The CNPG replica can't start → PDB allows 0 disruptions → tuppr can't drain the next node.

The same bug also disables the fork's own self-healing: `AttachDisk` calls `DetachDisk` to drop a
session that returned I/O errors before reconnecting (`pkg/iscsi/iscsi_util.go:79-92`), and that
call fails the same way.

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
  python3 -c "import json;d=json.load(open('/var/lib/iscsi-csi/iscsi-iqn.pvc-<hash>.json'));print(d['mount_target_device'], d['target_iqn'], d['lun'])"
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

## Proper fix

The stable identity of a volume is IQN + portal + LUN, all of which are already in the connector
file. `Name` and `Hctl` are both kernel-assigned and both change across reboots, so neither can be
the key.

1. **Stop failing on a vanished device.** In `DetachDisk` (`pkg/iscsi/iscsi_util.go:170-179`), any
   `GetConnectorFromFile` failure after the target is confirmed unmounted should fall through to
   the existing `bestEffortLogoutByIQN(c.VolName)` and then remove the JSON — the same treatment
   `os.ErrNotExist` already gets. This alone removes the deadlock.
2. **Re-resolve instead of trusting the name.** Before `DisconnectVolume`, map the IQN back to the
   current device: `/sys/class/iscsi_session/session*/targetname` → `att_hostt`/`hostN` →
   `/sys/class/scsi_host/hostN/*/target*:*:*:<lun>/block/*`. Overwrite `MountTargetDevice.Name`
   with what is actually there, so `RemoveSCSIDevices` removes the right disk.
3. **Widen the tolerance.** `lsblk()` (`pkg/iscsilib/iscsi.go:534`) should treat exit 32 as "device
   absent" for callers that only need to disconnect, rather than as a hard error.
4. **Let the reaper act.** `iscsi-attach-reaper` correctly identified both incidents and then
   deliberately did nothing (`dry-run=true`, 1800 s grace).

## Why this keeps happening during upgrades

Any node reboot can move the letters, and a Talos roll reboots every node. Each CNPG instance
eviction then depends on a clean unpublish on the node that is about to be upgraded. So the roll is
effectively serialized behind this bug: fix it in the driver and the whole class of stall goes
away.
