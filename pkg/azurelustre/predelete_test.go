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
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

const (
	preDeleteTestDriverName = "azurelustre.csi.azure.com"
)

type persistentVolumeListResponse struct {
	list *corev1.PersistentVolumeList
	err  error
}

type fakePersistentVolumeLister struct {
	responses []persistentVolumeListResponse
	options   []metav1.ListOptions
}

func (f *fakePersistentVolumeLister) List(
	_ context.Context,
	options metav1.ListOptions,
) (*corev1.PersistentVolumeList, error) {
	f.options = append(f.options, options)
	responseIndex := len(f.options) - 1
	if responseIndex >= len(f.responses) {
		return nil, errors.New("unexpected PersistentVolume list call")
	}
	return f.responses[responseIndex].list, f.responses[responseIndex].err
}

func csiPersistentVolume(name, driver string) corev1.PersistentVolume {
	return corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{
			CSI: &corev1.CSIPersistentVolumeSource{Driver: driver},
		}},
	}
}

func flexPersistentVolume(name, driver string) corev1.PersistentVolume {
	return corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{
			FlexVolume: &corev1.FlexPersistentVolumeSource{Driver: driver},
		}},
	}
}

func TestNodeActivationsBeforeUninstallRetainsRecovery(t *testing.T) {
	driver, node, _, _, state := activationTestDriver(t)
	_, err := driver.kubeClient.CoreV1().Namespaces().Create(t.Context(),
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "control"}}, metav1.CreateOptions{})
	require.NoError(t, err)
	state.Phase, state.OwnsCordon = activationFailed, true
	node, err = driver.patchNodeActivation(t.Context(), node, state, nil)
	require.NoError(t, err)
	lease, err := driver.getNodeActivationBudget(t.Context())
	require.NoError(t, err)
	reservations := map[string]nodeActivationReservation{string(node.UID): {
		ID: state.ID, NodeName: node.Name, NodeUID: string(node.UID),
		NodeResourceVersion: node.ResourceVersion, OwnsCordon: true,
	}}
	require.NoError(t, driver.writeNodeActivationBudget(t.Context(), lease, reservations))

	require.ErrorContains(t, driver.checkNodeActivationsBeforeUninstall(t.Context()), "reservations remain")
	preserved, err := driver.kubeClient.CoreV1().Nodes().Get(t.Context(), node.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, node, preserved)
	lease, err = driver.getNodeActivationBudget(t.Context())
	require.NoError(t, err)
	assert.Contains(t, lease.Annotations, activationTeardownKey)
	actual, err := readNodeActivationReservations(lease)
	require.NoError(t, err)
	assert.Equal(t, reservations, actual)

	// Existing recovery can retire ownership while new grants remain paused.
	_, err = driver.finishNodeActivation(t.Context(), node, state, activationRecovered, "healthy runtime", time.Now())
	require.NoError(t, err)
	require.NoError(t, driver.releaseNodeActivation(t.Context(), string(node.UID), state.ID))
	require.NoError(t, driver.checkNodeActivationsBeforeUninstall(t.Context()))
	driver.nodeStartup.identity = "replacement-pod"
	driver.nodeActivation = newNodeActivation(driver.nodeStartup)
	require.NoError(t, driver.reconcileLocalActivation(t.Context()))
	unlock, err := driver.lockActivationMount()
	require.NoError(t, err)
	unlock()

	restarted := &Driver{kubeClient: driver.kubeClient, statusControllerElectionNamespace: "control"}
	reservation, err := restarted.reserveNodeActivation(t.Context(), node, "new-request", 1)
	require.NoError(t, err)
	assert.Nil(t, reservation, "controller restart must not reopen grants during teardown")

	lease, err = restarted.getNodeActivationBudget(t.Context())
	require.NoError(t, err)
	delete(lease.Annotations, activationTeardownKey)
	_, err = driver.kubeClient.CoordinationV1().Leases("control").Update(t.Context(), lease, metav1.UpdateOptions{})
	require.NoError(t, err)
	reservation, err = restarted.reserveNodeActivation(t.Context(), node, "after-explicit-cancel", 1)
	require.NoError(t, err)
	require.NotNil(t, reservation)
}

func TestNodeActivationsBeforeUninstallRejectsOrphanState(t *testing.T) {
	for _, phase := range []string{activationWaiting, activationSwitching, activationFailed, activationSucceeded, "malformed"} {
		t.Run(phase, func(t *testing.T) {
			driver, node, _, _, state := activationTestDriver(t)
			client, ok := driver.kubeClient.(*kubefake.Clientset)
			require.True(t, ok)
			_, err := client.CoreV1().Namespaces().Create(t.Context(),
				&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "control"}}, metav1.CreateOptions{})
			require.NoError(t, err)
			state.Phase, state.OwnsCordon = phase, true
			raw, err := json.Marshal(state)
			require.NoError(t, err)
			node.Annotations[nodeActivationAnnotation] = string(raw)
			require.NoError(t, client.Tracker().Update(corev1.SchemeGroupVersion.WithResource("nodes"), node, ""))
			require.Error(t, driver.checkNodeActivationsBeforeUninstall(t.Context()))
			_, err = client.CoordinationV1().Leases("control").Get(t.Context(), nodeActivationBudgetLease, metav1.GetOptions{})
			require.True(t, apierrors.IsNotFound(err), "must not replace a missing ledger while ownership survives")

			_, err = driver.getNodeActivationBudget(t.Context())
			require.NoError(t, err)
			require.Error(t, driver.checkNodeActivationsBeforeUninstall(t.Context()),
				"an empty ledger must not hide active, owned-cordon, or malformed Node state")
		})
	}
}

func TestNodeActivationsBeforeUninstallLegacyAndTerminal(t *testing.T) {
	driver, node, _, _, state := activationTestDriver(t)
	require.ErrorContains(t, driver.checkNodeActivationsBeforeUninstall(t.Context()), "still owns activation")
	state.Phase, state.OwnsCordon = activationSucceeded, false
	_, err := driver.patchNodeActivation(t.Context(), node, state, nil)
	require.NoError(t, err)
	require.NoError(t, driver.checkNodeActivationsBeforeUninstall(t.Context()))
	current, err := driver.kubeClient.CoreV1().Nodes().Get(t.Context(), node.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, current.Spec.Unschedulable, "a pre-existing manual cordon must be untouched")
}

func TestNodeActivationsBeforeUninstallSerializesWithGrants(t *testing.T) {
	for _, winner := range []string{"grant", "teardown"} {
		t.Run(winner, func(t *testing.T) {
			client, nodes := activationBudgetTestClient(t, 1)
			require.NoError(t, client.Tracker().Add(&corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: "control"},
			}))
			driver := &Driver{kubeClient: client, statusControllerElectionNamespace: "control"}
			lease, err := driver.getNodeActivationBudget(t.Context())
			require.NoError(t, err)
			competing := lease.DeepCopy()
			competing.ResourceVersion = "competing-write"
			if winner == "grant" {
				raw, marshalErr := json.Marshal(map[string]nodeActivationReservation{string(nodes[0].UID): {
					ID: "racing-request", NodeName: nodes[0].Name, NodeUID: string(nodes[0].UID),
					NodeResourceVersion: nodes[0].ResourceVersion, OwnsCordon: true,
				}})
				require.NoError(t, marshalErr)
				competing.Annotations[activationReservationsKey] = string(raw)
			} else {
				competing.Annotations[activationTeardownKey] = "requested"
			}
			injected := false
			client.PrependReactor("update", "leases", func(clienttesting.Action) (bool, runtime.Object, error) {
				if !injected {
					injected = true
					// Commit the competing writer between GET and UPDATE.
					// The existing fixture then enforces the real API's CAS.
					err := client.Tracker().Update(coordinationv1.SchemeGroupVersion.WithResource("leases"), competing, "control")
					if err != nil {
						return true, nil, err
					}
				}
				return false, nil, nil
			})
			if winner == "grant" {
				require.ErrorContains(t, driver.checkNodeActivationsBeforeUninstall(t.Context()), "reservations remain")
			} else {
				reservation, reserveErr := driver.reserveNodeActivation(t.Context(), nodes[0], "late-grant", 1)
				require.NoError(t, reserveErr)
				require.Nil(t, reservation)
				require.NoError(t, driver.checkNodeActivationsBeforeUninstall(t.Context()))
			}
			assert.True(t, injected)
			lease, err = driver.getNodeActivationBudget(t.Context())
			require.NoError(t, err)
			assert.Contains(t, lease.Annotations, activationTeardownKey)
		})
	}
}

func TestNodeActivationsBeforeUninstallFailsClosedOnLaterPage(t *testing.T) {
	client, _ := activationBudgetTestClient(t, 0)
	require.NoError(t, client.Tracker().Add(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "control"}}))
	driver := &Driver{kubeClient: client, statusControllerElectionNamespace: "control"}
	_, err := driver.getNodeActivationBudget(t.Context())
	require.NoError(t, err)
	client.PrependReactor("list", "nodes", func(action clienttesting.Action) (bool, runtime.Object, error) {
		list, ok := action.(clienttesting.ListActionImpl)
		require.True(t, ok)
		if list.GetListOptions().Continue == "" {
			return true, &corev1.NodeList{ListMeta: metav1.ListMeta{Continue: "second-page"}}, nil
		}
		return true, nil, errors.New("second page unavailable")
	})
	require.ErrorContains(t, driver.checkNodeActivationsBeforeUninstall(t.Context()), "second page unavailable")
	lease, err := driver.getNodeActivationBudget(t.Context())
	require.NoError(t, err)
	assert.Contains(t, lease.Annotations, activationTeardownKey)
}

func TestNodeActivationsBeforeUninstallRejectsUnreadableOwnership(t *testing.T) {
	for _, failure := range []string{"namespace", "update", "ledger"} {
		t.Run(failure, func(t *testing.T) {
			client, _ := activationBudgetTestClient(t, 0)
			require.NoError(t, client.Tracker().Add(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "control"}}))
			driver := &Driver{kubeClient: client, statusControllerElectionNamespace: "control"}
			lease, err := driver.getNodeActivationBudget(t.Context())
			require.NoError(t, err)
			switch failure {
			case "namespace":
				client.PrependReactor("get", "namespaces", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("namespace unreadable")
				})
			case "update":
				client.PrependReactor("update", "leases", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("ledger update denied")
				})
			case "ledger":
				lease.Annotations[activationReservationsKey] = "{broken"
				_, err = client.CoordinationV1().Leases("control").Update(t.Context(), lease, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			require.Error(t, driver.checkNodeActivationsBeforeUninstall(t.Context()))
			current, err := driver.getNodeActivationBudget(t.Context())
			require.NoError(t, err)
			assert.Equal(t, lease.Annotations, current.Annotations, "must not overwrite unreadable ownership")
		})
	}
}

func TestCheckPersistentVolumesBeforeUninstall(t *testing.T) {
	// Arrange
	persistentVolume := csiPersistentVolume("matching-csi", preDeleteTestDriverName)
	originalFactory := preDeleteKubeClientFactory
	t.Cleanup(func() { preDeleteKubeClientFactory = originalFactory })
	preDeleteKubeClientFactory = func() (kubernetes.Interface, error) {
		return kubefake.NewSimpleClientset(&persistentVolume), nil
	}

	// Act
	err := CheckPersistentVolumesBeforeUninstall(t.Context(), preDeleteTestDriverName)

	// Assert
	require.EqualError(
		t,
		err,
		"found 1 PersistentVolume(s) still using CSI driver \"azurelustre.csi.azure.com\": matching-csi",
	)
}

func TestCheckPersistentVolumesBeforeUninstallReturnsClientError(t *testing.T) {
	// Arrange
	originalFactory := preDeleteKubeClientFactory
	t.Cleanup(func() { preDeleteKubeClientFactory = originalFactory })
	preDeleteKubeClientFactory = func() (kubernetes.Interface, error) {
		return nil, errors.New("client failed")
	}

	// Act
	err := CheckPersistentVolumesBeforeUninstall(t.Context(), preDeleteTestDriverName)

	// Assert
	require.EqualError(t, err, "create in-cluster Kubernetes client: client failed")
}

func TestCheckPersistentVolumesBeforeUninstallAllowsEmptyList(t *testing.T) {
	// Arrange
	lister := &fakePersistentVolumeLister{responses: []persistentVolumeListResponse{{
		list: &corev1.PersistentVolumeList{},
	}}}

	// Act
	err := checkPersistentVolumesBeforeUninstall(
		t.Context(), lister, preDeleteTestDriverName, wait.Backoff{Steps: 1},
	)

	// Assert
	require.NoError(t, err)
	assert.Len(t, lister.options, 1)
}

func TestCheckPersistentVolumesBeforeUninstallFiltersSources(t *testing.T) {
	// Arrange
	lister := &fakePersistentVolumeLister{responses: []persistentVolumeListResponse{{
		list: &corev1.PersistentVolumeList{Items: []corev1.PersistentVolume{
			csiPersistentVolume("matching-csi", preDeleteTestDriverName),
			csiPersistentVolume("other-csi", "disk.csi.azure.com"),
			flexPersistentVolume("same-name-flex-volume", preDeleteTestDriverName),
		}},
	}}}

	// Act
	err := checkPersistentVolumesBeforeUninstall(
		t.Context(), lister, preDeleteTestDriverName, wait.Backoff{Steps: 1},
	)

	// Assert
	require.EqualError(
		t,
		err,
		"found 1 PersistentVolume(s) still using CSI driver \"azurelustre.csi.azure.com\": matching-csi",
	)
	assert.Len(t, lister.options, 1)
}

func TestCheckPersistentVolumesBeforeUninstallRejectsEmptyDriver(t *testing.T) {
	// Arrange
	lister := &fakePersistentVolumeLister{}

	// Act
	err := checkPersistentVolumesBeforeUninstall(t.Context(), lister, " ", wait.Backoff{Steps: 1})

	// Assert
	require.EqualError(t, err, "CSI driver name must not be empty")
	assert.Empty(t, lister.options)
}

func TestCheckPersistentVolumesBeforeUninstallRetries(t *testing.T) {
	// Arrange
	lister := &fakePersistentVolumeLister{responses: []persistentVolumeListResponse{
		{err: errors.New("temporary API failure")},
		{list: &corev1.PersistentVolumeList{}},
	}}

	// Act
	err := checkPersistentVolumesBeforeUninstall(
		t.Context(), lister, preDeleteTestDriverName, wait.Backoff{Steps: 2},
	)

	// Assert
	require.NoError(t, err)
	assert.Len(t, lister.options, 2)
}

func TestCheckPersistentVolumesBeforeUninstallFailsClosed(t *testing.T) {
	// Arrange
	lister := &fakePersistentVolumeLister{responses: []persistentVolumeListResponse{
		{err: errors.New("persistent API failure")},
		{err: errors.New("persistent API failure")},
	}}

	// Act
	err := checkPersistentVolumesBeforeUninstall(
		t.Context(), lister, preDeleteTestDriverName, wait.Backoff{Steps: 2},
	)

	// Assert
	require.EqualError(t, err, "list PersistentVolumes after 2 attempts: persistent API failure")
	assert.Len(t, lister.options, 2)
}

func TestCheckPersistentVolumesBeforeUninstallPaginates(t *testing.T) {
	// Arrange
	lister := &fakePersistentVolumeLister{responses: []persistentVolumeListResponse{
		{
			list: &corev1.PersistentVolumeList{
				ListMeta: metav1.ListMeta{Continue: "second-page"},
				Items:    []corev1.PersistentVolume{csiPersistentVolume("volume-b", preDeleteTestDriverName)},
			},
		},
		{
			list: &corev1.PersistentVolumeList{
				Items: []corev1.PersistentVolume{csiPersistentVolume("volume-a", preDeleteTestDriverName)},
			},
		},
	}}
	backoff := wait.Backoff{Steps: 1}

	// Act
	err := checkPersistentVolumesBeforeUninstall(
		t.Context(),
		lister,
		preDeleteTestDriverName,
		backoff,
	)

	// Assert
	require.EqualError(
		t,
		err,
		"found 2 PersistentVolume(s) still using CSI driver \"azurelustre.csi.azure.com\": volume-a, volume-b",
	)
	require.Len(t, lister.options, 2)
	assert.Equal(t, int64(500), lister.options[0].Limit)
	assert.Empty(t, lister.options[0].Continue)
	assert.Equal(t, "second-page", lister.options[1].Continue)
}

func TestCheckPersistentVolumesBeforeUninstallHonorsCancellation(t *testing.T) {
	// Arrange
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	lister := &fakePersistentVolumeLister{}
	backoff := wait.Backoff{Steps: 2}

	// Act
	err := checkPersistentVolumesBeforeUninstall(ctx, lister, preDeleteTestDriverName, backoff)

	// Assert
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, lister.options)
}

func TestCheckPersistentVolumesBeforeUninstallFailsClosedOnLaterPage(t *testing.T) {
	lister := &fakePersistentVolumeLister{responses: []persistentVolumeListResponse{
		{list: &corev1.PersistentVolumeList{ListMeta: metav1.ListMeta{Continue: "second-page"}}},
		{err: errors.New("later page unavailable")},
	}}

	err := checkPersistentVolumesBeforeUninstall(
		t.Context(), lister, preDeleteTestDriverName, wait.Backoff{Steps: 1},
	)

	require.EqualError(t, err, "list PersistentVolumes after 1 attempts: later page unavailable")
	require.Len(t, lister.options, 2)
	assert.Equal(t, "second-page", lister.options[1].Continue)
}

func TestCheckPersistentVolumesBeforeUninstallRestartsPaginationOnRetry(t *testing.T) {
	lister := &fakePersistentVolumeLister{responses: []persistentVolumeListResponse{
		{list: &corev1.PersistentVolumeList{
			ListMeta: metav1.ListMeta{Continue: "expired-page"},
			Items:    []corev1.PersistentVolume{csiPersistentVolume("deleted-volume", preDeleteTestDriverName)},
		}},
		{err: errors.New("continuation expired")},
		{list: &corev1.PersistentVolumeList{ListMeta: metav1.ListMeta{Continue: "fresh-page"}}},
		{list: &corev1.PersistentVolumeList{
			Items: []corev1.PersistentVolume{csiPersistentVolume("remaining-volume", preDeleteTestDriverName)},
		}},
	}}

	err := checkPersistentVolumesBeforeUninstall(
		t.Context(), lister, preDeleteTestDriverName, wait.Backoff{Steps: 2},
	)

	require.EqualError(t, err,
		"found 1 PersistentVolume(s) still using CSI driver \"azurelustre.csi.azure.com\": remaining-volume")
	require.Len(t, lister.options, 4)
	assert.Equal(t, "expired-page", lister.options[1].Continue)
	assert.Empty(t, lister.options[2].Continue, "retry must start a fresh list, not resume the failed snapshot")
	assert.Equal(t, "fresh-page", lister.options[3].Continue)
}

func TestCheckPersistentVolumesBeforeUninstallDeadlineStopsRetry(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	lister := &fakePersistentVolumeLister{responses: []persistentVolumeListResponse{
		{err: errors.New("API unavailable")},
	}}

	err := checkPersistentVolumesBeforeUninstall(
		ctx, lister, preDeleteTestDriverName, wait.Backoff{Steps: 2, Duration: time.Hour},
	)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.LessOrEqual(t, len(lister.options), 1)
}
