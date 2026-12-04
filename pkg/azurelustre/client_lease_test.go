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
	"errors"
	"testing"

	"github.com/pborman/uuid"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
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
