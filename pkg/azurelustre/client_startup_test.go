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
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/pborman/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	mount "k8s.io/mount-utils"
)

func testClientStartup(t *testing.T) *clientStartup {
	t.Helper()
	return &clientStartup{
		dir:           t.TempDir(),
		identity:      uuid.New() + " " + uuid.New() + " 2.17.0_target",
		supported:     map[string]bool{"2.17.0_target": true, "2.17.0_resident": true},
		readFile:      func(string) ([]byte, error) { return []byte("2.17.0_resident\n"), nil },
		install:       func(context.Context) error { return nil },
		probe:         func(context.Context) error { return nil },
		retryDelay:    time.Millisecond,
		probeInterval: time.Millisecond,
	}
}

func TestClientStartupConstructionValidatesIdentityAndClearsOldReadiness(t *testing.T) {
	_, err := newClientStartup(t.TempDir(), "2.17.0_target", nil)
	require.ErrorContains(t, err, "private /run/azurelustre-startup volume")
	for _, scenario := range []string{"valid", "invalid boot", "invalid Pod", "missing desired build", "readiness cannot be cleared"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			boot, pod, desired := uuid.New(), uuid.New(), "2.17.0_target"
			ready := filepath.Join(dir, "driver-ready")
			require.NoError(t, os.WriteFile(ready, []byte("old Pod and boot"), 0o600))
			switch scenario {
			case "invalid boot":
				boot = "invalid"
			case "invalid Pod":
				pod = ""
			case "missing desired build":
				desired = ""
			case "readiness cannot be cleared":
				require.NoError(t, os.Remove(ready))
				require.NoError(t, os.Mkdir(ready, 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(ready, "blocker"), nil, 0o600))
			}
			s, err := newClientStartupState(dir, desired, []string{"2.17.0_resident"}, boot, pod)
			if scenario != "valid" {
				require.Error(t, err)
				if s != nil {
					require.Error(t, (&Driver{clientStartup: s}).checkClientStartup())
				}
				return
			}
			require.NoError(t, err)
			require.NoFileExists(t, ready, "a new Pod must not adopt a predecessor's readiness")
			require.Error(t, (&Driver{clientStartup: s}).checkClientStartup(), "construction alone cannot authorize fresh mounts")
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			require.ErrorIs(t, s.install(ctx), context.Canceled, "the production installer must honor cancellation before executing")
			require.ErrorIs(t, s.probe(ctx), context.Canceled, "the production probe must honor cancellation before executing")
			for _, loaded := range []string{desired, "2.17.0_resident", "2.17.0_unqualified"} {
				s.readFile = func(string) ([]byte, error) { return []byte(loaded), nil }
				_, err := s.loadedClient()
				if loaded == "2.17.0_unqualified" {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
			}
		})
	}
}

func TestClientStartupRefusesReadinessWhenPersistenceFails(t *testing.T) {
	for _, scenario := range []string{"state directory missing", "readiness replaced by directory"} {
		t.Run(scenario, func(t *testing.T) {
			s := testClientStartup(t)
			s.ready.Store(&clientRuntimeObservation{loaded: "2.17.0_resident", at: time.Now()})
			if scenario == "state directory missing" {
				require.NoError(t, os.Remove(s.dir))
			} else {
				ready := filepath.Join(s.dir, "driver-ready")
				require.NoError(t, os.Mkdir(ready, 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(ready, "blocker"), nil, 0o600))
			}
			var readyCalls atomic.Int32
			s.onReady = func() { readyCalls.Add(1) }
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan struct{})
				go func() {
					defer close(done)
					s.run(ctx)
				}()
				synctest.Wait()
				require.Nil(t, s.ready.Load())
				require.Error(t, (&Driver{clientStartup: s}).checkClientStartup())
				require.Zero(t, readyCalls.Load(), "failed persistence must not trigger ready-side effects")
				cancel()
				<-done
			})
			matches, err := filepath.Glob(filepath.Join(s.dir, ".driver-ready-*"))
			require.NoError(t, err)
			require.Empty(t, matches)
		})
	}
}

func TestClientStartupRejectsClientChangeDuringProbe(t *testing.T) {
	s := testClientStartup(t)
	var reads atomic.Int32
	s.readFile = func(string) ([]byte, error) {
		if reads.Add(1) == 1 {
			return []byte("2.17.0_resident"), nil
		}
		return []byte("2.17.0_target"), nil
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.run(ctx)
		}()
		synctest.Wait()
		require.Nil(t, s.ready.Load(), "a probe spanning two different qualified builds is not verification")
		require.NoFileExists(t, filepath.Join(s.dir, "driver-ready"))
		time.Sleep(s.probeInterval)
		synctest.Wait()
		observation := s.ready.Load()
		require.NotNil(t, observation, "a subsequent stable observation must recover without restart")
		require.Equal(t, "2.17.0_target", observation.loaded)
		cancel()
		<-done
	})
}

func TestCleanupCapableClientStartupRPCRecovery(t *testing.T) {
	driver, mounter, _ := newNodeMountTestDriver(t)
	s := testClientStartup(t)
	driver.clientStartup = s
	var attempts atomic.Int32
	recoverInstall := make(chan struct{})
	s.install = func(ctx context.Context) error {
		if attempts.Add(1) == 1 {
			return errors.New("package repository unavailable")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-recoverInstall:
			return nil
		}
	}
	existingTarget := t.TempDir()
	mounter.MountPoints = []mount.MountPoint{{Device: "127.0.0.1@tcp:/lustrefs", Path: existingTarget, Type: "lustre"}}
	ctx, cancel := context.WithCancel(t.Context())
	stopStartup := driver.startClientStartup(ctx)
	socketPath := filepath.Join(t.TempDir(), "csi.sock")
	finished := make(chan error, 1)
	go func() { finished <- RunGRPCServer(ctx, "unix://"+socketPath, driver, nil, driver) }()
	t.Cleanup(func() {
		cancel()
		stopStartup()
		require.NoError(t, <-finished)
		assert.NoFileExists(t, filepath.Join(s.dir, "driver-ready"))
	})
	connection := newLifecycleClient(t, "unix://"+socketPath)
	rpcCtx, stopRPC := context.WithTimeout(t.Context(), 5*time.Second)
	defer stopRPC()
	probe, err := csi.NewIdentityClient(connection).Probe(rpcCtx, &csi.ProbeRequest{}, grpc.WaitForReady(true))
	require.NoError(t, err)
	assert.False(t, probe.GetReady().GetValue(), "unfinished initialization must not report CSI readiness")
	_, err = csi.NewIdentityClient(connection).GetPluginInfo(rpcCtx, &csi.GetPluginInfoRequest{})
	require.NoError(t, err, "responsiveness must not depend on userspace initialization")
	before, err := os.Stat(socketPath)
	require.NoError(t, err)
	client := csi.NewNodeClient(connection)
	request := &csi.NodePublishVolumeRequest{
		VolumeId:      "volume#lustrefs#127.0.0.1##f#",
		TargetPath:    existingTarget,
		VolumeContext: map[string]string{VolumeContextMGSIPAddress: "127.0.0.1"},
		VolumeCapability: &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
		},
	}
	_, err = client.NodePublishVolume(rpcCtx, request)
	require.NoError(t, err, "already-published retries must bypass the startup gate")
	assert.Empty(t, mounter.GetLog())
	_, err = client.NodeUnpublishVolume(rpcCtx, &csi.NodeUnpublishVolumeRequest{VolumeId: request.GetVolumeId(), TargetPath: existingTarget})
	require.NoError(t, err, "cleanup must work while installation fails")
	assert.Empty(t, mounter.MountPoints)
	mounter.ResetLog()
	request.TargetPath = filepath.Join(t.TempDir(), "new")
	_, err = client.NodePublishVolume(rpcCtx, request)
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Empty(t, mounter.GetLog())
	require.Eventually(t, func() bool { return attempts.Load() >= 2 }, time.Second, time.Millisecond)
	close(recoverInstall)
	require.Eventually(t, func() bool { return driver.checkClientStartup() == nil }, time.Second, time.Millisecond)
	probe, err = csi.NewIdentityClient(connection).Probe(rpcCtx, &csi.ProbeRequest{})
	require.NoError(t, err)
	assert.True(t, probe.GetReady().GetValue(), "completed initialization must report CSI readiness")
	_, err = client.NodePublishVolume(rpcCtx, request)
	require.NoError(t, err)
	require.Len(t, mounter.MountPoints, 1)
	after, err := os.Stat(socketPath)
	require.NoError(t, err)
	assert.True(t, os.SameFile(before, after), "recovery must reuse the live CSI endpoint")
	_, err = client.NodeUnpublishVolume(rpcCtx, &csi.NodeUnpublishVolumeRequest{VolumeId: request.GetVolumeId(), TargetPath: request.GetTargetPath()})
	require.NoError(t, err)
	assert.Empty(t, mounter.MountPoints)
	assert.Equal(t, int32(2), attempts.Load(), "successful setup must stop mutating packages")
}

func TestClientStartupRejectsStaleOrChangedRuntime(t *testing.T) {
	for _, scenario := range []string{"qualified", "expired", "future", "different qualified build", "unqualified build", "unreadable"} {
		t.Run(scenario, func(t *testing.T) {
			s := testClientStartup(t)
			observation := &clientRuntimeObservation{loaded: "2.17.0_resident", at: time.Now()}
			switch scenario {
			case "expired":
				observation.at = time.Now().Add(-clientRuntimeMaxAge - time.Second)
			case "future":
				observation.at = time.Now().Add(time.Second)
			case "different qualified build":
				s.readFile = func(string) ([]byte, error) { return []byte("2.17.0_target\n"), nil }
			case "unqualified build":
				s.readFile = func(string) ([]byte, error) { return []byte("2.17.0_other\n"), nil }
			case "unreadable":
				s.readFile = func(string) ([]byte, error) { return nil, os.ErrPermission }
			}
			s.ready.Store(observation)
			driver := &Driver{clientStartup: s, kernelModuleLock: make(chan struct{}, 1)}
			err := driver.withMountLock(t.Context(), true, func() error { return nil })
			if scenario == "qualified" {
				require.NoError(t, err)
			} else {
				assert.Equal(t, codes.Unavailable, status.Code(err))
			}
			probe, err := driver.Probe(t.Context(), &csi.ProbeRequest{})
			require.NoError(t, err)
			assert.Equal(t, scenario == "qualified", probe.GetReady().GetValue())
			require.NoError(t, driver.withMountLock(t.Context(), false, func() error { return nil }),
				"runtime admission must never gate cleanup")
		})
	}
}

func TestClientStartupReadinessRecoversWithoutReinstall(t *testing.T) {
	s := testClientStartup(t)
	var healthy atomic.Bool
	var installs atomic.Int32
	s.install = func(context.Context) error { installs.Add(1); return nil }
	s.probe = func(context.Context) error {
		if !healthy.Load() {
			return errors.New("LNet temporarily unavailable")
		}
		return nil
	}
	driver := &Driver{clientStartup: s}
	stop := driver.startClientStartup(t.Context())
	t.Cleanup(stop)
	healthy.Store(true)
	require.Eventually(t, func() bool { return driver.checkClientStartup() == nil }, time.Second, time.Millisecond)
	healthy.Store(false)
	require.Eventually(t, func() bool { return driver.checkClientStartup() != nil }, time.Second, time.Millisecond)
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(s.dir, "driver-ready"))
		return errors.Is(err, os.ErrNotExist)
	}, time.Second, time.Millisecond)
	healthy.Store(true)
	require.Eventually(t, func() bool { return driver.checkClientStartup() == nil }, time.Second, time.Millisecond)
	assert.Equal(t, int32(1), installs.Load())
}

func TestClientStartupStopsInstallerOnCancellation(t *testing.T) {
	s := testClientStartup(t)
	entered := make(chan struct{})
	stopped := make(chan struct{})
	s.install = func(ctx context.Context) error {
		close(entered)
		defer close(stopped)
		<-ctx.Done()
		return ctx.Err()
	}
	driver := &Driver{clientStartup: s}
	stop := driver.startClientStartup(t.Context())
	t.Cleanup(stop)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("startup installer did not start")
	}
	stop()
	select {
	case <-stopped:
	default:
		t.Fatal("startup shutdown returned before its installer stopped")
	}
	require.Error(t, driver.checkClientStartup())
	assert.NoFileExists(t, filepath.Join(s.dir, "driver-ready"))
}

func TestClientStartupCommandCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := runClientStartupCommand(exec.CommandContext(ctx, "bash", "-ec", "sleep 30 & wait"))
	require.Error(t, err)
	assert.Less(t, time.Since(start), 5*time.Second, "owned commands must stop on cancellation")
}

func TestClientStartupAcquisitionProcessGroup(t *testing.T) {
	for _, role := range []string{"driver-utils", "loader"} {
		t.Run(role, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "bash", "-euc", `
source ../azurelustreplugin/useAzureAptMirror.sh
expected_group="$(ps -o pgid= -p "$$" | tr -d ' ')"
export expected_group
run_with_timeout "$((SECONDS + 10))" 5 bash -ec '
  actual_group="$(ps -o pgid= -p "$$" | tr -d " ")"
  if [[ "$AZURELUSTRE_CSI_ROLE" == driver-utils ]]; then
    [[ "$actual_group" == "$expected_group" ]]
  else
    [[ "$actual_group" != "$expected_group" ]]
  fi
'
`)
			cmd.Env = append(os.Environ(), "AZURELUSTRE_CSI_ROLE="+role)
			require.NoError(t, runClientStartupCommand(cmd),
				"supervised acquisition must remain cancellable without changing unsupervised timeouts")
		})
	}
}

func TestClientRuntimeCancellationReleasesDescendantLock(t *testing.T) {
	dir := t.TempDir()
	probe, err := os.ReadFile("../azurelustreplugin/readinessProbe.sh")
	require.NoError(t, err)
	script := strings.NewReplacer(
		"/run/azurelustre-csi", dir,
		"/app/entrypoint.sh", "true",
		"/sys/module/lustre", dir,
	).Replace(string(probe))
	stub := `#!/usr/bin/env bash
set -euo pipefail
case "$*" in
  "net show") printf 'nid: fixture@tcp\nstatus: up\n';;
  "ping --help") ;;
  "ping fixture@tcp")
    trap '' TERM
    ps -o pgid= -p "$$" >"$TEST_PING_GROUP"
    touch "$TEST_PING_STARTED"
    while true; do sleep 1; done;;
  *) exit 1;;
esac
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "lnetctl"), []byte(stub), 0o700)) // #nosec G306 -- executable test stub in t.TempDir
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TEST_PING_STARTED", filepath.Join(dir, "started"))
	t.Setenv("TEST_PING_GROUP", filepath.Join(dir, "group"))
	fixture, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, fixture.Close()) })
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	cmd := exec.CommandContext(ctx, "bash", "-s", "--", "--runtime")
	cmd.Stdin = strings.NewReader(script)
	go func() { done <- runClientStartupCommand(cmd) }()
	t.Cleanup(func() {
		cancel()
		if data, readErr := fixture.ReadFile("group"); readErr == nil {
			var group int
			if _, scanErr := fmt.Sscan(string(data), &group); scanErr == nil && group > 0 {
				if killErr := syscall.Kill(-group, syscall.SIGKILL); killErr != nil && !errors.Is(killErr, syscall.ESRCH) {
					t.Errorf("could not stop owned runtime fixture group: %v", killErr)
				}
			}
		}
	})
	require.Eventually(t, func() bool {
		_, statErr := fixture.Stat("started")
		return statErr == nil
	}, 2*time.Second, time.Millisecond)
	cancel()
	select {
	case err = <-done:
		require.Error(t, err)
	case <-time.After(time.Second):
		t.Fatal("runtime supervisor did not stop")
	}
	lock, err := fixture.OpenFile("lustre-client.lock", os.O_RDWR, 0)
	require.NoError(t, err)
	defer func() { require.NoError(t, lock.Close()) }()
	require.Eventually(t, func() bool {
		return syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil
	}, time.Second, time.Millisecond, "a cancelled runtime descendant retained the shared client lock")
}
