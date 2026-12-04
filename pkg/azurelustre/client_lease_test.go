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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pborman/uuid"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func TestClientLeaseKeepsUnverifiedSwitchExclusive(t *testing.T) {
	const leaseName = "release-a-client-upgrade"
	client := kubefake.NewSimpleClientset(&coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{
		Name: leaseName, Namespace: "drivers", ResourceVersion: "7",
	}})
	leases := client.CoordinationV1().Leases("drivers")
	bootA, bootB, attemptA, attemptB := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	sync := func(node, boot, action, id string, current bool) bool {
		t.Helper()
		ok, err := updateClientLease(t.Context(), leases, leaseName, node, boot, action+" "+boot+" "+id, func() bool { return current })
		require.NoError(t, err)
		return ok
	}
	require.False(t, sync("a/uid-a", bootA, "claim", attemptA, false))
	require.True(t, sync("a/uid-a", bootA, "claim", attemptA, true))
	require.False(t, sync("b/uid-b", bootB, "claim", attemptB, true))
	require.True(t, sync("a/uid-a", bootA, "claim", attemptA, true), "lost acknowledgement must be recoverable")
	require.True(t, sync("a/uid-a", bootA, "done", uuid.New(), true))
	require.False(t, sync("b/uid-b", bootB, "claim", attemptB, true), "stale completion must not release A")
	require.True(t, sync("a/uid-a", bootA, "done", attemptA, true))
	require.True(t, sync("b/uid-b", bootB, "claim", attemptB, true))

	newBoot := uuid.New()
	_, err := updateClientLease(t.Context(), leases, leaseName, "b/replacement-uid", newBoot, "", nil)
	require.NoError(t, err)
	require.False(t, sync("a/uid-a", bootA, "claim", uuid.New(), true), "a reused node name is not a reboot")
	_, err = updateClientLease(t.Context(), leases, leaseName, "b/uid-b", newBoot, "", nil)
	require.NoError(t, err)
	require.True(t, sync("a/uid-a", bootA, "claim", uuid.New(), true), "a confirmed new boot fences B")
}

func TestClientLeaseConflictDoesNotAuthorizeUnload(t *testing.T) {
	const leaseName = "csi-azurelustre-client-upgrade"
	client := kubefake.NewSimpleClientset(&coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{
		Name: leaseName, Namespace: "drivers", ResourceVersion: "17",
	}})
	client.PrependReactor("update", "leases", func(action ktesting.Action) (bool, runtime.Object, error) {
		update, ok := action.(ktesting.UpdateAction)
		require.True(t, ok)
		lease, ok := update.GetObject().(*coordinationv1.Lease)
		require.True(t, ok)
		require.Equal(t, "17", lease.ResourceVersion)
		return true, nil, apierrors.NewConflict(coordinationv1.Resource("leases"), lease.Name, errors.New("already claimed"))
	})
	boot := uuid.New()
	ok, err := updateClientLease(t.Context(), client.CoordinationV1().Leases("drivers"), leaseName, "a/uid-a", boot,
		"claim "+boot+" "+uuid.New(), func() bool { return true })
	require.True(t, apierrors.IsConflict(err))
	require.False(t, ok)
}

func TestMissingReleaseLeaseDoesNotClaimLeftoverLease(t *testing.T) {
	client := kubefake.NewSimpleClientset(&coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{
		Name: "csi-azurelustre-client-upgrade", Namespace: "drivers",
	}})
	boot := uuid.New()
	ok, err := updateClientLease(t.Context(), client.CoordinationV1().Leases("drivers"), "release-b-client-upgrade",
		"a/uid-a", boot, "claim "+boot+" "+uuid.New(), func() bool { return true })
	require.True(t, apierrors.IsNotFound(err))
	require.False(t, ok)
	require.Len(t, client.Actions(), 1, "do not fall back to another installation's Lease")
}

type clientLeaseFixture struct {
	driver         *Driver
	client         *kubefake.Clientset
	boot, attempt  string
	request, reply string
	readFile       func(string) ([]byte, error)
}

func newClientLeaseFixture(t *testing.T) *clientLeaseFixture {
	t.Helper()
	f := &clientLeaseFixture{boot: uuid.New(), attempt: uuid.New()}
	f.client = kubefake.NewSimpleClientset(
		&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "uid-a"},
			Status:     corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{BootID: f.boot}},
		},
		&coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{
			Name: "release-a-client-upgrade", Namespace: "drivers", ResourceVersion: "7",
		}},
	)
	f.driver = &Driver{CSIDriver: CSIDriver{NodeID: "node-a"}, kubeClient: f.client, clientStateDir: t.TempDir()}
	f.request = filepath.Join(f.driver.clientStateDir, "switch-request")
	f.reply = filepath.Join(f.driver.clientStateDir, "switch-reply")
	root, err := os.OpenRoot(f.driver.clientStateDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	f.readFile = func(path string) ([]byte, error) {
		switch path {
		case "/var/run/secrets/kubernetes.io/serviceaccount/namespace":
			return []byte("drivers\n"), nil
		case "/proc/sys/kernel/random/boot_id":
			return []byte(f.boot + "\n"), nil
		case f.request:
			return root.ReadFile("switch-request")
		case f.reply:
			return root.ReadFile("switch-reply")
		default:
			return nil, errors.New("unexpected Lease fixture path: " + path)
		}
	}
	return f
}

func TestClientLeaseBridgeAcknowledgesOnlyCommittedRequests(t *testing.T) {
	for _, scenario := range []string{"claim and complete", "conflict", "request replaced", "reply rename fails", "reply directory disappears"} {
		t.Run(scenario, func(t *testing.T) {
			f := newClientLeaseFixture(t)
			request := "claim " + f.boot + " " + f.attempt + "\n"
			require.NoError(t, os.WriteFile(f.request, []byte(request), 0o600))
			firstUpdate := true
			f.client.PrependReactor("update", "leases", func(ktesting.Action) (bool, runtime.Object, error) {
				if firstUpdate {
					_, err := os.Stat(f.reply)
					require.ErrorIs(t, err, os.ErrNotExist, "the reply must not precede the committed Lease")
					firstUpdate = false
				}
				switch scenario {
				case "conflict":
					return true, nil, apierrors.NewConflict(coordinationv1.Resource("leases"), "release-a-client-upgrade", errors.New("already claimed"))
				case "reply rename fails":
					require.NoError(t, os.Mkdir(f.reply, 0o700))
				case "reply directory disappears":
					require.NoError(t, os.Remove(f.request))
					require.NoError(t, os.Remove(f.driver.clientStateDir))
				}
				return false, nil, nil
			})
			if scenario == "request replaced" {
				f.client.PrependReactor("get", "leases", func(ktesting.Action) (bool, runtime.Object, error) {
					require.NoError(t, os.WriteFile(f.request, []byte("claim "+f.boot+" "+uuid.New()), 0o600))
					return false, nil, nil
				})
			}

			err := f.driver.syncClientLease(t.Context(), "release-a-client-upgrade", true, f.readFile)
			switch {
			case scenario == "conflict":
				require.True(t, apierrors.IsConflict(err))
			case strings.HasPrefix(scenario, "reply "):
				require.Error(t, err)
			default:
				require.NoError(t, err)
			}
			matches, err := filepath.Glob(filepath.Join(f.driver.clientStateDir, ".switch-reply-*"))
			require.NoError(t, err)
			require.Empty(t, matches, "failed publication must not leave a temporary acknowledgement")
			if scenario != "claim and complete" {
				data, readErr := os.ReadFile(f.reply)
				require.True(t, readErr != nil || len(data) == 0, "a refused or uncommitted request must not be acknowledged")
				if scenario == "request replaced" {
					for _, action := range f.client.Actions() {
						require.NotEqual(t, "update", action.GetVerb(), "a superseded request must not claim the Lease")
					}
				}
				return
			}
			reply, err := os.ReadFile(f.reply)
			require.NoError(t, err)
			require.Equal(t, request, string(reply), "the loader must receive the exact request bytes")
			lease, err := f.client.CoordinationV1().Leases("drivers").Get(t.Context(), "release-a-client-upgrade", metav1.GetOptions{})
			require.NoError(t, err)
			require.NotNil(t, lease.Spec.HolderIdentity)
			require.Equal(t, "node-a/uid-a/"+f.boot+"/"+f.attempt, *lease.Spec.HolderIdentity)
			f.client.ClearActions()
			require.NoError(t, f.driver.syncClientLease(t.Context(), "release-a-client-upgrade", false, f.readFile))
			require.Empty(t, f.client.Actions(), "an acknowledged request must not be reacquired")
			request = "done " + f.boot + " " + f.attempt + "\n"
			require.NoError(t, os.WriteFile(f.request, []byte(request), 0o600))
			require.NoError(t, f.driver.syncClientLease(t.Context(), "release-a-client-upgrade", false, f.readFile))
			reply, err = os.ReadFile(f.reply)
			require.NoError(t, err)
			require.Equal(t, request, string(reply))
			lease, err = f.client.CoordinationV1().Leases("drivers").Get(t.Context(), "release-a-client-upgrade", metav1.GetOptions{})
			require.NoError(t, err)
			require.Nil(t, lease.Spec.HolderIdentity, "completion must release the installation's Lease")
		})
	}
}

func TestClientLeaseBridgeFailsClosedBeforeAcknowledgement(t *testing.T) {
	for _, scenario := range []string{"no request after startup", "empty request", "unreadable request", "unreadable reply", "namespace unavailable", "boot unavailable", "node unavailable", "node UID missing", "node boot differs"} {
		t.Run(scenario, func(t *testing.T) {
			f := newClientLeaseFixture(t)
			first := true
			request := "claim " + f.boot + " " + f.attempt
			require.NoError(t, os.WriteFile(f.request, []byte(request), 0o600))
			switch scenario {
			case "no request after startup":
				require.NoError(t, os.Remove(f.request))
				first = false
			case "empty request":
				require.NoError(t, os.WriteFile(f.request, []byte(" \n"), 0o600))
			case "unreadable request":
				require.NoError(t, os.Remove(f.request))
				require.NoError(t, os.Mkdir(f.request, 0o700))
			case "unreadable reply":
				require.NoError(t, os.Mkdir(f.reply, 0o700))
			case "namespace unavailable", "boot unavailable":
				read := f.readFile
				f.readFile = func(path string) ([]byte, error) {
					if (scenario == "namespace unavailable" && strings.HasSuffix(path, "/namespace")) ||
						(scenario == "boot unavailable" && strings.HasSuffix(path, "/boot_id")) {
						return nil, os.ErrPermission
					}
					return read(path)
				}
			case "node unavailable":
				require.NoError(t, f.client.CoreV1().Nodes().Delete(t.Context(), "node-a", metav1.DeleteOptions{}))
			case "node UID missing", "node boot differs":
				node, err := f.client.CoreV1().Nodes().Get(t.Context(), "node-a", metav1.GetOptions{})
				require.NoError(t, err)
				if scenario == "node UID missing" {
					node.UID = ""
				} else {
					node.Status.NodeInfo.BootID = uuid.New()
				}
				_, err = f.client.CoreV1().Nodes().Update(t.Context(), node, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			f.client.ClearActions()

			err := f.driver.syncClientLease(t.Context(), "release-a-client-upgrade", first, f.readFile)
			if scenario == "no request after startup" {
				require.NoError(t, err)
				require.Empty(t, f.client.Actions())
			} else {
				require.Error(t, err)
			}
			for _, action := range f.client.Actions() {
				require.NotEqual(t, "leases", action.GetResource().Resource, "unverified node identity must not reach the Lease")
			}
			data, readErr := os.ReadFile(f.reply)
			require.True(t, readErr != nil || len(data) == 0)
		})
	}
}

func TestClientLeaseWorkerRetriesAndStops(t *testing.T) {
	t.Setenv(clientUpgradeLeaseNameEnv, "")
	f := newClientLeaseFixture(t)
	f.driver.runClientLease(t.Context())
	require.Empty(t, f.client.Actions(), "missing configuration must not select a default installation")
	t.Setenv(clientUpgradeLeaseNameEnv, "release-a-client-upgrade")
	request := "claim " + f.boot + " " + f.attempt
	require.NoError(t, os.WriteFile(f.request, []byte(request), 0o600))
	read := f.readFile
	first := true
	f.readFile = func(path string) ([]byte, error) {
		if strings.HasSuffix(path, "/namespace") && first {
			first = false
			return nil, os.ErrPermission
		}
		return read(path)
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			f.driver.runClientLeaseWithReader(ctx, f.readFile)
		}()
		synctest.Wait()
		require.Empty(t, f.client.Actions())
		require.NoFileExists(t, f.reply)
		time.Sleep(5 * time.Second)
		synctest.Wait()
		reply, err := os.ReadFile(f.reply)
		require.NoError(t, err)
		require.Equal(t, request, string(reply))
		cancel()
		<-done
	})
}

func TestClientLeaseRejectsMalformedIdentityAndRequests(t *testing.T) {
	for _, scenario := range []string{"unknown holder", "invalid boot", "invalid attempt"} {
		t.Run(scenario, func(t *testing.T) {
			f := newClientLeaseFixture(t)
			boot := f.boot
			request := "claim " + boot + " " + f.attempt
			switch scenario {
			case "unknown holder":
				lease, err := f.client.CoordinationV1().Leases("drivers").Get(t.Context(), "release-a-client-upgrade", metav1.GetOptions{})
				require.NoError(t, err)
				lease.Spec.HolderIdentity = new("unknown")
				_, err = f.client.CoordinationV1().Leases("drivers").Update(t.Context(), lease, metav1.UpdateOptions{})
				require.NoError(t, err)
			case "invalid boot":
				boot = "invalid"
			case "invalid attempt":
				request = "claim " + boot + " invalid"
			}
			f.client.ClearActions()
			ok, err := updateClientLease(t.Context(), f.client.CoordinationV1().Leases("drivers"), "release-a-client-upgrade",
				"node-a/uid-a", boot, request, func() bool { return true })
			require.Error(t, err)
			require.False(t, ok)
			for _, action := range f.client.Actions() {
				require.Equal(t, "get", action.GetVerb(), "malformed identities must not mutate a Lease")
			}
		})
	}
}

func TestDriverRunJoinsClientLeaseWorkerOnServerExit(t *testing.T) {
	t.Setenv(clientUpgradeLeaseNameEnv, "")
	for _, scenario := range []string{"server startup fails", "server context cancelled"} {
		t.Run(scenario, func(t *testing.T) {
			f := newClientLeaseFixture(t)
			f.driver.Name = fakeDriverName
			f.driver.podRole = controllerPod
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			endpoint := "invalid"
			if scenario == "server context cancelled" {
				endpoint = "unix://" + filepath.Join(t.TempDir(), "csi.sock")
				cancel()
			}
			err := f.driver.Run(ctx, endpoint)
			if scenario == "server startup fails" {
				require.ErrorContains(t, err, "invalid endpoint")
			} else {
				require.NoError(t, err)
			}
			require.Empty(t, f.client.Actions(), "missing Lease configuration must not select another installation")
			require.NoFileExists(t, f.reply)
		})
	}
}
