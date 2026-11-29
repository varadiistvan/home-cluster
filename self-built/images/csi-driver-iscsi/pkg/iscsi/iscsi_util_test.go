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
	"testing"

	iscsiLib "github.com/kubernetes-csi/csi-driver-iscsi/pkg/iscsilib"
	utilexec "k8s.io/utils/exec"
	"k8s.io/utils/mount"
)

// exitError runs a shell that exits with code, so the test gets a real *osexec.ExitError
// instead of a hand-built one that lsblk() would not produce.
func exitError(t *testing.T, code int) error {
	t.Helper()

	err := osexec.Command("sh", "-c", fmt.Sprintf("exit %d", code)).Run()
	var ee *osexec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("want *exec.ExitError, got %T (%v)", err, err)
	}
	if ee.ExitCode() != code {
		t.Fatalf("exit code %d, want %d", ee.ExitCode(), code)
	}

	return err
}

// lsblk wraps its stderr around the ExitError, the same way pkg/iscsilib does.
func wrapLsblk(err error) error {
	return fmt.Errorf("lsblk: /dev/sdb: not a block device, (%w)", err)
}

func TestIsDeviceGoneError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"none of the given paths exist", wrapLsblk(exitError(t, 32)), true},
		{"some of the given paths exist", wrapLsblk(exitError(t, 64)), false},
		{"stale name without an exit status", errors.New("lsblk: /dev/sdc: not a block device"), true},
		{"state file missing", os.ErrNotExist, false},
		{"unrelated failure", errors.New("permission denied"), false},
		{"nil", nil, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isDeviceGoneError(tc.err); got != tc.want {
				t.Errorf("isDeviceGoneError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// A connector state naming a device that is gone must detach, not fail: the recorded
// /dev/sdX never comes back, and an error here pins node.status.volumesInUse forever.
func TestDetachDiskStaleDeviceIsNotFatal(t *testing.T) {
	t.Setenv("ISCSI_STATE_DIR", t.TempDir())

	const volName = "iqn.pvc-stale-test"
	infoPath := getIscsiInfoPath(volName)
	if err := os.WriteFile(infoPath, []byte(`{"volume_name":"`+volName+`"}`), 0o600); err != nil {
		t.Fatalf("setup: %v", err)
	}

	origGet, origLogout := connectorFromFile, logoutByIQN
	t.Cleanup(func() { connectorFromFile, logoutByIQN = origGet, origLogout })

	var loggedOut []string
	connectorFromFile = func(string) (*iscsiLib.Connector, error) {
		return nil, wrapLsblk(exitError(t, 32))
	}
	logoutByIQN = func(iqn string) error {
		loggedOut = append(loggedOut, iqn)
		return nil
	}

	unmounter := iscsiDiskUnmounter{
		iscsiDisk: &iscsiDisk{VolName: volName},
		mounter:   &mount.FakeMounter{},
		exec:      utilexec.New(),
	}
	if err := (&ISCSIUtil{}).DetachDisk(unmounter, t.TempDir()); err != nil {
		t.Fatalf("DetachDisk with a stale device returned %v, want nil", err)
	}
	if len(loggedOut) != 1 || loggedOut[0] != volName {
		t.Errorf("logout by IQN = %v, want [%s]", loggedOut, volName)
	}
	if _, err := os.Stat(infoPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stale state file %s was not removed (stat: %v)", infoPath, err)
	}
}

// The stale-device branch must not swallow everything: a real failure still has to reach
// kubelet so the unpublish is retried, and must not log a session out behind our back.
func TestDetachDiskRealErrorStillFails(t *testing.T) {
	t.Setenv("ISCSI_STATE_DIR", t.TempDir())

	const volName = "iqn.pvc-real-error-test"
	if err := os.WriteFile(getIscsiInfoPath(volName), []byte("{}"), 0o600); err != nil {
		t.Fatalf("setup: %v", err)
	}

	origGet, origLogout := connectorFromFile, logoutByIQN
	t.Cleanup(func() { connectorFromFile, logoutByIQN = origGet, origLogout })

	logoutCalled := false
	connectorFromFile = func(string) (*iscsiLib.Connector, error) {
		return nil, fmt.Errorf("reading connector state: %w", exitError(t, 1))
	}
	logoutByIQN = func(string) error {
		logoutCalled = true
		return nil
	}

	unmounter := iscsiDiskUnmounter{
		iscsiDisk: &iscsiDisk{VolName: volName},
		mounter:   &mount.FakeMounter{},
		exec:      utilexec.New(),
	}
	if err := (&ISCSIUtil{}).DetachDisk(unmounter, t.TempDir()); err == nil {
		t.Fatal("DetachDisk swallowed an unrelated failure, want an error")
	}
	if logoutCalled {
		t.Error("logout ran for an unrelated failure, want it left to the retry")
	}
}
