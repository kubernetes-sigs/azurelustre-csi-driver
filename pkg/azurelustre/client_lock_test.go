/*
Copyright 2026 The Kubernetes Authors.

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

package azurelustre

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	mount "k8s.io/mount-utils"
)

type heldClientMount struct {
	mount.Interface
	started chan struct{}
	release chan struct{}
}

func (m *heldClientMount) MountSensitiveWithoutSystemdWithMountFlags(source, target, fsType string, options, sensitiveOptions, mountFlags []string) error {
	close(m.started)
	<-m.release
	return m.Interface.MountSensitiveWithoutSystemdWithMountFlags(source, target, fsType, options, sensitiveOptions, mountFlags)
}

func TestFreshMountExcludesModuleSwitchUntilMountReturns(t *testing.T) {
	d, mounter, _ := newNodeMountTestDriver(t)
	mounting := &heldClientMount{Interface: mounter, started: make(chan struct{}), release: make(chan struct{})}
	d.mounter.Interface = mounting
	release := sync.OnceFunc(func() { close(mounting.release) })
	loader, err := os.OpenFile(filepath.Join(d.clientStateDir, "lustre-client.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, loader.Close()) })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan struct{})
	var mountErr error
	target := t.TempDir()
	go func() {
		defer close(done)
		mountErr = d.mountVolumeAtPath(ctx, "10.0.0.4@tcp:/lustrefs", target, nil)
	}()
	defer func() { release(); <-done }()
	select {
	case <-mounting.started:
	case <-ctx.Done():
		t.Fatal("the mount command did not start")
	}

	require.Empty(t, mounter.GetLog())
	require.ErrorIs(t, unix.Flock(int(loader.Fd()), unix.LOCK_EX|unix.LOCK_NB), unix.EWOULDBLOCK)
	release()
	<-done
	require.NoError(t, mountErr)
	require.Len(t, mounter.MountPoints, 1)
	require.NoError(t, unix.Flock(int(loader.Fd()), unix.LOCK_EX|unix.LOCK_NB))
}

type heldLNetPing struct {
	started chan struct{}
	release chan struct{}
}

func (p *heldLNetPing) RunWithTimeout(_ context.Context, _ time.Duration, _ string, _ ...string) (string, error) {
	close(p.started)
	<-p.release
	return "", nil
}

func TestSlowLNetPingAllowsUnpublishButExcludesModuleSwitch(t *testing.T) {
	d, mounter, _ := newNodeMountTestDriver(t)
	mounted := t.TempDir()
	require.NoError(t, mounter.Mount("10.0.0.5@tcp:/lustrefs", mounted, "lustre", nil))

	ping := &heldLNetPing{started: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(ping.release) })
	checker, err := newClusterPingCache(ping)
	require.NoError(t, err)
	checker.clientStateDir = d.clientStateDir
	checker.dial = func(context.Context, string, string) (net.Conn, error) { return fakeConn{}, nil }
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	pingDone := make(chan struct{})
	var pingErr error
	go func() {
		defer close(pingDone)
		pingErr = checker.EnsureReachable(ctx, "10.0.0.4")
	}()
	defer func() { release(); <-pingDone }()
	select {
	case <-ping.started:
	case <-ctx.Done():
		t.Fatal("the LNet command did not start")
	}

	loader, err := os.Open(filepath.Join(d.clientStateDir, "lustre-client.lock"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, loader.Close()) })
	require.ErrorIs(t, unix.Flock(int(loader.Fd()), unix.LOCK_EX|unix.LOCK_NB), unix.EWOULDBLOCK)
	_, err = d.NodeUnpublishVolume(ctx, &csi.NodeUnpublishVolumeRequest{VolumeId: "B", TargetPath: mounted})
	require.NoError(t, err, "an unrelated unmount must finish while A's ping is still running")
	require.Empty(t, mounter.MountPoints)
	require.ErrorIs(t, unix.Flock(int(loader.Fd()), unix.LOCK_EX|unix.LOCK_NB), unix.EWOULDBLOCK)
	release()
	<-pingDone
	require.NoError(t, pingErr)
	require.NoError(t, unix.Flock(int(loader.Fd()), unix.LOCK_EX|unix.LOCK_NB))
}

func TestFreshMountWaitsForLoaderAndCleanupIgnoresIncompleteActivation(t *testing.T) {
	d, mounter, _ := newNodeMountTestDriver(t)
	loader, err := os.OpenFile(filepath.Join(d.clientStateDir, "lustre-client.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, loader.Close()) })
	require.NoError(t, unix.Flock(int(loader.Fd()), unix.LOCK_EX))
	target := t.TempDir()
	publish := &csi.NodePublishVolumeRequest{
		VolumeId:      "volume#lustrefs#10.0.0.4##f#",
		TargetPath:    target,
		VolumeContext: map[string]string{VolumeContextMGSIPAddress: "10.0.0.4"},
		VolumeCapability: &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
		},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err = d.NodePublishVolume(ctx, publish)
	require.Equal(t, codes.DeadlineExceeded, status.Code(err))
	require.Empty(t, mounter.GetLog())
	marker := filepath.Join(d.clientStateDir, "activation-incomplete")
	require.NoError(t, os.WriteFile(marker, nil, 0o600))
	require.NoError(t, unix.Flock(int(loader.Fd()), unix.LOCK_UN))
	_, err = d.NodePublishVolume(t.Context(), publish)
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Empty(t, mounter.GetLog())
	require.NoError(t, mounter.Mount("10.0.0.4@tcp:/lustrefs", target, "lustre", nil))
	unpublish := &csi.NodeUnpublishVolumeRequest{VolumeId: publish.GetVolumeId(), TargetPath: target}
	_, err = d.NodeUnpublishVolume(t.Context(), unpublish)
	require.NoError(t, err)
	require.Empty(t, mounter.MountPoints)
	_, err = d.NodeUnpublishVolume(t.Context(), unpublish)
	require.NoError(t, err, "repeated cleanup must succeed even while activation is incomplete")
	require.NoDirExists(t, target)

	require.NoError(t, os.Remove(marker))
	_, err = d.NodePublishVolume(t.Context(), publish)
	require.NoError(t, err, "the same publish request must work once activation finishes")
	_, err = d.NodePublishVolume(t.Context(), publish)
	require.NoError(t, err)
	require.Len(t, mounter.MountPoints, 1, "replaying a successful publish must not mount twice")
}

func TestMountContinuesWhenLoaderFinishesBeforeDeadline(t *testing.T) {
	d, mounter, _ := newNodeMountTestDriver(t)
	target := t.TempDir()
	loader, err := os.OpenFile(filepath.Join(d.clientStateDir, "lustre-client.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, loader.Close()) })
	require.NoError(t, unix.Flock(int(loader.Fd()), unix.LOCK_EX))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- d.mountVolumeAtPath(ctx, "10.0.0.4@tcp:/lustrefs", target, nil) }()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("mount returned before the loader released its lock: %v", err)
		default:
		}

		require.Empty(t, mounter.GetLog())
		require.NoError(t, unix.Flock(int(loader.Fd()), unix.LOCK_UN))
		require.NoError(t, <-done, "the same request should complete without a kubelet retry")
		require.Len(t, mounter.MountPoints, 1)
	})
}

func TestWaitingUnmountHonorsDeadlineWhileAnotherNodeOperationRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, mounter, _ := newNodeMountTestDriver(t)
		target := t.TempDir()
		require.NoError(t, mounter.Mount("10.0.0.4@tcp:/lustrefs", target, "lustre", nil))
		locked, release, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
		go func() {
			finished <- d.withMountLock(t.Context(), true, func() error {
				close(locked)
				<-release
				return nil
			})
		}()
		<-locked
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		err := d.unmountVolumeAtPath(ctx, target)
		close(release)
		require.NoError(t, <-finished)
		require.Equal(t, codes.DeadlineExceeded, status.Code(err))
		require.Len(t, mounter.MountPoints, 1)
		require.NoError(t, d.unmountVolumeAtPath(t.Context(), target))
		require.Empty(t, mounter.MountPoints)
	})
}

func TestClientLockRefusesUnsafePathsAndCancelledOperations(t *testing.T) {
	for _, scenario := range []string{"missing state directory", "symlink lock", "cancelled operation"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch scenario {
			case "missing state directory":
				dir = filepath.Join(dir, "missing")
			case "symlink lock":
				target := filepath.Join(t.TempDir(), "other")
				require.NoError(t, os.WriteFile(target, []byte("unchanged"), 0o600))
				require.NoError(t, os.Symlink(target, filepath.Join(dir, "lustre-client.lock")))
			case "cancelled operation":
				cancel()
			}
			called := false
			err := withClientLock(ctx, dir, true, func() error { called = true; return nil })
			if scenario == "cancelled operation" {
				require.Equal(t, codes.Canceled, status.Code(err))
			} else {
				require.Equal(t, codes.Unavailable, status.Code(err))
			}
			require.False(t, called, "an uncertain lock must not admit a fresh mount")
		})
	}
}
