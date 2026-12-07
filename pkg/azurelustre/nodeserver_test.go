/*
Copyright 2020 The Kubernetes Authors.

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
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	mount "k8s.io/mount-utils"
	testingexec "k8s.io/utils/exec/testing"
	volumehelper "sigs.k8s.io/azurelustre-csi-driver/pkg/util"
)

const (
	targetTest = "target_test"
	subDir     = "testSubDir"
)

func TestNodeGetInfo(t *testing.T) {
	d := NewFakeDriver(t)

	// Test valid request
	req := csi.NodeGetInfoRequest{}
	resp, err := d.NodeGetInfo(t.Context(), &req)
	require.NoError(t, err)
	assert.Equal(t, fakeNodeID, resp.GetNodeId())
}

func TestNodeGetCapabilities(t *testing.T) {
	d := NewFakeDriver(t)
	capType := &csi.NodeServiceCapability_Rpc{
		Rpc: &csi.NodeServiceCapability_RPC{
			Type: csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME,
		},
	}
	capList := []*csi.NodeServiceCapability{{
		Type: capType,
	}}
	d.NSCap = capList
	// Test valid request
	req := csi.NodeGetCapabilitiesRequest{}
	resp, err := d.NodeGetCapabilities(t.Context(), &req)
	assert.NotNil(t, resp)
	assert.Equal(t, capType, resp.GetCapabilities()[0].GetType())
	require.NoError(t, err)
}

func TestEnsureMountPoint(t *testing.T) {
	lookupFailure := errors.New("mount lookup failed")
	tests := []struct {
		name            string
		onDisk          string
		notMountPoint   bool
		lookupError     error
		expectedError   error
		mayBeMounted    bool
		expectedUnmount bool
	}{
		{name: "lookup failure leaves mount state uncertain", onDisk: "absent", lookupError: lookupFailure, expectedError: lookupFailure, mayBeMounted: true},
		{name: "unreadable reported mount is unmounted and target recreated", onDisk: "absent", notMountPoint: false, expectedUnmount: true},
		{name: "regular file cannot be used as a target directory", onDisk: "file", notMountPoint: true, expectedError: syscall.ENOTDIR},
		{name: "unmounted missing directory is created", onDisk: "absent", notMountPoint: true},
		{name: "readable existing mount is reused", onDisk: "directory", notMountPoint: false, mayBeMounted: true},
		{name: "lookup NotExist creates an unmounted directory", onDisk: "absent", lookupError: os.ErrNotExist},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			target := filepath.Join(t.TempDir(), "target")
			switch testCase.onDisk {
			case "directory":
				require.NoError(t, os.Mkdir(target, 0o700))
			case "file":
				require.NoError(t, os.WriteFile(target, []byte("not a directory"), 0o600))
			case "absent":
			default:
				t.Fatalf("unknown target fixture %q", testCase.onDisk)
			}
			driver := NewFakeDriver(t)
			mounter := &fakeMounter{notMountPoint: new(testCase.notMountPoint), mountCheckError: testCase.lookupError}
			driver.mounter = &mount.SafeFormatAndMount{Interface: mounter}

			mounted, err := driver.ensureMountPoint(t.Context(), target)

			assert.Equal(t, testCase.mayBeMounted, mounted, "reported mount certainty must match the observed state")
			if testCase.expectedError != nil {
				require.ErrorIs(t, err, testCase.expectedError)
			} else {
				require.NoError(t, err)
				assert.DirExists(t, target)
			}
			if testCase.expectedUnmount {
				assert.Equal(t, []mount.FakeAction{{Action: "unmount", Target: target}}, mounter.GetLog())
			} else {
				assert.Empty(t, mounter.GetLog())
			}
		})
	}
}

func TestCreateSubDirValidation(t *testing.T) {
	testCases := []struct {
		name            string
		mountPath       string
		subDirPath      string
		mountCheckError error
		expectedCode    codes.Code
	}{
		{name: "invalid mount path", mountPath: "../target", subDirPath: "child", expectedCode: codes.Internal},
		{name: "invalid subdirectory", mountPath: "target", subDirPath: "../child", expectedCode: codes.InvalidArgument},
		{name: "failed mount preparation", mountPath: "target", subDirPath: "child", mountCheckError: errors.New("lookup failed"), expectedCode: codes.Unavailable},
	}
	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			driver, mounter, _ := newNodeMountTestDriver(t)
			mounter.mountCheckError = test.mountCheckError

			err := driver.createSubDir(t.Context(), &lustreVolume{mgsIPAddress: "127.0.0.1", azureLustreName: DefaultLustreFsName}, test.mountPath, test.subDirPath, nil)

			require.Error(t, err)
			assert.Equal(t, test.expectedCode, status.Code(err))
			assert.Empty(t, mounter.GetLog(), "invalid paths and failed preparation must not mount")
		})
	}
}

func TestInternalMountAndCleanupRejectEscapingPaths(t *testing.T) {
	t.Run("mount rejects traversal before filesystem work", func(t *testing.T) {
		driver, mounter, _ := newNodeMountTestDriver(t)

		err := driver.internalMount(t.Context(), &lustreVolume{mgsIPAddress: "127.0.0.1", azureLustreName: DefaultLustreFsName}, "../target", nil)

		require.Error(t, err)
		assert.Empty(t, mounter.GetLog())
	})
	t.Run("cleanup rejects traversal before unmount", func(t *testing.T) {
		driver, mounter, _ := newNodeMountTestDriver(t)

		err := driver.cleanupInternalMountIfPresent(t.Context(), "../target")

		require.Error(t, err)
		assert.Empty(t, mounter.GetLog())
	})
}

type cancelAfterMount struct {
	mount.Interface
	cancel context.CancelFunc
}

func (m cancelAfterMount) MountSensitiveWithoutSystemdWithMountFlags(source, target, fsType string, options, sensitiveOptions, mountFlags []string) error {
	err := m.Interface.MountSensitiveWithoutSystemdWithMountFlags(source, target, fsType, options, sensitiveOptions, mountFlags)
	if err == nil {
		m.cancel()
	}
	return err
}

func TestCancelledPublishReleasesItsTemporaryMountBeforeUnlocking(t *testing.T) {
	d, mounter, _ := newNodeMountTestDriver(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d.mounter.Interface = cancelAfterMount{Interface: mounter, cancel: cancel}
	target := filepath.Join(t.TempDir(), "target")
	id := "volume#lustrefs#127.0.0.1#child#f#"
	request := &csi.NodePublishVolumeRequest{
		VolumeId: id, TargetPath: target,
		VolumeContext: map[string]string{VolumeContextMGSIPAddress: "127.0.0.1", VolumeContextSubDir: "child"},
		VolumeCapability: &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
		},
	}
	internal, err := getInternalMountPath(d.workingMountDir, target)
	require.NoError(t, err)
	unmount := mounter.UnmountFunc
	mounter.UnmountFunc = func(path string) error {
		require.Equal(t, internal, path)
		_, retryErr := d.NodeUnpublishVolume(t.Context(), &csi.NodeUnpublishVolumeRequest{VolumeId: id, TargetPath: target})
		require.Equal(t, codes.Aborted, status.Code(retryErr), "the caller's target must remain locked through cleanup")
		return unmount(path)
	}

	_, err = d.NodePublishVolume(ctx, request)
	require.Equal(t, codes.Canceled, status.Code(err))
	require.Empty(t, mounter.MountPoints, "a cancelled publish must not keep the client busy with a private mount")
	require.NoDirExists(t, internal)
	require.Len(t, mounter.GetLog(), 2)
}

func TestNodeUnpublishRecoversLostPathsAndFailedUnmounts(t *testing.T) {
	for _, scenario := range []string{"parent disappeared", "unmount fails then recovers", "cancelled cleanup"} {
		t.Run(scenario, func(t *testing.T) {
			driver, mounter, _ := newNodeMountTestDriver(t)
			mounter.UnmountFunc = nil
			driver.clientStartup = testClientStartup(t)
			require.NoError(t, os.WriteFile(filepath.Join(driver.clientStateDir, "activation-incomplete"), nil, 0o600))
			target := filepath.Join(t.TempDir(), "target")
			if scenario == "parent disappeared" {
				target = filepath.Join(t.TempDir(), "missing-parent", "target")
			} else {
				require.NoError(t, os.Mkdir(target, 0o700))
			}
			require.NoError(t, mounter.Mount("127.0.0.1@tcp:/lustrefs", target, "lustre", nil))
			mounter.ResetLog()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch scenario {
			case "unmount fails then recovers":
				mounter.unmountError = errors.New("unmount temporarily unavailable")
			case "cancelled cleanup":
				cancel()
			}
			request := &csi.NodeUnpublishVolumeRequest{VolumeId: "volume", TargetPath: target}
			_, err := driver.NodeUnpublishVolume(ctx, request)
			if scenario != "parent disappeared" {
				if scenario == "cancelled cleanup" {
					require.Equal(t, codes.Canceled, status.Code(err))
				} else {
					require.Equal(t, codes.Internal, status.Code(err))
				}
				require.Len(t, mounter.MountPoints, 1, "failed cleanup must remain available for retry")
				mounter.unmountError = nil
				_, err = driver.NodeUnpublishVolume(t.Context(), request)
			}
			require.NoError(t, err, "cleanup must not require ready userspace or completed activation")
			require.Empty(t, mounter.MountPoints)
			require.NoDirExists(t, target)
			require.Equal(t, []mount.FakeAction{{Action: "unmount", Target: target}}, mounter.GetLog())
		})
	}
}

func TestCancelledPublishPreservesFailedTemporaryCleanup(t *testing.T) {
	driver, mounter, _ := newNodeMountTestDriver(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	driver.mounter.Interface = cancelAfterMount{Interface: mounter, cancel: cancel}
	mounter.unmountError = errors.New("temporary cleanup unavailable")
	target := filepath.Join(t.TempDir(), "target")
	request := &csi.NodePublishVolumeRequest{
		VolumeId: "volume#lustrefs#127.0.0.1#child#f#", TargetPath: target,
		VolumeContext: map[string]string{VolumeContextMGSIPAddress: "127.0.0.1", VolumeContextSubDir: "child"},
		VolumeCapability: &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
		},
	}
	_, err := driver.NodePublishVolume(ctx, request)
	require.Equal(t, codes.Canceled, status.Code(err), "failed cleanup must not hide caller cancellation")
	require.Len(t, mounter.MountPoints, 1)
	require.NotEqual(t, target, mounter.MountPoints[0].Path, "only the private mount may remain")
	mounter.unmountError = nil
	_, err = driver.NodeUnpublishVolume(t.Context(), &csi.NodeUnpublishVolumeRequest{VolumeId: request.GetVolumeId(), TargetPath: target})
	require.NoError(t, err)
	require.Empty(t, mounter.MountPoints)
}

func TestNodeUnpublishRetriesTemporaryCleanup(t *testing.T) {
	driver, mounter, backingDirectory := newNodeMountTestDriver(t)
	mounter.unmountError = errors.New("temporary unmount failed")
	target := filepath.Join(t.TempDir(), "target")
	request := &csi.NodePublishVolumeRequest{
		VolumeId:   "volume#lustrefs#127.0.0.1#child#f#",
		TargetPath: target,
		VolumeCapability: &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
		},
		VolumeContext: map[string]string{VolumeContextMGSIPAddress: "127.0.0.1", VolumeContextSubDir: "child"},
	}

	response, err := driver.NodePublishVolume(t.Context(), request)

	require.Error(t, err)
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Nil(t, response)
	require.ErrorContains(t, err, "temporary unmount failed")
	require.Len(t, mounter.MountPoints, 1, "only the temporary mount may remain")
	temporaryMount := mounter.MountPoints[0]
	assert.NotEqual(t, target, temporaryMount.Path, "failed preparation must not leave a published target")
	unpublish := &csi.NodeUnpublishVolumeRequest{VolumeId: request.GetVolumeId(), TargetPath: target}

	_, err = driver.NodeUnpublishVolume(t.Context(), unpublish)

	require.Error(t, err)
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Equal(t, []mount.MountPoint{temporaryMount}, mounter.MountPoints, "failed cleanup must keep the same temporary mount visible")
	mounter.unmountError = nil

	_, err = driver.NodeUnpublishVolume(t.Context(), unpublish)

	require.NoError(t, err)
	assert.Empty(t, mounter.MountPoints)
	assert.NoDirExists(t, target)
	assert.DirExists(t, filepath.Join(backingDirectory, "0", "child"), "the first unmounted snapshot must retain the simulated filesystem data")

	_, err = driver.NodeUnpublishVolume(t.Context(), unpublish)

	require.NoError(t, err, "cleanup must remain idempotent")
}

func TestNodePublishRetriesTemporaryCleanupBeforeProbe(t *testing.T) {
	driver, mounter, backingDirectory := newNodeMountTestDriver(t)
	mounter.unmountError = errors.New("temporary unmount failed")
	target := filepath.Join(t.TempDir(), "target")
	request := &csi.NodePublishVolumeRequest{
		VolumeId:   "volume#lustrefs#127.0.0.1#child#f#",
		TargetPath: target,
		VolumeCapability: &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
		},
		VolumeContext: map[string]string{VolumeContextMGSIPAddress: "127.0.0.1", VolumeContextSubDir: "child"},
	}

	_, err := driver.NodePublishVolume(t.Context(), request)

	require.Error(t, err)
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Len(t, mounter.MountPoints, 1)
	probeCalls := 0
	driver.pingChecker = &fakePingChecker{
		err: status.Error(codes.FailedPrecondition, "probe failed"),
		onCheck: func(address string) {
			probeCalls++
			assert.Equal(t, "127.0.0.1", address)
		},
	}

	_, err = driver.NodePublishVolume(t.Context(), request)

	require.Error(t, err)
	assert.Equal(t, codes.Unavailable, status.Code(err), "a failed probe must not discard unfinished temporary cleanup")
	require.ErrorContains(t, err, "temporary unmount failed")
	assert.Len(t, mounter.MountPoints, 1)
	assert.Zero(t, probeCalls, "a pending cleanup must stop publish before the probe is called")
	mounter.unmountError = nil

	_, err = driver.NodePublishVolume(t.Context(), request)

	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "the probe can report its own error once temporary cleanup is complete")
	require.ErrorContains(t, err, "probe failed")
	assert.Equal(t, 1, probeCalls, "only the retry after successful cleanup may run the probe")
	assert.Empty(t, mounter.MountPoints)
	assert.DirExists(t, filepath.Join(backingDirectory, "0", "child"), "the first unmount snapshot must retain the simulated filesystem data")
}

func TestCreateSubDirPreservesCleanupErrors(t *testing.T) {
	for _, test := range []struct {
		name                     string
		createParent             func(string) error
		expectedPreparationError string
		unexpectedPath           string
	}{
		{
			name:                     "non-directory parent",
			createParent:             func(path string) error { return os.WriteFile(path, []byte("test"), 0o600) },
			expectedPreparationError: "failed to make subdirectory",
		},
		{
			name:                     "symlink parent",
			createParent:             func(path string) error { return os.Symlink("missing", path) },
			expectedPreparationError: "symlink component",
			unexpectedPath:           "missing",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			driver, mounter, _ := newNodeMountTestDriver(t)
			mounter.unmountError = errors.New("temporary unmount failed")
			internalTarget := filepath.Join(driver.workingMountDir, "target")
			require.NoError(t, os.Mkdir(internalTarget, 0o700))
			require.NoError(t, test.createParent(filepath.Join(internalTarget, "occupied")))

			err := driver.createSubDir(t.Context(), &lustreVolume{mgsIPAddress: "127.0.0.1", azureLustreName: DefaultLustreFsName}, "target", "occupied/child", nil)

			require.Error(t, err)
			assert.Equal(t, codes.Unavailable, status.Code(err))
			require.ErrorContains(t, err, test.expectedPreparationError)
			require.ErrorContains(t, err, "temporary unmount failed")
			assert.Len(t, mounter.MountPoints, 1)
			if test.unexpectedPath != "" {
				assert.NoDirExists(t, filepath.Join(internalTarget, test.unexpectedPath))
			}
		})
	}
}

func TestMakeSubDirInMountRootPathHandling(t *testing.T) {
	testCases := []struct {
		name            string
		mountPath       string
		subDir          string
		linkPath        string
		linkTarget      string
		absoluteLink    bool
		existingFile    string
		expectedCode    codes.Code
		expectedPath    string
		expectedMessage string
		unexpectedPath  string
	}{
		{name: "nested directory", mountPath: "target", subDir: "nested/child", expectedPath: "nested/child"},
		{name: "normalized relative path", mountPath: "target", subDir: "unused/../nested/child", expectedPath: "nested/child"},
		{name: "relative link within the mount root", mountPath: "target", subDir: "link/child", linkPath: "link", linkTarget: "real", expectedCode: codes.FailedPrecondition, expectedMessage: "symlink component", unexpectedPath: "real/child"},
		{name: "link target outside the mount root", mountPath: "target", subDir: "link/child", linkPath: "link", linkTarget: "../sibling", expectedCode: codes.FailedPrecondition, expectedMessage: "symlink component"},
		{name: "absolute link target is unsupported", mountPath: "target", subDir: "link/child", linkPath: "link", linkTarget: "real", absoluteLink: true, expectedCode: codes.FailedPrecondition, expectedMessage: "symlink component", unexpectedPath: "real/child"},
		{name: "dangling link target must not be created", mountPath: "target", subDir: "link/child", linkPath: "link", linkTarget: "missing", expectedCode: codes.FailedPrecondition, expectedMessage: "symlink component", unexpectedPath: "missing"},
		{name: "link at the final component", mountPath: "target", subDir: "link", linkPath: "link", linkTarget: "real", expectedCode: codes.FailedPrecondition, expectedMessage: "symlink component"},
		{name: "link beneath an existing directory", mountPath: "target", subDir: "nested/link/child", linkPath: "nested/link", linkTarget: "../real", expectedCode: codes.FailedPrecondition, expectedMessage: "symlink component", unexpectedPath: "real/child"},
		{name: "links inside the mounted directory remain allowed", mountPath: "target", subDir: "real", linkPath: "real/link", linkTarget: "../missing", expectedPath: "real"},
		{name: "file cannot be a parent directory", mountPath: "target", subDir: "regular/child", existingFile: "regular", expectedCode: codes.Internal, expectedMessage: "failed to make subdirectory"},
		{name: "file occupies the requested directory", mountPath: "target", subDir: "regular", existingFile: "regular", expectedCode: codes.Internal, expectedMessage: "failed to make subdirectory"},
		{name: "mount root must be within the working directory", mountPath: "../target", subDir: "child", expectedCode: codes.Internal, expectedMessage: "invalid mount path"},
		{name: "mount root must exist", mountPath: "missing", subDir: "child", expectedCode: codes.Internal, expectedMessage: "failed to open internal mount root"},
	}
	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			workingDirectory := t.TempDir()
			root := filepath.Join(workingDirectory, "target")
			sibling := filepath.Join(workingDirectory, "sibling")
			require.NoError(t, makeDir(filepath.Join(root, "real")))
			require.NoError(t, volumehelper.MakeDir(sibling))
			if test.existingFile != "" {
				require.NoError(t, os.WriteFile(filepath.Join(root, test.existingFile), nil, 0o600))
			}
			linkTarget := test.linkTarget
			if linkTarget != "" {
				if test.absoluteLink {
					linkTarget = filepath.Join(root, linkTarget)
				}
				require.NoError(t, makeDir(filepath.Dir(filepath.Join(root, test.linkPath))))
				require.NoError(t, os.Symlink(linkTarget, filepath.Join(root, test.linkPath)))
			}
			originalMode, err := os.Stat(filepath.Join(root, "real"))
			require.NoError(t, err)

			err = makeSubDirInMountRoot(workingDirectory, test.mountPath, test.subDir)

			assert.Equal(t, test.expectedCode, status.Code(err),
				"creating %q within mount path %q must return %s; actual error: %v", test.subDir, test.mountPath, test.expectedCode, err)
			if test.expectedCode == codes.OK {
				require.NoError(t, err)
				info, err := os.Stat(filepath.Join(root, test.expectedPath))
				require.NoError(t, err)
				assert.True(t, info.IsDir(), "the resolved target must be a directory")
				reference, err := os.Stat(sibling)
				require.NoError(t, err)
				if test.expectedPath == "real" {
					reference = originalMode
				}
				assert.Equal(t, reference.Mode().Perm(), info.Mode().Perm(), "directory %q must have the expected permissions", test.expectedPath)
				require.NoError(t, makeSubDirInMountRoot(workingDirectory, test.mountPath, test.subDir),
					"creating an existing subdirectory must remain idempotent")
			} else {
				require.ErrorContains(t, err, test.expectedMessage)
			}
			if test.unexpectedPath != "" {
				assert.NoDirExists(t, filepath.Join(root, test.unexpectedPath), "rejected paths must not create directories through a symlink")
			}
			if linkTarget != "" {
				actualLinkTarget, err := os.Readlink(filepath.Join(root, test.linkPath))
				require.NoError(t, err)
				assert.Equal(t, linkTarget, actualLinkTarget, "existing symlinks must not be removed or changed")
			}
			info, err := os.Stat(filepath.Join(root, "real"))
			require.NoError(t, err)
			assert.Equal(t, originalMode.Mode().Perm(), info.Mode().Perm(), "do not change existing ancestor permissions")
			entries, err := os.ReadDir(sibling)
			require.NoError(t, err)
			assert.Empty(t, entries, "subdirectory creation must leave sibling directories unchanged")
		})
	}
}

func TestNodePublishVolumeRetriesAfterSubdirectoryPreparationFailure(t *testing.T) {
	driver, mounter, backingDirectory := newNodeMountTestDriver(t)
	target := filepath.Join(t.TempDir(), "target")
	root, err := getInternalMountPath(driver.workingMountDir, target)
	require.NoError(t, err)
	err = makeDir(filepath.Join(root, "real"))
	require.NoError(t, err)
	err = os.Symlink("real", filepath.Join(root, "link"))
	require.NoError(t, err)
	request := &csi.NodePublishVolumeRequest{
		VolumeId:   "volume#lustrefs#127.0.0.1#link/child#f#",
		TargetPath: target,
		VolumeCapability: &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
		},
		VolumeContext: map[string]string{VolumeContextMGSIPAddress: "127.0.0.1", VolumeContextSubDir: "link/child"},
	}

	response, err := driver.NodePublishVolume(t.Context(), request)

	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Nil(t, response)
	assert.Empty(t, mounter.MountPoints, "failed subdirectory preparation must clean up its temporary mount")
	assert.NoDirExists(t, filepath.Join(backingDirectory, "0", "real", "child"))
	acquired := driver.volumeLocks.TryAcquire(request.GetVolumeId() + "-" + target)
	require.True(t, acquired, "failed preparation must release the volume lock")
	driver.volumeLocks.Release(request.GetVolumeId() + "-" + target)
	// The fake does not remount persistent data automatically: reuse the captured tree.
	err = os.Rename(filepath.Join(backingDirectory, "0"), root)
	require.NoError(t, err)

	response, err = driver.NodePublishVolume(t.Context(), request)

	require.Equal(t, codes.FailedPrecondition, status.Code(err), "retrying without correcting the path must still fail: %v", err)
	assert.Nil(t, response)
	assert.Empty(t, mounter.MountPoints)
	assert.NoDirExists(t, filepath.Join(backingDirectory, "1", "real", "child"))

	err = os.Rename(filepath.Join(backingDirectory, "1"), root)
	require.NoError(t, err)
	err = os.Remove(filepath.Join(root, "link"))
	require.NoError(t, err)

	response, err = driver.NodePublishVolume(t.Context(), request)

	require.NoError(t, err, "a later attempt with a valid subdirectory path must succeed")
	assert.NotNil(t, response)
	assert.DirExists(t, filepath.Join(backingDirectory, "2", "link", "child"))
	assert.Len(t, mounter.MountPoints, 1, "only the published target must remain")
}

func TestPublishAndInternalMountPreservePreparationUncertainty(t *testing.T) {
	testCases := []struct {
		name            string
		mountCheckError error
		unmountError    error
	}{
		{name: "mount lookup cannot establish current state", mountCheckError: errors.New("mount lookup failed")},
		{name: "mount table claims a mount but its unreadable target cannot be unmounted", unmountError: errors.New("unmount failed")},
	}
	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			driver := NewFakeDriver(t)
			driver.workingMountDir = t.TempDir()
			target := filepath.Join(driver.workingMountDir, "mounted-target")
			fakeMount := &fakeMounter{notMountPoint: new(false), mountCheckError: test.mountCheckError, unmountError: test.unmountError}
			driver.mounter = &mount.SafeFormatAndMount{Interface: fakeMount}
			forceMounter := mount.MounterForceUnmounter(fakeMount)
			driver.forceMounter = &forceMounter
			mountPoint := mount.MountPoint{Device: "127.0.0.1@tcp:/lustrefs", Path: target, Type: "lustre"}
			fakeMount.MountPoints = []mount.MountPoint{mountPoint}
			request := &csi.NodePublishVolumeRequest{
				VolumeId:         "volume#lustrefs#127.0.0.1##f#",
				TargetPath:       target,
				VolumeCapability: &csi.VolumeCapability{},
				VolumeContext:    map[string]string{VolumeContextMGSIPAddress: "127.0.0.1"},
			}

			response, err := driver.NodePublishVolume(t.Context(), request)

			require.Error(t, err)
			assert.Equal(t, codes.Unavailable, status.Code(err), "kubelet must retain uncertain mount state")
			assert.Nil(t, response)
			assert.Equal(t, []mount.MountPoint{mountPoint}, fakeMount.MountPoints)
			acquired := driver.volumeLocks.TryAcquire(request.GetVolumeId() + "-" + target)
			require.True(t, acquired, "the failed publish must release its operation lock")
			driver.volumeLocks.Release(request.GetVolumeId() + "-" + target)

			err = driver.internalMount(t.Context(), &lustreVolume{mgsIPAddress: "127.0.0.1", azureLustreName: DefaultLustreFsName}, filepath.Base(target), nil)

			require.Error(t, err)
			assert.Equal(t, codes.Unavailable, status.Code(err), "temporary mount uncertainty must survive propagation")
			assert.Equal(t, []mount.MountPoint{mountPoint}, fakeMount.MountPoints)
		})
	}
}

func TestFailedMountError(t *testing.T) {
	testCases := []struct {
		name         string
		createTarget bool
		createEntry  bool
		expectedCode codes.Code
	}{
		{name: "empty target can be removed after mount failure", createTarget: true, expectedCode: codes.Internal},
		{name: "already absent target leaves no uncertain mount", expectedCode: codes.Internal},
		{name: "nonempty target cannot be removed safely", createTarget: true, createEntry: true, expectedCode: codes.Unavailable},
	}
	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			target := filepath.Join(t.TempDir(), "target")
			if test.createTarget {
				err := os.Mkdir(target, 0o700)
				require.NoError(t, err)
			}
			if test.createEntry {
				err := os.WriteFile(filepath.Join(target, "entry"), []byte("test"), 0o600)
				require.NoError(t, err)
			}

			err := failedMountError("127.0.0.1@tcp:/lustrefs", target, errors.New("mount failed"))

			require.Error(t, err)
			assert.Equal(t, test.expectedCode, status.Code(err), "cleanup certainty must determine the returned status; got %v", err)
			require.ErrorContains(t, err, "mount failed")
			if test.createEntry {
				require.ErrorContains(t, err, "could not remove mount target")
				assert.FileExists(t, filepath.Join(target, "entry"))
			} else {
				assert.NoDirExists(t, target)
			}
		})
	}
}

func TestInternalMountReportsMountFailureAfterRemovingEmptyTarget(t *testing.T) {
	driver := NewFakeDriver(t)
	driver.workingMountDir = t.TempDir()
	driver.mounter = &mount.SafeFormatAndMount{Interface: &fakeMounter{mountError: errors.New("injected mount failure")}}
	mountPath := "target"

	err := driver.internalMount(t.Context(), &lustreVolume{mgsIPAddress: "127.0.0.1", azureLustreName: DefaultLustreFsName}, mountPath, nil)

	require.Error(t, err)
	assert.Equal(t, codes.Internal, status.Code(err), "successful cleanup establishes a final failed mount")
	require.ErrorContains(t, err, "injected mount failure")
	assert.NoDirExists(t, filepath.Join(driver.workingMountDir, mountPath))
}

func TestInternalMountRecreatesExistingTarget(t *testing.T) {
	driver, mounter, backingDirectory := newNodeMountTestDriver(t)
	mounter.notMountPoint = new(false)
	mountPath := "existing-target"
	target := filepath.Join(driver.workingMountDir, mountPath)
	err := os.Mkdir(target, 0o700)
	require.NoError(t, err)
	err = os.WriteFile(filepath.Join(target, "entry"), []byte("test"), 0o600)
	require.NoError(t, err)
	err = mounter.Mount("127.0.0.1@tcp:/lustrefs", target, "lustre", nil)
	require.NoError(t, err)

	err = driver.internalMount(t.Context(), &lustreVolume{mgsIPAddress: "127.0.0.1", azureLustreName: DefaultLustreFsName}, mountPath, nil)

	require.NoError(t, err)
	assert.DirExists(t, target)
	assert.Len(t, mounter.MountPoints, 1, "preparation must replace the old temporary mount")
	assert.FileExists(t, filepath.Join(backingDirectory, "0", "entry"), "remount preparation must preserve old filesystem data")
}

func TestInternalMountPreservesExistingMountWhenUnmountFails(t *testing.T) {
	driver := NewFakeDriver(t)
	driver.workingMountDir = t.TempDir()
	target := filepath.Join(driver.workingMountDir, "mounted-target")
	err := os.Mkdir(target, 0o700)
	require.NoError(t, err)
	fakeMount := &fakeMounter{notMountPoint: new(false), unmountError: errors.New("existing unmount failed")}
	fakeMount.MountPoints = []mount.MountPoint{{Device: "127.0.0.1@tcp:/lustrefs", Path: target, Type: "lustre"}}
	driver.mounter = &mount.SafeFormatAndMount{Interface: fakeMount}
	forceMounter := mount.MounterForceUnmounter(fakeMount)
	driver.forceMounter = &forceMounter

	err = driver.internalMount(t.Context(), &lustreVolume{mgsIPAddress: "127.0.0.1", azureLustreName: DefaultLustreFsName}, filepath.Base(target), nil)

	require.Error(t, err)
	assert.Equal(t, codes.Unavailable, status.Code(err))
	require.ErrorContains(t, err, "existing unmount failed")
	assert.Len(t, fakeMount.MountPoints, 1)
}

func TestValidateNodePath(t *testing.T) {
	testCases := []struct {
		name string
		path string
		code codes.Code
	}{
		{name: "empty target", path: "", code: codes.InvalidArgument},
		{name: "relative target", path: "relative/target", code: codes.InvalidArgument},
		{name: "filesystem root", path: "/", code: codes.InvalidArgument},
		{name: "alternate root spelling", path: "//", code: codes.InvalidArgument},
		{name: "path normalizes to root", path: "/tmp/..", code: codes.InvalidArgument},
		{name: "embedded NUL", path: "/target\x00suffix", code: codes.InvalidArgument},
		{name: "custom kubelet root is allowed", path: "/custom/kubelet/pods/volume/target", code: codes.OK},
		{name: "trailing separator is allowed", path: "/custom/kubelet/pods/volume/target/", code: codes.OK},
	}
	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			err := validateNodePath(test.path)

			assert.Equal(t, test.code, status.Code(err), "path %q must return %s; got %v", test.path, test.code, err)
		})
	}
}

func TestNodeMountRPCsRejectUnsafePaths(t *testing.T) {
	for _, path := range []string{"relative/target", "/", "//", "/tmp/..", "/target\x00suffix"} {
		t.Run(path, func(t *testing.T) {
			driver, mounter, _ := newNodeMountTestDriver(t)
			existingMount := mount.MountPoint{Path: filepath.Join(t.TempDir(), "keep"), Device: "127.0.0.1@tcp:/lustrefs", Type: "lustre"}
			mounter.MountPoints = []mount.MountPoint{existingMount}
			publish := &csi.NodePublishVolumeRequest{
				VolumeId:   "volume#lustrefs#127.0.0.1##f#",
				TargetPath: path,
				VolumeCapability: &csi.VolumeCapability{
					AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
					AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
				},
				VolumeContext: map[string]string{VolumeContextMGSIPAddress: "127.0.0.1"},
			}

			_, publishError := driver.NodePublishVolume(t.Context(), publish)
			_, unpublishErr := driver.NodeUnpublishVolume(t.Context(), &csi.NodeUnpublishVolumeRequest{VolumeId: publish.GetVolumeId(), TargetPath: path})

			assert.Equal(t, codes.InvalidArgument, status.Code(publishError), "publish must reject target %q: %v", path, publishError)
			assert.Equal(t, codes.InvalidArgument, status.Code(unpublishErr), "unpublish must reject target %q: %v", path, unpublishErr)
			assert.Empty(t, mounter.GetLog(), "invalid targets must not cause mount or unmount")
			assert.Equal(t, []mount.MountPoint{existingMount}, mounter.MountPoints)
		})
	}
}

func TestNodeMountServicesUnavailable(t *testing.T) {
	testCases := []struct {
		name   string
		remove func(*Driver)
	}{
		{name: "cloud", remove: func(driver *Driver) { driver.cloud = nil }},
		{name: "mounter", remove: func(driver *Driver) { driver.mounter = nil }},
		{name: "mount interface", remove: func(driver *Driver) { driver.mounter.Interface = nil }},
		{name: "force mounter", remove: func(driver *Driver) { driver.forceMounter = nil }},
		{name: "force interface", remove: func(driver *Driver) { *driver.forceMounter = nil }},
	}
	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			driver, mounter, _ := newNodeMountTestDriver(t)
			test.remove(driver)
			target := filepath.Join(t.TempDir(), "target")
			publish := &csi.NodePublishVolumeRequest{
				VolumeId:      "volume#lustrefs#127.0.0.1##f#",
				TargetPath:    target,
				VolumeContext: map[string]string{VolumeContextMGSIPAddress: "127.0.0.1"},
				VolumeCapability: &csi.VolumeCapability{
					AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
					AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
				},
			}

			_, publishError := driver.NodePublishVolume(t.Context(), publish)
			_, unpublishErr := driver.NodeUnpublishVolume(t.Context(), &csi.NodeUnpublishVolumeRequest{VolumeId: publish.GetVolumeId(), TargetPath: target})

			assert.Equal(t, codes.Unavailable, status.Code(publishError), "a valid publish must report the missing %s dependency: %v", test.name, publishError)
			assert.Equal(t, codes.Unavailable, status.Code(unpublishErr), "a valid unpublish must report the missing %s dependency: %v", test.name, unpublishErr)
			assert.Empty(t, mounter.GetLog(), "uninitialized services must not attempt mount or unmount")
		})
	}
}

func TestGetMountOptionsReadonlyPrecedence(t *testing.T) {
	testCases := []struct {
		name                 string
		readonly             bool
		flags                []string
		expectedMountOptions []string
		expectedReadOnly     bool
	}{
		{name: "default", expectedMountOptions: []string{}},
		{name: "readonly request", readonly: true, expectedMountOptions: []string{"ro"}, expectedReadOnly: true},
		{name: "writable options", flags: []string{"rw", "flock"}, expectedMountOptions: []string{"rw", "flock"}},
		{name: "request overrides rw", readonly: true, flags: []string{"rw", "flock"}, expectedMountOptions: []string{"rw", "flock", "ro"}, expectedReadOnly: true},
		{name: "request overrides combined rw", readonly: true, flags: []string{"rw,noatime"}, expectedMountOptions: []string{"rw,noatime", "ro"}, expectedReadOnly: true},
		{name: "ro flag overrides later rw", flags: []string{"ro", "rw"}, expectedMountOptions: []string{"ro", "rw", "ro"}, expectedReadOnly: true},
		{name: "ro already last", readonly: true, flags: []string{"flock", "ro"}, expectedMountOptions: []string{"flock", "ro"}, expectedReadOnly: true},
		{name: "quoted option preserved", readonly: true, flags: []string{`context="value,with,commas"`, "rw"}, expectedMountOptions: []string{`context="value,with,commas"`, "rw", "ro"}, expectedReadOnly: true},
	}
	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			flags := make([]string, len(test.flags)+1)
			copy(flags, test.flags)
			flags[len(test.flags)] = "sentinel"
			originalBackingArray := slices.Clone(flags)

			options, readOnly := getMountOptions(&csi.NodePublishVolumeRequest{Readonly: test.readonly}, flags[:len(test.flags)])

			assert.Equal(t, test.expectedMountOptions, options, "readonly precedence must preserve other mount options")
			assert.Equal(t, test.expectedReadOnly, readOnly, "the effective readonly state also controls subdirectory creation")
			assert.Equal(t, originalBackingArray, flags, "neither existing flags nor spare backing-array capacity may be modified")
		})
	}
}

func TestNodePublishReadonlyOverridesRWWithoutCreatingSubdirectory(t *testing.T) {
	driver, mounter, _ := newNodeMountTestDriver(t)
	target := filepath.Join(t.TempDir(), "target")
	request := &csi.NodePublishVolumeRequest{
		VolumeId:      "volume#lustrefs#127.0.0.1#child#f#",
		TargetPath:    target,
		Readonly:      true,
		VolumeContext: map[string]string{VolumeContextMGSIPAddress: "127.0.0.1", VolumeContextSubDir: "child"},
		VolumeCapability: &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{MountFlags: []string{"rw", "flock"}}},
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
		},
	}

	_, err := driver.NodePublishVolume(t.Context(), request)

	require.NoError(t, err)
	assert.Equal(t, []mount.MountPoint{{
		Device: "127.0.0.1@tcp:/lustrefs/child", Path: target, Type: "lustre", Opts: []string{"rw", "flock", "ro"},
	}}, mounter.MountPoints)
	assert.Equal(t, []mount.FakeAction{{
		Action: "mount", Target: target, Source: "127.0.0.1@tcp:/lustrefs/child", FSType: "lustre",
	}}, mounter.GetLog(), "readonly publish must mount the requested subdirectory without a temporary create mount")
}

func TestNodePublishReusesExistingMountWithoutProbingOrRemounting(t *testing.T) {
	driver, mounter, _ := newNodeMountTestDriver(t)
	target := t.TempDir()
	existing := mount.MountPoint{Device: "127.0.0.1@tcp:/lustrefs/data", Path: target, Type: "lustre", Opts: []string{"ro"}}
	mounter.MountPoints = []mount.MountPoint{existing}
	mounter.notMountPoint = new(false)
	probeCalled := false
	driver.pingChecker = &fakePingChecker{
		err:     status.Error(codes.FailedPrecondition, "probe would report unreachable"),
		onCheck: func(string) { probeCalled = true },
	}
	request := &csi.NodePublishVolumeRequest{
		VolumeId:      "volume#lustrefs#127.0.0.1#data#f#",
		TargetPath:    target,
		Readonly:      true,
		VolumeContext: map[string]string{VolumeContextMGSIPAddress: "127.0.0.1", VolumeContextSubDir: "data"},
		VolumeCapability: &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
		},
	}

	_, err := driver.NodePublishVolume(t.Context(), request)

	require.NoError(t, err)
	assert.False(t, probeCalled, "idempotent publish of an existing mount must not depend on a new network probe")
	assert.Empty(t, mounter.GetLog(), "the existing mount must not be remounted")
	assert.Equal(t, []mount.MountPoint{existing}, mounter.MountPoints)
}

func TestNodePublishVolumeUsesContextWhenIDDiffers(t *testing.T) {
	for _, testCase := range []struct {
		name string
		id   string
	}{
		{name: "ID has no subdirectory", id: "volume#lustrefs#127.0.0.1##f#context-group"},
		{name: "ID has a different subdirectory", id: "volume#lustrefs#127.0.0.1#old/path#f#context-group"},
		{name: "ID has a different MGS address", id: "volume#lustrefs#127.0.0.2#context/path#f#context-group"},
		{name: "ID has different deletion metadata", id: "volume#lustrefs#127.0.0.1#context/path#t#stored-group"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			driver, mounter, backingDirectory := newNodeMountTestDriver(t)
			target := filepath.Join(t.TempDir(), "target")
			parameters := map[string]string{
				VolumeContextMGSIPAddress:               "127.0.0.1",
				VolumeContextSubDir:                     "context/path",
				VolumeContextResourceGroupName:          "context-group",
				VolumeContextInternalDynamicallyCreated: "f",
			}
			request := &csi.NodePublishVolumeRequest{
				VolumeId:      testCase.id,
				TargetPath:    target,
				VolumeContext: maps.Clone(parameters),
				VolumeCapability: &csi.VolumeCapability{
					AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
					AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
				},
			}

			volume, err := getVolume(request.GetVolumeId(), request.GetVolumeContext())

			require.NoError(t, err)
			assert.Equal(t, &lustreVolume{
				id:                testCase.id,
				name:              "volume",
				azureLustreName:   DefaultLustreFsName,
				mgsIPAddress:      "127.0.0.1",
				subDir:            "context/path",
				resourceGroupName: "context-group",
			}, volume, "context controls the mount without rewriting the opaque volume ID")

			response, err := driver.NodePublishVolume(t.Context(), request)

			require.NoError(t, err)
			assert.NotNil(t, response)
			internalTarget, err := getInternalMountPath(driver.workingMountDir, target)
			require.NoError(t, err)
			assert.Equal(t, []mount.FakeAction{
				{Action: "mount", Target: internalTarget, Source: "127.0.0.1@tcp:/lustrefs", FSType: "lustre"},
				{Action: "unmount", Target: internalTarget},
				{Action: "mount", Target: target, Source: "127.0.0.1@tcp:/lustrefs/context/path", FSType: "lustre"},
			}, mounter.GetLog())
			require.Len(t, mounter.MountPoints, 1)
			assert.Equal(t, "127.0.0.1@tcp:/lustrefs/context/path", mounter.MountPoints[0].Device)
			assert.DirExists(t, filepath.Join(backingDirectory, "0", "context", "path"))
			assert.NoDirExists(t, filepath.Join(backingDirectory, "0", "old"))
			assert.Equal(t, testCase.id, request.GetVolumeId())
			assert.Equal(t, parameters, request.GetVolumeContext())

			_, err = driver.NodeUnpublishVolume(t.Context(), &csi.NodeUnpublishVolumeRequest{VolumeId: testCase.id, TargetPath: target})

			require.NoError(t, err)
			assert.Empty(t, mounter.MountPoints)
			assert.DirExists(t, filepath.Join(backingDirectory, "0", "context", "path"), "unpublishing must preserve the created directory")
		})
	}
}

func TestNodePublishVolume(t *testing.T) {
	workingDirectory := t.TempDir()
	targetTest := filepath.Join(workingDirectory, "target_test")
	workingMountDir := filepath.Join(workingDirectory, "workingMountDir")
	internalTarget, err := getInternalMountPath(workingMountDir, targetTest)
	require.NoError(t, err)
	invalidTarget := filepath.Join(workingDirectory, "file")
	err = os.WriteFile(invalidTarget, nil, 0o600)
	require.NoError(t, err)

	volumeCap := csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER}
	metadataVolumeID := "vol_1#lustrefs#1.1.1.1#testNestedSubDir/${pod.metadata.name}/${pod.metadata.namespace}/${pod.metadata.uid}/${serviceAccount.metadata.name}/${pvc.metadata.name}/${pvc.metadata.namespace}/${pv.metadata.name}/testNestedSubDir"
	createDirError := status.Errorf(codes.Internal,
		"Could not mount target %q: mkdir %s: not a directory", invalidTarget, invalidTarget)
	lockKey := fmt.Sprintf("%s-%s", "vol_1#lustrefs#1.1.1.1#testSubDir", targetTest)
	tests := []struct {
		desc                 string
		setup                func(*testing.T, *Driver)
		req                  csi.NodePublishVolumeRequest
		mountError           error
		expectedErr          error
		expectedMountpoints  []mount.MountPoint
		expectedMountActions []mount.FakeAction
		cleanup              func(*Driver)
	}{
		{
			desc:                 "Volume capabilities missing",
			req:                  csi.NodePublishVolumeRequest{},
			expectedErr:          status.Error(codes.InvalidArgument, "Volume capability missing in request"),
			expectedMountpoints:  nil,
			expectedMountActions: []mount.FakeAction{},
		},
		{
			desc:                 "Volume ID missing",
			req:                  csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap}},
			expectedErr:          status.Error(codes.InvalidArgument, "Volume ID missing in request"),
			expectedMountpoints:  nil,
			expectedMountActions: []mount.FakeAction{},
		},
		{
			desc: "Volume context missing",
			req: csi.NodePublishVolumeRequest{
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:         "vol_1##",
				TargetPath:       targetTest,
			},
			expectedErr:          status.Error(codes.InvalidArgument, "Volume context must be provided"),
			expectedMountpoints:  nil,
			expectedMountActions: []mount.FakeAction{},
		},
		{
			desc: "Target path missing",
			req: csi.NodePublishVolumeRequest{
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:         "vol_1#lustrefs#",
				VolumeContext:    map[string]string{"fs-name": "lustrefs"},
			},
			expectedErr:          status.Error(codes.InvalidArgument, "Target path not provided"),
			expectedMountpoints:  nil,
			expectedMountActions: []mount.FakeAction{},
		},
		{
			desc: "MGS IP address missing",
			req: csi.NodePublishVolumeRequest{
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:         "vol_1#lustrefs#",
				TargetPath:       targetTest,
				VolumeContext:    map[string]string{"fs-name": "lustrefs"},
			},
			expectedErr:          status.Error(codes.InvalidArgument, "Context mgs-ip-address must be provided"),
			expectedMountpoints:  nil,
			expectedMountActions: []mount.FakeAction{},
		},
		{
			desc: "Valid request without lustre fs name",
			req: csi.NodePublishVolumeRequest{
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap, AccessType: &csi.VolumeCapability_Mount{
					Mount: &csi.VolumeCapability_MountVolume{MountFlags: []string{"noatime", "flock"}},
				}},
				VolumeId:      "vol_1##1.1.1.1",
				TargetPath:    targetTest,
				VolumeContext: map[string]string{"mgs-ip-address": "1.1.1.1"},
			},
			expectedErr:          nil,
			expectedMountpoints:  []mount.MountPoint{{Device: "1.1.1.1@tcp:/lustrefs", Path: targetTest, Type: "lustre", Opts: []string{"noatime", "flock"}}},
			expectedMountActions: []mount.FakeAction{{Action: "mount", Target: targetTest, Source: "1.1.1.1@tcp:/lustrefs", FSType: "lustre"}},
		},
		{
			desc: "three-field legacy ID mounts using its supplied context",
			req: csi.NodePublishVolumeRequest{
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap, AccessType: &csi.VolumeCapability_Mount{
					Mount: &csi.VolumeCapability_MountVolume{MountFlags: []string{"noatime", "flock"}},
				}},
				VolumeId:      "vol_1#lustrefs#1.1.1.1",
				TargetPath:    targetTest,
				VolumeContext: map[string]string{"mgs-ip-address": "1.1.1.1", "fs-name": "lustrefs"},
			},
			expectedErr:          nil,
			expectedMountpoints:  []mount.MountPoint{{Device: "1.1.1.1@tcp:/lustrefs", Path: targetTest, Type: "lustre", Opts: []string{"noatime", "flock"}}},
			expectedMountActions: []mount.FakeAction{{Action: "mount", Target: targetTest, Source: "1.1.1.1@tcp:/lustrefs", FSType: "lustre"}},
		},
		{
			desc: "Empty sub-dir",
			req: csi.NodePublishVolumeRequest{
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:         "vol_1#lustrefs#1.1.1.1#",
				TargetPath:       targetTest,
				VolumeContext:    map[string]string{"mgs-ip-address": "1.1.1.1", "fs-name": "lustrefs", "sub-dir": ""},
				Readonly:         false,
			},
			expectedErr:          status.Error(codes.InvalidArgument, "Context sub-dir must not be empty or root if provided"),
			expectedMountpoints:  nil,
			expectedMountActions: []mount.FakeAction{},
		},
		{
			desc: "Invalid root sub-dir",
			req: csi.NodePublishVolumeRequest{
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:         "vol_1#lustrefs#1.1.1.1#/",
				TargetPath:       targetTest,
				VolumeContext:    map[string]string{"mgs-ip-address": "1.1.1.1", "fs-name": "lustrefs", "sub-dir": "/"},
				Readonly:         false,
			},
			expectedErr:          status.Error(codes.InvalidArgument, "Context sub-dir must not be empty or root if provided"),
			expectedMountpoints:  nil,
			expectedMountActions: []mount.FakeAction{},
		},
		{
			desc: "Invalid sub-dir to parent",
			req: csi.NodePublishVolumeRequest{
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:         "vol_1#lustrefs#1.1.1.1#../../parentAttemptSubDir",
				TargetPath:       targetTest,
				VolumeContext:    map[string]string{"mgs-ip-address": "1.1.1.1", "fs-name": "lustrefs", "sub-dir": "../../parentAttemptSubDir"},
				Readonly:         false,
			},
			expectedErr:          status.Error(codes.InvalidArgument, "Context sub-dir must be strict subpath"),
			expectedMountpoints:  nil,
			expectedMountActions: []mount.FakeAction{},
		},
		{
			desc: "Valid request read only",
			req: csi.NodePublishVolumeRequest{
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap, AccessType: &csi.VolumeCapability_Mount{
					Mount: &csi.VolumeCapability_MountVolume{MountFlags: []string{"noatime", "flock"}},
				}},
				VolumeId:      "vol_1#lustrefs#1.1.1.1#testSubDir",
				TargetPath:    targetTest,
				VolumeContext: map[string]string{"mgs-ip-address": "1.1.1.1", "fs-name": "lustrefs", "sub-dir": subDir},
				Readonly:      true,
			},
			expectedErr:          nil,
			expectedMountpoints:  []mount.MountPoint{{Device: "1.1.1.1@tcp:/lustrefs/testSubDir", Path: targetTest, Type: "lustre", Opts: []string{"noatime", "flock", "ro"}}},
			expectedMountActions: []mount.FakeAction{{Action: "mount", Target: targetTest, Source: "1.1.1.1@tcp:/lustrefs/testSubDir", FSType: "lustre"}},
		},
		{
			desc: "Valid mount options, no sub-dir",
			req: csi.NodePublishVolumeRequest{
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap, AccessType: &csi.VolumeCapability_Mount{
					Mount: &csi.VolumeCapability_MountVolume{MountFlags: []string{"noatime", "flock"}},
				}},
				VolumeId:      "vol_1#lustrefs#1.1.1.1#",
				TargetPath:    targetTest,
				VolumeContext: map[string]string{"mgs-ip-address": "1.1.1.1", "fs-name": "lustrefs"},
				Readonly:      false,
			},
			expectedErr:          nil,
			expectedMountpoints:  []mount.MountPoint{{Device: "1.1.1.1@tcp:/lustrefs", Path: targetTest, Type: "lustre", Opts: []string{"noatime", "flock"}}},
			expectedMountActions: []mount.FakeAction{{Action: "mount", Target: targetTest, Source: "1.1.1.1@tcp:/lustrefs", FSType: "lustre"}},
		},
		{
			desc: "Valid mount options with dynamic provisioning",
			req: csi.NodePublishVolumeRequest{
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap, AccessType: &csi.VolumeCapability_Mount{
					Mount: &csi.VolumeCapability_MountVolume{MountFlags: []string{"noatime", "flock"}},
				}},
				VolumeId:      "vol_1#lustrefs#1.1.1.1##t#test-amlfilesystem-rg",
				TargetPath:    targetTest,
				VolumeContext: map[string]string{"mgs-ip-address": "1.1.1.1", "fs-name": "lustrefs", "amlfilesystem-name": "test-amlfilesystem-name", "resource-group-name": "test-amlfilesystem-rg", "created-by-dynamic-provisioning": "t"},
				Readonly:      false,
			},
			expectedErr:          nil,
			expectedMountpoints:  []mount.MountPoint{{Device: "1.1.1.1@tcp:/lustrefs", Path: targetTest, Type: "lustre", Opts: []string{"noatime", "flock"}}},
			expectedMountActions: []mount.FakeAction{{Action: "mount", Target: targetTest, Source: "1.1.1.1@tcp:/lustrefs", FSType: "lustre"}},
		},
		{
			desc: "Valid mount options with sub-dir",
			req: csi.NodePublishVolumeRequest{
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap, AccessType: &csi.VolumeCapability_Mount{
					Mount: &csi.VolumeCapability_MountVolume{MountFlags: []string{"noatime", "flock"}},
				}},
				VolumeId:      "vol_1#lustrefs#1.1.1.1#testSubDir",
				TargetPath:    targetTest,
				VolumeContext: map[string]string{"mgs-ip-address": "1.1.1.1", "fs-name": "lustrefs", "sub-dir": subDir},
				Readonly:      false,
			},
			expectedErr:         nil,
			expectedMountpoints: []mount.MountPoint{{Device: "1.1.1.1@tcp:/lustrefs/testSubDir", Path: targetTest, Type: "lustre", Opts: []string{"noatime", "flock"}}},
			expectedMountActions: []mount.FakeAction{
				{Action: "mount", Target: internalTarget, Source: "1.1.1.1@tcp:/lustrefs", FSType: "lustre"},
				{Action: "unmount", Target: internalTarget, Source: "", FSType: ""},
				{Action: "mount", Target: targetTest, Source: "1.1.1.1@tcp:/lustrefs/testSubDir", FSType: "lustre"},
			},
		},
		{
			desc: "Unexpected volume ID doesn't skip sub-dir creation",
			req: csi.NodePublishVolumeRequest{
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap, AccessType: &csi.VolumeCapability_Mount{
					Mount: &csi.VolumeCapability_MountVolume{MountFlags: []string{"noatime", "flock"}},
				}},
				VolumeId:      "vol_1",
				TargetPath:    targetTest,
				VolumeContext: map[string]string{"mgs-ip-address": "1.1.1.1", "fs-name": "lustrefs", "sub-dir": subDir},
				Readonly:      false,
			},
			expectedErr:         nil,
			expectedMountpoints: []mount.MountPoint{{Device: "1.1.1.1@tcp:/lustrefs/testSubDir", Path: targetTest, Type: "lustre", Opts: []string{"noatime", "flock"}}},
			expectedMountActions: []mount.FakeAction{
				{Action: "mount", Target: internalTarget, Source: "1.1.1.1@tcp:/lustrefs", FSType: "lustre"},
				{Action: "unmount", Target: internalTarget, Source: "", FSType: ""},
				{Action: "mount", Target: targetTest, Source: "1.1.1.1@tcp:/lustrefs/testSubDir", FSType: "lustre"},
			},
		},
		{
			desc: "Valid mount options with slashes in paths",
			req: csi.NodePublishVolumeRequest{
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap, AccessType: &csi.VolumeCapability_Mount{
					Mount: &csi.VolumeCapability_MountVolume{MountFlags: []string{"noatime", "flock"}},
				}},
				VolumeId:      "vol_1#lustrefs#1.1.1.1#testSubDir",
				TargetPath:    targetTest,
				VolumeContext: map[string]string{"mgs-ip-address": "1.1.1.1", "fs-name": "lustrefs/", "sub-dir": "/testSubDir/"},
				Readonly:      false,
			},
			expectedErr:         nil,
			expectedMountpoints: []mount.MountPoint{{Device: "1.1.1.1@tcp:/lustrefs/testSubDir", Path: targetTest, Type: "lustre", Opts: []string{"noatime", "flock"}}},
			expectedMountActions: []mount.FakeAction{
				{Action: "mount", Target: internalTarget, Source: "1.1.1.1@tcp:/lustrefs", FSType: "lustre"},
				{Action: "unmount", Target: internalTarget, Source: "", FSType: ""},
				{Action: "mount", Target: targetTest, Source: "1.1.1.1@tcp:/lustrefs/testSubDir", FSType: "lustre"},
			},
		},
		{
			desc: "Valid mount options with metadata",
			req: csi.NodePublishVolumeRequest{
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap, AccessType: &csi.VolumeCapability_Mount{
					Mount: &csi.VolumeCapability_MountVolume{MountFlags: []string{"noatime", "flock"}},
				}},
				VolumeId:   metadataVolumeID,
				TargetPath: targetTest,
				VolumeContext: map[string]string{
					"mgs-ip-address":                         "1.1.1.1",
					"fs-name":                                "lustrefs",
					"sub-dir":                                "testNestedSubDir/${pod.metadata.name}/${pod.metadata.namespace}/${pod.metadata.uid}/${serviceAccount.metadata.name}/${pvc.metadata.name}/${pvc.metadata.namespace}/${pv.metadata.name}/testNestedSubDir",
					"csi.storage.k8s.io/pod.name":            "testPodName",
					"csi.storage.k8s.io/pod.namespace":       "testPodNamespace",
					"csi.storage.k8s.io/pod.uid":             "testPodUid",
					"csi.storage.k8s.io/serviceAccount.name": "testServiceAccountName",
					"csi.storage.k8s.io/pvc/name":            "testPvcName",
					"csi.storage.k8s.io/pvc/namespace":       "testPvcNamespace",
					"csi.storage.k8s.io/pv/name":             "testPvName",
				},
				Readonly: false,
			},
			expectedErr: nil,
			expectedMountpoints: []mount.MountPoint{
				{
					Device: "1.1.1.1@tcp:/lustrefs/testNestedSubDir/testPodName/testPodNamespace/testPodUid/testServiceAccountName/testPvcName/testPvcNamespace/testPvName/testNestedSubDir",
					Path:   targetTest,
					Type:   "lustre",
					Opts:   []string{"noatime", "flock"},
				},
			},
			expectedMountActions: []mount.FakeAction{
				{Action: "mount", Target: filepath.Join(workingMountDir, targetTest), Source: "1.1.1.1@tcp:/lustrefs", FSType: "lustre"},
				{Action: "unmount", Target: filepath.Join(workingMountDir, targetTest), Source: "", FSType: ""},
				{
					Action: "mount",
					Target: targetTest,
					Source: "1.1.1.1@tcp:/lustrefs/testNestedSubDir/testPodName/testPodNamespace/testPodUid/testServiceAccountName/testPvcName/testPvcNamespace/testPvName/testNestedSubDir",
					FSType: "lustre",
				},
			},
		},
		{
			desc: "Valid mount options with duplicated readonly",
			req: csi.NodePublishVolumeRequest{
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap, AccessType: &csi.VolumeCapability_Mount{
					Mount: &csi.VolumeCapability_MountVolume{MountFlags: []string{"noatime", "flock", "ro"}},
				}},
				VolumeId:      "vol_1#lustrefs#1.1.1.1#testSubDir",
				TargetPath:    targetTest,
				VolumeContext: map[string]string{"mgs-ip-address": "1.1.1.1", "fs-name": "lustrefs", "sub-dir": subDir},
				Readonly:      true,
			},
			expectedErr:          nil,
			expectedMountpoints:  []mount.MountPoint{{Device: "1.1.1.1@tcp:/lustrefs/testSubDir", Path: targetTest, Type: "lustre", Opts: []string{"noatime", "flock", "ro"}}},
			expectedMountActions: []mount.FakeAction{{Action: "mount", Target: targetTest, Source: "1.1.1.1@tcp:/lustrefs/testSubDir", FSType: "lustre"}},
		},
		{
			desc: "Error creating directory",
			req: csi.NodePublishVolumeRequest{
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:         "vol_1#lustrefs#1.1.1.1#",
				TargetPath:       invalidTarget,
				VolumeContext:    map[string]string{"mgs-ip-address": "1.1.1.1", "fs-name": "lustrefs"},
				Readonly:         true,
			},
			expectedErr:          createDirError,
			expectedMountpoints:  nil,
			expectedMountActions: []mount.FakeAction{},
		},
		{
			desc: "Internal mount path already mounted",
			setup: func(t *testing.T, d *Driver) {
				t.Helper()
				d.workingMountDir = workingMountDir
				err := makeDir(filepath.Join(workingMountDir, targetTest))
				require.NoError(t, err)
				err = d.mounter.Mount("1.1.1.1@tcp:/lustrefs/existing", filepath.Join(workingMountDir, targetTest), "lustre", []string{"noatime", "flock"})
				require.NoError(t, err)
			},
			req: csi.NodePublishVolumeRequest{
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap, AccessType: &csi.VolumeCapability_Mount{
					Mount: &csi.VolumeCapability_MountVolume{MountFlags: []string{"noatime", "flock"}},
				}},
				VolumeId:      "vol_1#lustrefs#1.1.1.1#testSubDir",
				TargetPath:    targetTest,
				VolumeContext: map[string]string{"mgs-ip-address": "1.1.1.1", "fs-name": "lustrefs", "sub-dir": subDir},
				Readonly:      false,
			},
			expectedErr:         nil,
			expectedMountpoints: []mount.MountPoint{{Device: "1.1.1.1@tcp:/lustrefs/testSubDir", Path: targetTest, Type: "lustre", Opts: []string{"noatime", "flock"}}},
			expectedMountActions: []mount.FakeAction{
				{Action: "unmount", Target: filepath.Join(workingMountDir, targetTest), Source: "", FSType: ""},
				{Action: "mount", Target: filepath.Join(workingMountDir, targetTest), Source: "1.1.1.1@tcp:/lustrefs", FSType: "lustre"},
				{Action: "unmount", Target: filepath.Join(workingMountDir, targetTest), Source: "", FSType: ""},
				{Action: "mount", Target: targetTest, Source: "1.1.1.1@tcp:/lustrefs/testSubDir", FSType: "lustre"},
			},
		},
		{
			desc: "mount syscall failure removes the empty target and returns Internal",
			req: csi.NodePublishVolumeRequest{
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:         "vol_1#lustrefs#1.1.1.1#",
				TargetPath:       targetTest,
				VolumeContext:    map[string]string{"mgs-ip-address": "1.1.1.1", "fs-name": "lustrefs"},
				Readonly:         true,
			},
			mountError: errors.New("injected mount failure"),
			expectedErr: status.Errorf(codes.Internal,
				"Could not mount \"1.1.1.1@tcp:/lustrefs\" at %q: injected mount failure", targetTest),
			expectedMountpoints:  nil,
			expectedMountActions: []mount.FakeAction{},
		},
		{
			desc: "Error volume operation in progress",
			setup: func(t *testing.T, d *Driver) {
				t.Helper()
				require.True(t, d.volumeLocks.TryAcquire(lockKey), "setup must acquire the node-operation lock")
			},
			req: csi.NodePublishVolumeRequest{
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:         "vol_1#lustrefs#1.1.1.1#testSubDir",
				TargetPath:       targetTest,
				VolumeContext:    map[string]string{"mgs-ip-address": "1.1.1.1", "fs-name": "lustrefs", "sub-dir": subDir},
				Readonly:         false,
			},
			expectedErr:          status.Error(codes.Aborted, fmt.Sprintf(volumeOperationAlreadyExistsFmt, "vol_1#lustrefs#1.1.1.1#testSubDir")),
			expectedMountpoints:  nil,
			expectedMountActions: []mount.FakeAction{},
			cleanup: func(d *Driver) {
				d.volumeLocks.Release(lockKey)
			},
		},
		{
			desc: "Error failed ping to MGS",
			setup: func(_ *testing.T, d *Driver) {
				d.pingChecker = &fakePingChecker{err: status.Error(codes.FailedPrecondition, "MGS IP address is not reachable")}
			},
			req: csi.NodePublishVolumeRequest{
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:         "vol_1#lustrefs#1.1.1.1#",
				TargetPath:       targetTest,
				VolumeContext:    map[string]string{"mgs-ip-address": "1.1.1.1", "fs-name": "lustrefs"},
			},
			expectedErr:          status.Error(codes.FailedPrecondition, "MGS IP address is not reachable"),
			expectedMountpoints:  nil,
			expectedMountActions: []mount.FakeAction{},
		},
	}

	for i := range tests {
		d := NewFakeDriver(t)
		test := &tests[i]

		fakeMounter := &fakeMounter{mountError: test.mountError}
		preserveFakeUnmountedData(t, fakeMounter)
		fakeExec := &testingexec.FakeExec{ExactOrder: true}
		d.mounter = &mount.SafeFormatAndMount{
			Interface: fakeMounter,
			Exec:      fakeExec,
		}
		forceMounter, ok := d.mounter.Interface.(mount.MounterForceUnmounter)
		require.True(t, ok, "Mounter should implement MounterForceUnmounter")
		d.forceMounter = &forceMounter
		d.workingMountDir = workingMountDir
		err := makeDir(targetTest)
		require.NoError(t, err)
		t.Run(test.desc, func(t *testing.T) {
			if test.setup != nil {
				test.setup(t, d)
			}
			fakeMounter.ResetLog()
			_, err = d.NodePublishVolume(t.Context(), &test.req)
			require.ErrorIs(t, err, test.expectedErr, "publish outcome must match this request's scenario")

			mountPoints, err := d.mounter.List()
			require.NoError(t, err)
			assert.Equal(t, test.expectedMountpoints, mountPoints, "Desc: %s - Incorrect mount points: %v - Expected: %v", test.desc, mountPoints, test.expectedMountpoints)
			mountActions := fakeMounter.GetLog()
			assert.Equal(t, test.expectedMountActions, mountActions, "Desc: %s - Incorrect mount actions: %v - Expected: %v", test.desc, mountActions, test.expectedMountActions)
		})

		if test.cleanup != nil {
			test.cleanup(d)
		}

		err = d.mounter.Unmount(d.workingMountDir)
		require.NoError(t, err)
		err = os.RemoveAll(d.workingMountDir)
		require.NoError(t, err)
		err = d.mounter.Unmount(targetTest)
		require.NoError(t, err)
		err = os.RemoveAll(targetTest)
		require.NoError(t, err)
	}
}

func TestNodeUnpublishVolume(t *testing.T) {
	workingDirectory := t.TempDir()
	targetTest := filepath.Join(workingDirectory, "target_test")
	workingMountDir := filepath.Join(workingDirectory, "workingMountDir")
	lockKey := fmt.Sprintf("%s-%s", "vol_1#lustrefs#1.1.1.1#testSubDir", targetTest)

	tests := []struct {
		desc                 string
		setup                func(*testing.T, *Driver)
		req                  csi.NodeUnpublishVolumeRequest
		expectedErr          error
		expectExistingSubDir bool
		expectUnmountedData  bool
		expectedMountpoints  []mount.MountPoint
		expectedMountActions []mount.FakeAction
		cleanup              func(*Driver)
	}{
		{
			desc:                 "Volume ID missing",
			req:                  csi.NodeUnpublishVolumeRequest{TargetPath: targetTest},
			expectedErr:          status.Error(codes.InvalidArgument, "Volume ID missing in request"),
			expectExistingSubDir: false,
			expectedMountpoints:  nil,
			expectedMountActions: []mount.FakeAction{},
		},
		{
			desc:                 "Target missing",
			req:                  csi.NodeUnpublishVolumeRequest{VolumeId: "vol_1"},
			expectedErr:          status.Error(codes.InvalidArgument, "Target path missing in request"),
			expectExistingSubDir: false,
			expectedMountpoints:  nil,
			expectedMountActions: []mount.FakeAction{},
		},
		{
			desc:                 "Cannot find mount point",
			req:                  csi.NodeUnpublishVolumeRequest{TargetPath: targetTest, VolumeId: "vol_1#lustrefs#1.1.1.1#testSubDir"},
			expectedErr:          nil,
			expectExistingSubDir: false,
			expectedMountpoints:  nil,
			expectedMountActions: []mount.FakeAction{},
		},
		{
			desc: "unpublish a previously mounted three-field legacy ID",
			setup: func(t *testing.T, d *Driver) {
				t.Helper()
				volumeCap := csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER}
				req := csi.NodePublishVolumeRequest{
					VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap, AccessType: &csi.VolumeCapability_Mount{
						Mount: &csi.VolumeCapability_MountVolume{MountFlags: []string{"noatime", "flock"}},
					}},
					VolumeId:      "vol_1#lustrefs#1.1.1.1",
					TargetPath:    targetTest,
					VolumeContext: map[string]string{"mgs-ip-address": "1.1.1.1", "fs-name": "lustrefs"},
					Readonly:      false,
				}
				_, err := d.NodePublishVolume(t.Context(), &req)
				require.NoError(t, err)
			},
			req:                  csi.NodeUnpublishVolumeRequest{TargetPath: targetTest, VolumeId: "vol_1#lustrefs#1.1.1.1"},
			expectedErr:          nil,
			expectExistingSubDir: false,
			expectedMountpoints:  []mount.MountPoint{},
			expectedMountActions: []mount.FakeAction{
				{Action: "unmount", Target: targetTest, Source: "", FSType: ""},
			},
		},
		{
			desc: "Error volume operation in progress",
			setup: func(t *testing.T, d *Driver) {
				t.Helper()
				require.True(t, d.volumeLocks.TryAcquire(lockKey), "setup must acquire the node-operation lock")
			},
			req:                  csi.NodeUnpublishVolumeRequest{TargetPath: targetTest, VolumeId: "vol_1#lustrefs#1.1.1.1#testSubDir"},
			expectedErr:          status.Error(codes.Aborted, fmt.Sprintf(volumeOperationAlreadyExistsFmt, "vol_1#lustrefs#1.1.1.1#testSubDir")),
			expectExistingSubDir: false,
			expectedMountpoints:  nil,
			expectedMountActions: []mount.FakeAction{},
			cleanup: func(d *Driver) {
				d.volumeLocks.Release(lockKey)
			},
		},
		{
			desc: "Valid request with sub-dir",
			setup: func(t *testing.T, d *Driver) {
				t.Helper()
				volumeCap := csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER}
				req := csi.NodePublishVolumeRequest{
					VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap, AccessType: &csi.VolumeCapability_Mount{
						Mount: &csi.VolumeCapability_MountVolume{MountFlags: []string{"noatime", "flock"}},
					}},
					VolumeId:      "vol_1#lustrefs#1.1.1.1#testSubDir",
					TargetPath:    targetTest,
					VolumeContext: map[string]string{"mgs-ip-address": "1.1.1.1", "fs-name": "lustrefs", "sub-dir": subDir},
					Readonly:      false,
				}
				_, err := d.NodePublishVolume(t.Context(), &req)
				require.NoError(t, err)
			},
			req:                  csi.NodeUnpublishVolumeRequest{TargetPath: targetTest, VolumeId: "vol_1#lustrefs#1.1.1.1#testSubDir"},
			expectedErr:          nil,
			expectExistingSubDir: false,
			expectUnmountedData:  true,
			expectedMountpoints:  []mount.MountPoint{},
			expectedMountActions: []mount.FakeAction{
				{Action: "unmount", Target: targetTest, Source: "", FSType: ""},
			},
		},
		{
			desc: "unrecognized ID unmounts the target but preserves an unrelated internal directory",
			setup: func(t *testing.T, d *Driver) {
				t.Helper()
				err := makeDir(targetTest)
				require.NoError(t, err)
				err = makeDir(filepath.Join(workingMountDir, targetTest, subDir))
				require.NoError(t, err)
				err = d.mounter.Mount("1.1.1.1@tcp:/lustrefs/"+subDir, targetTest, "lustre", []string{"noatime", "flock"})
				require.NoError(t, err)
			},
			req:                  csi.NodeUnpublishVolumeRequest{TargetPath: targetTest, VolumeId: "vol_1"},
			expectedErr:          nil,
			expectExistingSubDir: true,
			expectedMountpoints:  []mount.MountPoint{},
			expectedMountActions: []mount.FakeAction{
				{Action: "unmount", Target: targetTest, Source: "", FSType: ""},
			},
		},
	}

	for i := range tests {
		d := NewFakeDriver(t)
		d.workingMountDir = workingMountDir
		test := &tests[i]
		fakeMounter := &fakeMounter{}
		backingDirectory := preserveFakeUnmountedData(t, fakeMounter)
		fakeExec := &testingexec.FakeExec{ExactOrder: true}
		d.mounter = &mount.SafeFormatAndMount{
			Interface: fakeMounter,
			Exec:      fakeExec,
		}
		forceMounter, ok := d.mounter.Interface.(mount.MounterForceUnmounter)
		require.True(t, ok, "Mounter should implement MounterForceUnmounter")
		d.forceMounter = &forceMounter
		err := makeDir(targetTest)
		require.NoError(t, err)

		t.Run(test.desc, func(t *testing.T) {
			if test.setup != nil {
				test.setup(t, d)
			}
			fakeMounter.ResetLog()
			_, err := d.NodeUnpublishVolume(t.Context(), &test.req)
			require.ErrorIs(t, err, test.expectedErr, "unpublish outcome must match this request's scenario")
			mountPoints, err := d.mounter.List()
			require.NoError(t, err)
			assert.Equal(t, test.expectedMountpoints, mountPoints, "Desc: %s - Incorrect mount points: %v - Expected: %v", test.desc, mountPoints, test.expectedMountpoints)
			mountActions := fakeMounter.GetLog()
			assert.Equal(t, test.expectedMountActions, mountActions, "Desc: %s - Incorrect mount actions: %v - Expected: %v", test.desc, mountActions, test.expectedMountActions)
			internalMountDir := filepath.Join(d.workingMountDir, targetTest)
			if test.expectedErr == nil {
				subDirPath := filepath.Join(internalMountDir, subDir)

				if test.expectExistingSubDir {
					assert.DirExists(t, subDirPath, "Expected sub-dir %q to be created", subDirPath)
				} else {
					assert.NoDirExists(t, subDirPath, "Expected sub-dir %q not to exist", subDirPath)
				}
				if test.expectUnmountedData {
					assert.DirExists(t, filepath.Join(backingDirectory, "0", subDir), "unmount must preserve the filesystem's subdirectory")
				}
			}
			err = d.mounter.Unmount(internalMountDir)
			require.NoError(t, err)
			err = os.RemoveAll(internalMountDir)
			require.NoError(t, err)
		})
		if test.cleanup != nil {
			test.cleanup(d)
		}

		err = d.mounter.Unmount(d.workingMountDir)
		require.NoError(t, err)
		err = os.RemoveAll(d.workingMountDir)
		require.NoError(t, err)
		err = d.mounter.Unmount(targetTest)
		require.NoError(t, err)
		err = os.RemoveAll(targetTest)
		require.NoError(t, err)
	}
}

func makeDir(pathname string) error {
	err := os.MkdirAll(pathname, os.FileMode(0o755))
	if err != nil {
		if !os.IsExist(err) {
			return err
		}
	}
	return nil
}

func TestMakeDir(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target")
	file := filepath.Join(root, "file")
	require.NoError(t, os.WriteFile(file, []byte("not a directory"), 0o600))
	// Successfully create directory
	err := makeDir(target)
	require.NoError(t, err)

	// Failed case
	err = makeDir(file)
	require.ErrorAs(t, err, new(*os.PathError))
}

func NewSafeMounter() *mount.SafeFormatAndMount {
	return &mount.SafeFormatAndMount{
		Interface: mount.New(""),
	}
}

func TestNewSafeMounter(t *testing.T) {
	mounter := NewSafeMounter()
	require.NotNil(t, mounter)
	assert.NotNil(t, mounter.Interface)
}

func TestNodeGetVolumeStats(t *testing.T) {
	nonexistedPath := filepath.Join(t.TempDir(), "missing")
	fakePath := t.TempDir()

	tests := []struct {
		desc        string
		req         csi.NodeGetVolumeStatsRequest
		expectedErr error
	}{
		{
			desc:        "[Error] Volume ID missing",
			req:         csi.NodeGetVolumeStatsRequest{VolumePath: targetTest},
			expectedErr: status.Error(codes.InvalidArgument, "NodeGetVolumeStats volume ID was empty"),
		},
		{
			desc:        "[Error] VolumePath missing",
			req:         csi.NodeGetVolumeStatsRequest{VolumeId: "vol_1"},
			expectedErr: status.Error(codes.InvalidArgument, "NodeGetVolumeStats volume path was empty"),
		},
		{
			desc:        "[Error] Incorrect volume path",
			req:         csi.NodeGetVolumeStatsRequest{VolumePath: nonexistedPath, VolumeId: "vol_1"},
			expectedErr: status.Errorf(codes.NotFound, "path %s does not exist", nonexistedPath),
		},
		{
			desc:        "[Success] Standard success",
			req:         csi.NodeGetVolumeStatsRequest{VolumePath: fakePath, VolumeId: "vol_1"},
			expectedErr: nil,
		},
	}

	d := NewFakeDriver(t)

	for i := range tests {
		test := &tests[i]
		t.Run(test.desc, func(t *testing.T) {
			actual, err := d.NodeGetVolumeStats(t.Context(), &test.req)
			if test.expectedErr != nil {
				require.ErrorIs(t, err, test.expectedErr)
				assert.Nil(t, actual)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, actual)
			require.Len(t, actual.GetUsage(), 2)
			assert.Equal(t, csi.VolumeUsage_BYTES, actual.GetUsage()[0].GetUnit())
			assert.Equal(t, csi.VolumeUsage_INODES, actual.GetUsage()[1].GetUnit())
			for _, usage := range actual.GetUsage() {
				assert.GreaterOrEqual(t, usage.GetAvailable(), int64(0))
				assert.GreaterOrEqual(t, usage.GetTotal(), int64(0))
				assert.GreaterOrEqual(t, usage.GetUsed(), int64(0))
			}
		})
	}
}

func TestNodeGetVolumeStatsStatfsFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dangling")
	require.NoError(t, os.Symlink(filepath.Join(t.TempDir(), "missing"), path))

	d := NewFakeDriver(t)
	actual, err := d.NodeGetVolumeStats(t.Context(), &csi.NodeGetVolumeStatsRequest{
		VolumeId:   "vol_1",
		VolumePath: path,
	})
	require.Error(t, err)
	assert.Equal(t, codes.Internal, status.Code(err))
	require.ErrorContains(t, err, "failed to get metrics: statfs")
	assert.Nil(t, actual)
}

func TestNodeGetVolumeStatsLstatFailure(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))

	d := NewFakeDriver(t)
	actual, err := d.NodeGetVolumeStats(t.Context(), &csi.NodeGetVolumeStatsRequest{
		VolumeId:   "vol_1",
		VolumePath: filepath.Join(file, "child"),
	})
	require.Error(t, err)
	assert.Equal(t, codes.Internal, status.Code(err))
	require.ErrorContains(t, err, "failed to stat file")
	assert.Nil(t, actual)
}

func TestEnsureStrictSubpath(t *testing.T) {
	cases := []struct {
		desc           string
		subPath        string
		expectedResult bool
	}{
		{
			desc:           "valid subpath",
			subPath:        "subPath",
			expectedResult: true,
		},
		{
			desc:           "valid subpath, does not actually get to parent",
			subPath:        "subPath/../otherSubPath",
			expectedResult: true,
		},
		{
			desc:           "invalid subpath, leading slash",
			subPath:        "/subPath",
			expectedResult: false,
		},
		{
			desc:           "invalid subpath, attempts to go to parent",
			subPath:        "../subPath",
			expectedResult: false,
		},
		{
			desc:           "invalid subpath, same as parent",
			subPath:        "./",
			expectedResult: false,
		},
		{
			desc:           "invalid subpath, empty",
			subPath:        "",
			expectedResult: false,
		},
	}
	for _, test := range cases {
		t.Run(test.desc, func(t *testing.T) {
			actualResult := ensureStrictSubpath(test.subPath)

			assert.Equal(t, test.expectedResult, actualResult, "Desc: %s - Incorrect lustre volume: %v - Expected: %v", test.desc, actualResult, test.expectedResult)
		})
	}
}

func TestGetInternalVolumePath(t *testing.T) {
	cases := []struct {
		desc            string
		workingMountDir string
		mountPath       string
		subDirPath      string
		result          string
		expectedErr     error
	}{
		{
			desc:            "empty sub-dir",
			workingMountDir: "/tmp",
			mountPath:       targetTest,
			subDirPath:      "",
			result:          "",
			expectedErr:     status.Error(codes.InvalidArgument, "sub-dir \"\" must be strict subpath"),
		},
		{
			desc:            "valid sub-dir",
			workingMountDir: "/tmp",
			mountPath:       targetTest,
			subDirPath:      "testSubDir",
			result:          filepath.Join("/tmp", "target_test/testSubDir"),
			expectedErr:     nil,
		},
		{
			desc:            "valid volume with multiple sub-dir levels",
			workingMountDir: "/tmp",
			mountPath:       targetTest,
			subDirPath:      "testSubDir/nestedSubDir",
			result:          filepath.Join("/tmp", "target_test/testSubDir/nestedSubDir"),
			expectedErr:     nil,
		},
		{
			desc:            "invalid sub-dir that would go to parent dir",
			workingMountDir: "/tmp",
			mountPath:       targetTest,
			subDirPath:      "../testSubDir",
			result:          "",
			expectedErr:     status.Error(codes.InvalidArgument, "sub-dir \"../testSubDir\" must be strict subpath"),
		},
	}

	for _, test := range cases {
		t.Run(test.desc, func(t *testing.T) {
			path, err := getInternalVolumePath(test.workingMountDir, test.mountPath, test.subDirPath)
			require.ErrorIs(t, err, test.expectedErr)
			assert.Equal(t, test.result, path)
		})
	}
}

func TestGetInternalMountPath(t *testing.T) {
	cases := []struct {
		desc            string
		workingMountDir string
		mountPath       string
		result          string
		expectedErr     error
	}{
		{
			desc:            "empty mount path",
			workingMountDir: "/tmp",
			mountPath:       "",
			result:          "",
			expectedErr:     status.Error(codes.Internal, "invalid mount path \"\""),
		},
		{
			desc:            "valid mount path",
			workingMountDir: "/tmp",
			mountPath:       "/mount_path",
			result:          filepath.Join("/tmp", "mount_path"),
			expectedErr:     nil,
		},
		{
			desc:            "invalid path that would go to parent dir",
			workingMountDir: "/tmp",
			mountPath:       "../invalid",
			result:          "",
			expectedErr:     status.Error(codes.Internal, "invalid mount path \"../invalid\""),
		},
	}

	for _, test := range cases {
		t.Run(test.desc, func(t *testing.T) {
			path, err := getInternalMountPath(test.workingMountDir, test.mountPath)
			require.ErrorIs(t, err, test.expectedErr)
			assert.Equal(t, test.result, path)
		})
	}
}

func TestNewLustreVolume(t *testing.T) {
	cases := []struct {
		desc                 string
		id                   string
		volName              string
		params               map[string]string
		expectedLustreVolume *lustreVolume
		expectedErr          error
	}{
		{
			desc:    "valid context, no sub-dir",
			id:      "vol_1#lustrefs#1.1.1.1#",
			volName: "vol_1",
			params: map[string]string{
				"mgs-ip-address": "1.1.1.1",
				"fs-name":        "lustrefs",
			},
			expectedLustreVolume: &lustreVolume{
				id:              "vol_1#lustrefs#1.1.1.1#",
				name:            "vol_1",
				azureLustreName: "lustrefs",
				mgsIPAddress:    "1.1.1.1",
				subDir:          "",
			},
		},
		{
			desc:    "valid context with dynamic provisioning",
			id:      "vol_1#lustrefs#1.1.1.1##t#test-amlfilesystem-rg",
			volName: "vol_1",
			params: map[string]string{
				"mgs-ip-address":                  "1.1.1.1",
				"fs-name":                         "lustrefs",
				"amlfilesystem-name":              "test-amlfilesystem-name",
				"resource-group-name":             "test-amlfilesystem-rg",
				"created-by-dynamic-provisioning": "t",
			},
			expectedLustreVolume: &lustreVolume{
				id:                           "vol_1#lustrefs#1.1.1.1##t#test-amlfilesystem-rg",
				name:                         "vol_1",
				azureLustreName:              "lustrefs",
				mgsIPAddress:                 "1.1.1.1",
				subDir:                       "",
				resourceGroupName:            "test-amlfilesystem-rg",
				createdByDynamicProvisioning: true,
			},
		},
		{
			desc:    "valid context not created by dynamic provisioning",
			id:      "vol_1#lustrefs#1.1.1.1##f#test-amlfilesystem-rg",
			volName: "vol_1",
			params: map[string]string{
				"mgs-ip-address":                  "1.1.1.1",
				"fs-name":                         "lustrefs",
				"amlfilesystem-name":              "test-amlfilesystem-name",
				"resource-group-name":             "test-amlfilesystem-rg",
				"created-by-dynamic-provisioning": "f",
			},
			expectedLustreVolume: &lustreVolume{
				id:                           "vol_1#lustrefs#1.1.1.1##f#test-amlfilesystem-rg",
				name:                         "vol_1",
				azureLustreName:              "lustrefs",
				mgsIPAddress:                 "1.1.1.1",
				subDir:                       "",
				resourceGroupName:            "test-amlfilesystem-rg",
				createdByDynamicProvisioning: false,
			},
		},
		{
			desc:    "ignore invalid 'created by dynamic provisioning' value",
			id:      "vol_1#lustrefs#1.1.1.1##unknown#test-amlfilesystem-rg",
			volName: "vol_1",
			params: map[string]string{
				"mgs-ip-address":                  "1.1.1.1",
				"fs-name":                         "lustrefs",
				"amlfilesystem-name":              "test-amlfilesystem-name",
				"resource-group-name":             "test-amlfilesystem-rg",
				"created-by-dynamic-provisioning": "unknown",
			},
			expectedLustreVolume: &lustreVolume{
				id:                           "vol_1#lustrefs#1.1.1.1##unknown#test-amlfilesystem-rg",
				name:                         "vol_1",
				azureLustreName:              "lustrefs",
				mgsIPAddress:                 "1.1.1.1",
				subDir:                       "",
				resourceGroupName:            "test-amlfilesystem-rg",
				createdByDynamicProvisioning: false,
			},
		},
		{
			desc:    "dynamic provisioning empty string defaults to false",
			id:      "vol_1#lustrefs#1.1.1.1##f#test-amlfilesystem-rg",
			volName: "vol_1",
			params: map[string]string{
				"mgs-ip-address":                  "1.1.1.1",
				"fs-name":                         "lustrefs",
				"amlfilesystem-name":              "test-amlfilesystem-name",
				"resource-group-name":             "test-amlfilesystem-rg",
				"created-by-dynamic-provisioning": "",
			},
			expectedLustreVolume: &lustreVolume{
				id:                           "vol_1#lustrefs#1.1.1.1##f#test-amlfilesystem-rg",
				name:                         "vol_1",
				azureLustreName:              "lustrefs",
				mgsIPAddress:                 "1.1.1.1",
				subDir:                       "",
				resourceGroupName:            "test-amlfilesystem-rg",
				createdByDynamicProvisioning: false,
			},
		},
		{
			desc:    "invalid dynamic provisioning value 'true' defaults to false",
			id:      "vol_1#lustrefs#1.1.1.1##f#test-amlfilesystem-rg",
			volName: "vol_1",
			params: map[string]string{
				"mgs-ip-address":                  "1.1.1.1",
				"fs-name":                         "lustrefs",
				"amlfilesystem-name":              "test-amlfilesystem-name",
				"resource-group-name":             "test-amlfilesystem-rg",
				"created-by-dynamic-provisioning": "true",
			},
			expectedLustreVolume: &lustreVolume{
				id:                           "vol_1#lustrefs#1.1.1.1##f#test-amlfilesystem-rg",
				name:                         "vol_1",
				azureLustreName:              "lustrefs",
				mgsIPAddress:                 "1.1.1.1",
				subDir:                       "",
				resourceGroupName:            "test-amlfilesystem-rg",
				createdByDynamicProvisioning: false,
			},
		},
		{
			desc:    "case insensitive parameter key handling",
			id:      "vol_1#lustrefs#1.1.1.1##t#test-amlfilesystem-rg",
			volName: "vol_1",
			params: map[string]string{
				"MGS-IP-ADDRESS":                  "1.1.1.1",
				"FS-NAME":                         "lustrefs",
				"RESOURCE-GROUP-NAME":             "test-amlfilesystem-rg",
				"CREATED-BY-DYNAMIC-PROVISIONING": "t",
			},
			expectedLustreVolume: &lustreVolume{
				id:                           "vol_1#lustrefs#1.1.1.1##t#test-amlfilesystem-rg",
				name:                         "vol_1",
				azureLustreName:              "lustrefs",
				mgsIPAddress:                 "1.1.1.1",
				subDir:                       "",
				resourceGroupName:            "test-amlfilesystem-rg",
				createdByDynamicProvisioning: true,
			},
		},
		{
			desc:    "uppercase dynamic provisioning value 'T' is not case insensitive",
			id:      "vol_1#lustrefs#1.1.1.1##T#test-amlfilesystem-rg",
			volName: "vol_1",
			params: map[string]string{
				"mgs-ip-address":                  "1.1.1.1",
				"fs-name":                         "lustrefs",
				"resource-group-name":             "test-amlfilesystem-rg",
				"created-by-dynamic-provisioning": "T",
			},
			expectedLustreVolume: &lustreVolume{
				id:                           "vol_1#lustrefs#1.1.1.1##T#test-amlfilesystem-rg",
				name:                         "vol_1",
				azureLustreName:              "lustrefs",
				mgsIPAddress:                 "1.1.1.1",
				subDir:                       "",
				resourceGroupName:            "test-amlfilesystem-rg",
				createdByDynamicProvisioning: false,
			},
		},
		{
			desc:    "valid context with sub-dir",
			id:      "vol_1#lustrefs#1.1.1.1#testSubDir",
			volName: "vol_1",
			params: map[string]string{
				"mgs-ip-address": "1.1.1.1",
				"fs-name":        "lustrefs",
				"sub-dir":        "testSubDir",
			},
			expectedLustreVolume: &lustreVolume{
				id:              "vol_1#lustrefs#1.1.1.1#testSubDir",
				name:            "vol_1",
				azureLustreName: "lustrefs",
				mgsIPAddress:    "1.1.1.1",
				subDir:          "testSubDir",
			},
		},
		{
			desc:    "invalid parameter is ignored",
			id:      "vol_1#lustrefs#1.1.1.1#",
			volName: "vol_1",
			params: map[string]string{
				"mgs-ip-address":    "1.1.1.1",
				"fs-name":           "lustrefs",
				"invalid-parameter": "value",
			},
			expectedLustreVolume: &lustreVolume{
				id:              "vol_1#lustrefs#1.1.1.1#",
				name:            "vol_1",
				azureLustreName: "lustrefs",
				mgsIPAddress:    "1.1.1.1",
				subDir:          "",
			},
			expectedErr: nil,
		},
		{
			desc:    "incorrect volume id is ignored for context",
			id:      "vol_1#otherfs#2.2.2.2#otherSubDir",
			volName: "vol_1",
			params: map[string]string{
				"mgs-ip-address": "1.1.1.1",
				"fs-name":        "lustrefs",
				"sub-dir":        "testSubDir",
			},
			expectedLustreVolume: &lustreVolume{
				id:              "vol_1#otherfs#2.2.2.2#otherSubDir",
				name:            "vol_1",
				azureLustreName: "lustrefs",
				mgsIPAddress:    "1.1.1.1",
				subDir:          "testSubDir",
			},
			expectedErr: nil,
		},
		{
			desc:    "sub-dir cannot be empty",
			id:      "vol_1#lustrefs#1.1.1.1#",
			volName: "vol_1",
			params: map[string]string{
				"mgs-ip-address": "1.1.1.1",
				"fs-name":        "lustrefs",
				"sub-dir":        "",
			},
			expectedErr: status.Error(codes.InvalidArgument, "Context sub-dir must not be empty or root if provided"),
		},
		{
			desc:    "sub-dir cannot be root",
			id:      "vol_1#lustrefs#1.1.1.1#/",
			volName: "vol_1",
			params: map[string]string{
				"mgs-ip-address": "1.1.1.1",
				"fs-name":        "lustrefs",
				"sub-dir":        "/",
			},
			expectedErr: status.Error(codes.InvalidArgument, "Context sub-dir must not be empty or root if provided"),
		},
		{
			desc:    "MGS address cannot be a hostname",
			id:      "vol_1#lustrefs#mgs.example.com#",
			volName: "vol_1",
			params: map[string]string{
				"mgs-ip-address": "mgs.example.com",
				"fs-name":        "lustrefs",
			},
			expectedErr: status.Error(codes.InvalidArgument, `Context mgs-ip-address "mgs.example.com" must be a valid IPv4 address`),
		},
		{
			desc:    "MGS address cannot be an option",
			id:      "vol_1#lustrefs#--help#",
			volName: "vol_1",
			params: map[string]string{
				"mgs-ip-address": "--help",
				"fs-name":        "lustrefs",
			},
			expectedErr: status.Error(codes.InvalidArgument, `Context mgs-ip-address "--help" must be a valid IPv4 address`),
		},
		{
			desc:    "MGS address cannot contain whitespace",
			id:      "vol_1#lustrefs#1.1.1.1 #",
			volName: "vol_1",
			params: map[string]string{
				"mgs-ip-address": "1.1.1.1 ",
				"fs-name":        "lustrefs",
			},
			expectedErr: status.Error(codes.InvalidArgument, `Context mgs-ip-address "1.1.1.1 " must be a valid IPv4 address`),
		},
		{
			desc:    "MGS address cannot be IPv6",
			id:      "vol_1#lustrefs#2001:db8::1#",
			volName: "vol_1",
			params: map[string]string{
				"mgs-ip-address": "2001:db8::1",
				"fs-name":        "lustrefs",
			},
			expectedErr: status.Error(codes.InvalidArgument, `Context mgs-ip-address "2001:db8::1" must be a valid IPv4 address`),
		},
	}

	for _, test := range cases {
		t.Run(test.desc, func(t *testing.T) {
			vol, err := newLustreVolume(test.id, test.volName, test.params)
			require.ErrorIs(t, err, test.expectedErr)
			assert.Equal(t, test.expectedLustreVolume, vol, "Desc: %s - Incorrect lustre volume: %v - Expected: %v", test.desc, vol, test.expectedLustreVolume)
		})
	}
}

func TestNodeStageVolume(t *testing.T) {
	d := NewFakeDriver(t)
	req := csi.NodeStageVolumeRequest{}
	resp, err := d.NodeStageVolume(t.Context(), &req)
	assert.Nil(t, resp)
	require.ErrorContains(t, err, "not implemented")
	assert.Equal(t, codes.Unimplemented, status.Code(err))
}

func TestNodeUnstageVolume(t *testing.T) {
	d := NewFakeDriver(t)
	req := csi.NodeUnstageVolumeRequest{}
	resp, err := d.NodeUnstageVolume(t.Context(), &req)
	assert.Nil(t, resp)
	require.ErrorContains(t, err, "not implemented")
	assert.Equal(t, codes.Unimplemented, status.Code(err))
}
