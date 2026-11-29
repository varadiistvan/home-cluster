/*
Copyright 2017 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package iscsi

import (
	"errors"
	"fmt"
	"os"
	osexec "os/exec"
	"strings"
	"syscall"
	"time"

	iscsiLib "github.com/kubernetes-csi/csi-driver-iscsi/pkg/iscsilib"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	klog "k8s.io/klog/v2"

	utilexec "k8s.io/utils/exec"
	"k8s.io/utils/mount"
)

type ISCSIUtil struct{}

func (util *ISCSIUtil) AttachDisk(b iscsiDiskMounter) (string, error) {
	if b.connector == nil {
		return "", fmt.Errorf("connector is nil")
	}

	connectAndPersist := func() (string, error) {
		devicePath, err := (*b.connector).Connect()
		if err != nil {
			return "", err
		}
		if devicePath == "" {
			return "", fmt.Errorf("connect reported success, but no path returned")
		}

		iscsiInfoPath := getIscsiInfoPath(b.VolName)
		if err := os.MkdirAll(stateDir(), 0o750); err != nil {
			klog.Errorf("failed to create iscsi state directory: %v", err)
			return "", fmt.Errorf("unable to create persistence directory")
		}
		if err := iscsiLib.PersistConnector(b.connector, iscsiInfoPath); err != nil {
			klog.Errorf("failed to persist connection info: %v, failing the publish request because persistence files are required for reliable Unpublish", err)
			return "", fmt.Errorf("unable to create persistence file for connection")
		}

		return devicePath, nil
	}

	devicePath, err := connectAndPersist()
	if err != nil {
		return "", err
	}

	// Mount device
	mntPath := b.targetPath
	notMnt, err := b.mounter.IsLikelyNotMountPoint(mntPath)
	if err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("heuristic determination of mount point failed:%v", err)
	}
	if !notMnt {
		if err := probeMountPath(mntPath, b.readOnly); err != nil {
			if !isIOError(err) {
				return "", fmt.Errorf("mounted path health check failed: %w", err)
			}
			klog.Warningf("iscsi: %s is mounted but returned I/O error, detaching stale session and remounting", mntPath)
			unmounter := iscsiDiskUnmounter{
				iscsiDisk: &iscsiDisk{VolName: b.VolName},
				mounter:   mount.New(""),
				exec:      utilexec.New(),
			}
			if err := util.DetachDisk(unmounter, mntPath); err != nil {
				return "", fmt.Errorf("failed to detach stale mount after I/O error: %w", err)
			}
			devicePath, err = connectAndPersist()
			if err != nil {
				return "", err
			}
		} else {
			klog.Infof("iscsi: %s already mounted", mntPath)
			return "", nil
		}
	} else if err := os.MkdirAll(mntPath, 0o750); err != nil {
		klog.Errorf("iscsi: failed to mkdir %s, error", mntPath)
		return "", err
	}

	notMnt, err = b.mounter.IsLikelyNotMountPoint(mntPath)
	if err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("heuristic determination of mount point failed:%v", err)
	}
	if !notMnt {
		klog.Infof("iscsi: %s already mounted", mntPath)
		return "", nil
	}

	var options []string

	if b.readOnly {
		options = append(options, "ro")
	} else {
		options = append(options, "rw")
	}
	options = append(options, b.mountOptions...)

	err = b.mounter.FormatAndMount(devicePath, mntPath, b.fsType, options)
	if err != nil {
		klog.Errorf("iscsi: failed to mount iscsi volume %s [%s] to %s, error %v", devicePath, b.fsType, mntPath, err)
	}

	return devicePath, err
}

// Seams for unit tests: DetachDisk reaches the host through these, so the stale-device path
// can be exercised without iscsiadm or a real iSCSI session.
var (
	connectorFromFile = iscsiLib.GetConnectorFromFile
	logoutByIQN       = bestEffortLogoutByIQN
)

// isDeviceGoneError reports whether err means "the device named in the connector state is not
// present anymore" rather than "something is wrong". lsblk exits 32 when none of the paths it
// was given exist and 64 when only some are missing, and unpublish passes a single path, so a
// stale name always yields 32 - which is why lsblk()'s non-strict tolerance
// (pkg/iscsilib/iscsi.go) never covers it.
func isDeviceGoneError(err error) bool {
	if err == nil {
		return false
	}
	var ee *osexec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode() == 32
	}
	return strings.Contains(err.Error(), "not a block device")
}

func (util *ISCSIUtil) DetachDisk(c iscsiDiskUnmounter, targetPath string) error {
	// If path doesn't exist, nothing to do.
	if pathExists, err := mount.PathExists(targetPath); err != nil {
		return fmt.Errorf("error checking if path exists: %v", err)
	} else if !pathExists {
		klog.Warningf("warning: Unmount skipped because path does not exist: %v", targetPath)
		return nil
	}

	// Get current ref count before unmount.
	_, cnt, err := mount.GetDeviceNameFromMount(c.mounter, targetPath)
	if err != nil {
		klog.Errorf("iscsi detach disk: failed to get device from mnt: %s\nError: %v", targetPath, err)
		return err
	}

	// Unmount (lazy on EBUSY).
	if err := c.mounter.Unmount(targetPath); err != nil {
		// "not mounted" or similar -> succeed
		if strings.Contains(err.Error(), "not mounted") ||
			errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOENT) {
			klog.Infof("Unmount skipped: %s not mounted", targetPath)
		} else if errors.Is(err, syscall.EBUSY) || strings.Contains(err.Error(), "device or resource busy") {
			_ = osexec.Command("umount", "-l", targetPath).Run()
		} else {
			klog.Errorf("iscsi detach disk: failed to unmount: %s\nError: %v", targetPath, err)
			return err
		}
	}

	// Wait briefly for refs to drop.
	for i := 0; i < 5 && cnt > 0; i++ {
		time.Sleep(1 * time.Second)
		_, cnt2, _ := mount.GetDeviceNameFromMount(c.mounter, targetPath)
		cnt = cnt2
	}

	// Try to load connector state (now persisted under /var/lib/iscsi-csi).
	iscsiInfoPath := getIscsiInfoPath(c.VolName)
	klog.Infof("loading ISCSI connection info from %s", iscsiInfoPath)
	connector, cerr := connectorFromFile(iscsiInfoPath)
	if cerr != nil {
		switch {
		case errors.Is(cerr, os.ErrNotExist):
			// Pod/plugin probably restarted and we lost the JSON.
			// Best-effort: logout & delete DB entry by IQN.
			klog.Warningf("connector state missing, attempting best-effort logout for %s", c.VolName)
			_ = logoutByIQN(c.VolName)
		case isDeviceGoneError(cerr):
			// The state file names a /dev/sdX that is no longer there. Drive letters are
			// assigned by the kernel and are not stable across a reboot or a rescan, so this
			// is not transient: the recorded name never becomes valid again. Nothing is left
			// to flush or delete, so log out by IQN (the stable identity, and the volume name
			// here) and let the unpublish succeed. Returning an error instead pins
			// node.status.volumesInUse forever - kubelet retries on a 2m backoff, the
			// VolumeAttachment is never deleted, and the volume can never attach on the node
			// where the pod actually runs.
			klog.Warningf("connector state for %s names a device that is gone (%v), logging out by IQN", c.VolName, cerr)
			if err := logoutByIQN(c.VolName); err != nil {
				klog.Errorf("iscsi detach disk: best-effort logout failed for %s: %v", c.VolName, err)
			}
		default:
			return status.Error(codes.Internal, cerr.Error())
		}
	} else {
		klog.Info("detaching ISCSI device")
		if err := connector.DisconnectVolume(); err != nil {
			klog.Errorf("iscsi detach disk: failed to disconnect volume Error: %v", err)
			return err
		}
		iscsiLib.Disconnect(connector.TargetIqn, connector.TargetPortals)
	}

	// Robust mountpoint cleanup (removes dir if safe).
	if err := mount.CleanupMountPoint(targetPath, c.mounter, false); err != nil {
		return fmt.Errorf("cleanup mountpoint failed: %w", err)
	}

	// Remove connector file (ignore if already gone).
	if err := os.Remove(iscsiInfoPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	klog.Info("successfully detached ISCSI device")
	return nil
}

func getIscsiInfoPath(volumeID string) string {
	return fmt.Sprintf("%s/iscsi-%s.json", stateDir(), volumeID)
}

func probeMountPath(targetPath string, readOnly bool) error {
	if readOnly {
		if _, err := os.ReadDir(targetPath); err != nil {
			return err
		}
		return nil
	}

	probePath := fmt.Sprintf("%s/.iscsi-csi-healthcheck", targetPath)
	if err := os.Mkdir(probePath, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if err := os.Remove(probePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func isIOError(err error) bool {
	return errors.Is(err, syscall.EIO) || strings.Contains(strings.ToLower(err.Error()), "input/output error")
}

func bestEffortLogoutByIQN(iqn string) error {
	// Enumerate all node records for this IQN and logout/delete.
	// iscsiadm -m node -T <iqn> prints entries for each portal.
	cmd := osexec.Command("iscsiadm", "-m", "node", "-T", iqn)
	out, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(string(out), "No records found") {
		return err
	}
	lines := strings.SplitSeq(string(out), "\n")
	for ln := range lines {
		// lines typically contain: <ip>:<port>,<tpgt> <iqn>
		fields := strings.Fields(strings.TrimSpace(ln))
		if len(fields) < 1 {
			continue
		}
		portal := strings.Split(fields[0], ",")[0]
		_ = osexec.Command("iscsiadm", "-m", "node", "-T", iqn, "-p", portal, "-u").Run()
	}
	// Delete the node db entry for IQN
	_ = osexec.Command("iscsiadm", "-m", "node", "-T", iqn, "-o", "delete").Run()
	return nil
}
