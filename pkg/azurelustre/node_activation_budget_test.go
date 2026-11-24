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
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func activationBudgetTestClient(t *testing.T, count int) (*fake.Clientset, []*corev1.Node) {
	t.Helper()
	objects := make([]runtime.Object, 0, count)
	nodes := make([]*corev1.Node, 0, count)
	for i := range count {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("node-%d", i), UID: types.UID(fmt.Sprintf("uid-%d", i)),
			ResourceVersion: strconv.Itoa(i + 1),
			Annotations:     map[string]string{"example.invalid/preserved": "yes"},
		}}
		nodes = append(nodes, node)
		objects = append(objects, node.DeepCopy())
	}
	client := fake.NewClientset(objects...)
	generation := count + 1
	var mu sync.Mutex
	leases := coordinationv1.SchemeGroupVersion.WithResource("leases")
	nodeResource := corev1.SchemeGroupVersion.WithResource("nodes")
	// The stock tracker does not implement resourceVersion compare-and-swap.
	// Model that API-server guarantee so stale writers genuinely conflict.
	client.PrependReactor("create", "leases", func(action clienttesting.Action) (bool, runtime.Object, error) {
		mu.Lock()
		defer mu.Unlock()
		creation, ok := action.(clienttesting.CreateAction)
		if !ok {
			return true, nil, errors.New("expected Lease create action")
		}
		original, ok := creation.GetObject().(*coordinationv1.Lease)
		if !ok {
			return true, nil, errors.New("expected Lease object")
		}
		lease := original.DeepCopy()
		generation++
		lease.ResourceVersion = strconv.Itoa(generation)
		err := client.Tracker().Create(leases, lease, action.GetNamespace())
		return true, lease, err
	})
	client.PrependReactor("update", "leases", func(action clienttesting.Action) (bool, runtime.Object, error) {
		mu.Lock()
		defer mu.Unlock()
		update, ok := action.(clienttesting.UpdateAction)
		if !ok {
			return true, nil, errors.New("expected Lease update action")
		}
		original, ok := update.GetObject().(*coordinationv1.Lease)
		if !ok {
			return true, nil, errors.New("expected Lease object")
		}
		lease := original.DeepCopy()
		object, err := client.Tracker().Get(leases, action.GetNamespace(), lease.Name)
		if err != nil {
			return true, nil, err
		}
		current, ok := object.(*coordinationv1.Lease)
		if !ok {
			return true, nil, errors.New("expected stored Lease")
		}
		if current.ResourceVersion != lease.ResourceVersion {
			return true, nil, apierrors.NewConflict(leases.GroupResource(), lease.Name, errors.New("stale lease"))
		}
		generation++
		lease.ResourceVersion = strconv.Itoa(generation)
		err = client.Tracker().Update(leases, lease, action.GetNamespace())
		return true, lease, err
	})
	client.PrependReactor("patch", "nodes", func(action clienttesting.Action) (bool, runtime.Object, error) {
		mu.Lock()
		defer mu.Unlock()
		patch, ok := action.(clienttesting.PatchAction)
		if !ok {
			return true, nil, errors.New("expected Node patch action")
		}
		var data struct {
			Metadata metav1.ObjectMeta `json:"metadata"`
			Spec     struct {
				Unschedulable *bool `json:"unschedulable"`
			} `json:"spec"`
		}
		if err := json.Unmarshal(patch.GetPatch(), &data); err != nil {
			return true, nil, err
		}
		object, err := client.Tracker().Get(nodeResource, "", patch.GetName())
		if err != nil {
			return true, nil, err
		}
		current, ok := object.(*corev1.Node)
		if !ok {
			return true, nil, errors.New("expected stored Node")
		}
		node := current.DeepCopy()
		if node.ResourceVersion != data.Metadata.ResourceVersion || node.UID != data.Metadata.UID {
			return true, nil, apierrors.NewConflict(nodeResource.GroupResource(), node.Name, errors.New("stale node"))
		}
		maps.Copy(node.Annotations, data.Metadata.Annotations)
		if data.Spec.Unschedulable != nil {
			node.Spec.Unschedulable = *data.Spec.Unschedulable
		}
		generation++
		node.ResourceVersion = strconv.Itoa(generation)
		err = client.Tracker().Update(nodeResource, node, "")
		return true, node, err
	})
	return client, nodes
}

func activationBudgetState(t *testing.T, reservation *nodeActivationReservation, phase string) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"id": reservation.ID, "nodeUID": reservation.NodeUID, "phase": phase,
		"ownsCordon": reservation.OwnsCordon,
		"deadline":   "2000-01-01T00:00:00Z",
	})
	require.NoError(t, err)
	return string(raw)
}

func TestActivationBudgetOverlappingControllers(t *testing.T) {
	client, nodes := activationBudgetTestClient(t, 12)
	var workers sync.WaitGroup
	results := make(chan *nodeActivationReservation, len(nodes))
	failures := make(chan error, len(nodes))
	for _, node := range nodes {
		workers.Go(func() {
			driver := &Driver{kubeClient: client, statusControllerElectionNamespace: "control"}
			reservation, err := driver.reserveNodeActivation(t.Context(), node, "request-"+node.Name, 2)
			results <- reservation
			failures <- err
		})
	}
	workers.Wait()
	close(results)
	close(failures)
	for err := range failures {
		require.NoError(t, err)
	}
	var reserved int
	for result := range results {
		if result != nil {
			reserved++
		}
	}
	assert.Equal(t, 2, reserved)
}

func TestActivationBudgetFencesAbandonedGrant(t *testing.T) {
	client, nodes := activationBudgetTestClient(t, 2)
	driver := &Driver{kubeClient: client, statusControllerElectionNamespace: "control"}
	reservation, err := driver.reserveNodeActivation(t.Context(), nodes[0], "old-request", 1)
	require.NoError(t, err)
	require.NotNil(t, reservation)
	blocked, err := driver.reserveNodeActivation(t.Context(), nodes[1], "next-request", 1)
	require.NoError(t, err)
	require.Nil(t, blocked)

	// Simulate a grant already past its ledger read but delayed before PATCH.
	delayedPatch, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"uid": reservation.NodeUID, "resourceVersion": reservation.NodeResourceVersion,
			"annotations": map[string]string{nodeActivationAnnotation: activationBudgetState(t, reservation, "Waiting")},
		},
		"spec": map[string]any{"unschedulable": true},
	})
	require.NoError(t, err)
	require.NoError(t, driver.releaseNodeActivation(t.Context(), reservation.NodeUID, reservation.ID))
	next, err := driver.reserveNodeActivation(t.Context(), nodes[1], "next-request", 1)
	require.NoError(t, err)
	require.NotNil(t, next)
	_, err = client.CoreV1().Nodes().Patch(t.Context(), nodes[0].Name, types.MergePatchType, delayedPatch, metav1.PatchOptions{})
	require.True(t, apierrors.IsConflict(err), "delayed cordon must conflict after its slot is reused")
	_, err = driver.cordonReservedNode(t.Context(), *reservation, activationBudgetState(t, reservation, "Waiting"))
	require.ErrorContains(t, err, "no longer exists")
	node, err := client.CoreV1().Nodes().Get(t.Context(), nodes[0].Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.False(t, node.Spec.Unschedulable)
	assert.Equal(t, "yes", node.Annotations["example.invalid/preserved"])
}

func TestActivationBudgetRetainsActiveAndOwnedCordons(t *testing.T) {
	for _, phase := range []string{"Waiting", "Switching", "Failed", "Unknown", "Succeeded", "Recovered", "Deferred"} {
		t.Run(phase, func(t *testing.T) {
			client, nodes := activationBudgetTestClient(t, 1)
			driver := &Driver{kubeClient: client, statusControllerElectionNamespace: "control"}
			reservation, err := driver.reserveNodeActivation(t.Context(), nodes[0], "request", 1)
			require.NoError(t, err)
			require.NotNil(t, reservation)
			node, err := driver.cordonReservedNode(t.Context(), *reservation, activationBudgetState(t, reservation, "Waiting"))
			require.NoError(t, err)
			patch, err := json.Marshal(map[string]any{"metadata": map[string]any{
				"uid": node.UID, "resourceVersion": node.ResourceVersion,
				"annotations": map[string]string{nodeActivationAnnotation: activationBudgetState(t, reservation, phase)},
			}})
			require.NoError(t, err)
			_, err = client.CoreV1().Nodes().Patch(t.Context(), node.Name, types.MergePatchType, patch, metav1.PatchOptions{})
			require.NoError(t, err)
			require.ErrorIs(t, driver.releaseNodeActivation(t.Context(), reservation.NodeUID, reservation.ID),
				errActivationReservationActive)
		})
	}
}

func TestActivationBudgetPreservesExternalCordon(t *testing.T) {
	client, nodes := activationBudgetTestClient(t, 1)
	nodes[0].Spec.Unschedulable = true
	require.NoError(t, client.Tracker().Update(corev1.SchemeGroupVersion.WithResource("nodes"), nodes[0], ""))
	driver := &Driver{kubeClient: client, statusControllerElectionNamespace: "control"}
	reservation, err := driver.reserveNodeActivation(t.Context(), nodes[0], "request", 1)
	require.NoError(t, err)
	require.NotNil(t, reservation)
	require.False(t, reservation.OwnsCordon)
	node, err := driver.cordonReservedNode(t.Context(), *reservation, activationBudgetState(t, reservation, "Waiting"))
	require.NoError(t, err)
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"uid": node.UID, "resourceVersion": node.ResourceVersion,
		"annotations": map[string]string{nodeActivationAnnotation: activationBudgetState(t, reservation, "Recovered")},
	}})
	require.NoError(t, err)
	_, err = client.CoreV1().Nodes().Patch(t.Context(), node.Name, types.MergePatchType, patch, metav1.PatchOptions{})
	require.NoError(t, err)
	require.NoError(t, driver.releaseNodeActivation(t.Context(), reservation.NodeUID, reservation.ID))
	node, err = client.CoreV1().Nodes().Get(t.Context(), node.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, node.Spec.Unschedulable)
}

func TestActivationBudgetReleaseAfterControllerRestart(t *testing.T) {
	client, nodes := activationBudgetTestClient(t, 2)
	driver := &Driver{kubeClient: client, statusControllerElectionNamespace: "control"}
	reservation, err := driver.reserveNodeActivation(t.Context(), nodes[0], "request", 1)
	require.NoError(t, err)
	require.NotNil(t, reservation)
	node, err := driver.cordonReservedNode(t.Context(), *reservation, activationBudgetState(t, reservation, "Waiting"))
	require.NoError(t, err)
	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"uid": node.UID, "resourceVersion": node.ResourceVersion,
			"annotations": map[string]string{nodeActivationAnnotation: activationBudgetState(t, reservation, "Deferred")},
		},
		"spec": map[string]any{"unschedulable": false},
	})
	require.NoError(t, err)
	_, err = client.CoreV1().Nodes().Patch(t.Context(), node.Name, types.MergePatchType, patch, metav1.PatchOptions{})
	require.NoError(t, err)
	successor := &Driver{kubeClient: client, statusControllerElectionNamespace: "control"}
	require.NoError(t, successor.releaseNodeActivation(t.Context(), reservation.NodeUID, reservation.ID))
	next, err := successor.reserveNodeActivation(t.Context(), nodes[1], "next", 1)
	require.NoError(t, err)
	require.NotNil(t, next)
}

func TestActivationBudgetFailedReleaseRetainsSlot(t *testing.T) {
	client, nodes := activationBudgetTestClient(t, 2)
	driver := &Driver{kubeClient: client, statusControllerElectionNamespace: "control"}
	reservation, err := driver.reserveNodeActivation(t.Context(), nodes[0], "request", 1)
	require.NoError(t, err)
	require.NotNil(t, reservation)
	failUpdate := true
	client.PrependReactor("update", "leases", func(clienttesting.Action) (bool, runtime.Object, error) {
		if failUpdate {
			failUpdate = false
			return true, nil, apierrors.NewServiceUnavailable("injected write failure")
		}
		return false, nil, nil
	})
	require.Error(t, driver.releaseNodeActivation(t.Context(), reservation.NodeUID, reservation.ID))
	blocked, err := driver.reserveNodeActivation(t.Context(), nodes[1], "next", 1)
	require.NoError(t, err)
	assert.Nil(t, blocked)
	require.NoError(t, driver.releaseNodeActivation(t.Context(), reservation.NodeUID, reservation.ID))
	next, err := driver.reserveNodeActivation(t.Context(), nodes[1], "next", 1)
	require.NoError(t, err)
	require.NotNil(t, next)
}

func TestActivationBudgetOldReleaseCannotRemoveNewRequest(t *testing.T) {
	client, nodes := activationBudgetTestClient(t, 2)
	driver := &Driver{kubeClient: client, statusControllerElectionNamespace: "control"}
	reservation, err := driver.reserveNodeActivation(t.Context(), nodes[0], "old", 1)
	require.NoError(t, err)
	require.NotNil(t, reservation)
	require.NoError(t, driver.releaseNodeActivation(t.Context(), reservation.NodeUID, reservation.ID))
	node, err := client.CoreV1().Nodes().Get(t.Context(), nodes[0].Name, metav1.GetOptions{})
	require.NoError(t, err)
	next, err := driver.reserveNodeActivation(t.Context(), node, "new", 1)
	require.NoError(t, err)
	require.NotNil(t, next)
	require.NoError(t, driver.releaseNodeActivation(t.Context(), reservation.NodeUID, reservation.ID))
	blocked, err := driver.reserveNodeActivation(t.Context(), nodes[1], "other-node", 1)
	require.NoError(t, err)
	assert.Nil(t, blocked)
}

func TestActivationBudgetRejectsCorruptLedger(t *testing.T) {
	for _, raw := range []string{"", "null", "{", `{"uid-0":{"id":"x","nodeUID":"wrong"}}`} {
		t.Run(raw, func(t *testing.T) {
			client, nodes := activationBudgetTestClient(t, 1)
			_, err := client.CoordinationV1().Leases("control").Create(t.Context(), &coordinationv1.Lease{
				ObjectMeta: metav1.ObjectMeta{
					Name: nodeActivationBudgetLease, Namespace: "control",
					Annotations: map[string]string{activationReservationsKey: raw},
				},
			}, metav1.CreateOptions{})
			require.NoError(t, err)
			driver := &Driver{kubeClient: client, statusControllerElectionNamespace: "control"}
			reservation, err := driver.reserveNodeActivation(t.Context(), nodes[0], "request", 1)
			require.Error(t, err)
			assert.Nil(t, reservation)
		})
	}
}
