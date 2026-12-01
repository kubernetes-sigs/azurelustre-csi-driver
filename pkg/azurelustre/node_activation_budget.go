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
	"fmt"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
)

const (
	nodeActivationBudgetLease = "azurelustre-node-activation-budget"
	nodeActivationAnnotation  = nodeFactAnnotationPrefix + "activation"
	nodeActivationFence       = nodeFactAnnotationPrefix + "activation-fence"
	activationReservationsKey = nodeFactAnnotationPrefix + "reservations"
	activationTeardownKey     = nodeFactAnnotationPrefix + "teardown"
)

var errActivationReservationActive = errors.New("node activation still owns its reservation")

type nodeActivationReservation struct {
	ID                  string `json:"id"`
	NodeName            string `json:"nodeName"`
	NodeUID             string `json:"nodeUID"`
	NodeResourceVersion string `json:"nodeResourceVersion"`
	OwnsCordon          bool   `json:"ownsCordon"`
}

// A reservation binds the grant to the Node version observed BEFORE reserving
// the slot. A cordon writer must use this version without retrying on a newer
// Node. This lets another controller fence an abandoned grant before reusing
// its slot, even if the former leader resumes after losing leadership.
func (d *Driver) reserveNodeActivation(
	ctx context.Context, node *corev1.Node, requestID string, limit int,
) (*nodeActivationReservation, error) {
	if d.kubeClient == nil || d.statusControllerElectionNamespace == "" ||
		node == nil || node.Name == "" || node.UID == "" || node.ResourceVersion == "" ||
		requestID == "" || limit < 1 {
		return nil, errors.New("activation reservation requires a client, control namespace, Node identity, request ID and positive limit")
	}
	var reserved *nodeActivationReservation
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		lease, err := d.getNodeActivationBudget(ctx)
		if err != nil {
			return err
		}
		reservations, err := readNodeActivationReservations(lease)
		if err != nil {
			return err
		}
		if existing, ok := reservations[string(node.UID)]; ok {
			if existing.ID == requestID {
				reserved = &existing
			}
			return nil
		}
		if _, paused := lease.Annotations[activationTeardownKey]; paused {
			return nil
		}
		if len(reservations) >= limit {
			return nil
		}
		reservation := nodeActivationReservation{
			ID: requestID, NodeName: node.Name, NodeUID: string(node.UID),
			NodeResourceVersion: node.ResourceVersion,
			OwnsCordon:          !node.Spec.Unschedulable,
		}
		reservations[reservation.NodeUID] = reservation
		if err := d.writeNodeActivationBudget(ctx, lease, reservations); err != nil {
			return err
		}
		reserved = &reservation
		return nil
	})
	return reserved, err
}

func (d *Driver) cordonReservedNode(
	ctx context.Context, reservation nodeActivationReservation, activationJSON string,
) (*corev1.Node, error) {
	var state struct {
		ID         string `json:"id"`
		NodeUID    string `json:"nodeUID"`
		Phase      string `json:"phase"`
		OwnsCordon bool   `json:"ownsCordon"`
	}
	if err := json.Unmarshal([]byte(activationJSON), &state); err != nil ||
		state.ID != reservation.ID || state.NodeUID != reservation.NodeUID ||
		state.Phase != "Waiting" || state.OwnsCordon != reservation.OwnsCordon {
		return nil, errors.New("cordon state does not match the activation reservation")
	}
	lease, err := d.getNodeActivationBudget(ctx)
	if err != nil {
		return nil, err
	}
	reservations, err := readNodeActivationReservations(lease)
	if err != nil {
		return nil, err
	}
	if current, ok := reservations[reservation.NodeUID]; !ok || current != reservation {
		return nil, errors.New("activation reservation no longer exists")
	}
	patch, err := json.Marshal(map[string]any{
		nodeMetadataKey: map[string]any{
			nodeUIDKey:             reservation.NodeUID,
			nodeResourceVersionKey: reservation.NodeResourceVersion,
			nodeAnnotationsKey:     map[string]string{nodeActivationAnnotation: activationJSON},
		},
		"spec": map[string]any{"unschedulable": true},
	})
	if err != nil {
		return nil, err
	}
	return d.kubeClient.CoreV1().Nodes().Patch(ctx, reservation.NodeName, types.MergePatchType,
		patch, metav1.PatchOptions{})
}

// No time-based expiry is used here: a node may already be partially unloaded.
// The controller must commit a terminal Node phase before releasing an active
// reservation. An unused reservation is released only after its original Node
// version can no longer accept a delayed cordon.
func (d *Driver) releaseNodeActivation(ctx context.Context, nodeUID, requestID string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		lease, err := d.getNodeActivationBudget(ctx)
		if err != nil {
			return err
		}
		reservations, err := readNodeActivationReservations(lease)
		if err != nil {
			return err
		}
		reservation, ok := reservations[nodeUID]
		if !ok || reservation.ID != requestID {
			return nil
		}
		if err := d.fenceNodeActivationReservation(ctx, reservation); err != nil {
			return err
		}
		delete(reservations, nodeUID)
		return d.writeNodeActivationBudget(ctx, lease, reservations)
	})
}

func (d *Driver) getNodeActivationBudget(ctx context.Context) (*coordinationv1.Lease, error) {
	if d.kubeClient == nil || d.statusControllerElectionNamespace == "" {
		return nil, errors.New("activation budget requires a client and exclusive control namespace")
	}
	leases := d.kubeClient.CoordinationV1().Leases(d.statusControllerElectionNamespace)
	lease, err := leases.Get(ctx, nodeActivationBudgetLease, metav1.GetOptions{})
	if !apierrors.IsNotFound(err) {
		return lease, err
	}
	lease, err = leases.Create(ctx, &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      nodeActivationBudgetLease,
			Namespace: d.statusControllerElectionNamespace,
			Labels: map[string]string{
				"app.kubernetes.io/name":      "azurelustre-csi-driver",
				"app.kubernetes.io/component": "node-activation-budget",
			},
			Annotations: map[string]string{activationReservationsKey: "{}"},
		},
	}, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		// Two leaders may race the initial create. Retry with a fresh read.
		err = apierrors.NewConflict(schema.GroupResource{Group: coordinationv1.GroupName, Resource: "leases"},
			nodeActivationBudgetLease, err)
	}
	return lease, err
}

func readNodeActivationReservations(lease *coordinationv1.Lease) (map[string]nodeActivationReservation, error) {
	raw := lease.Annotations[activationReservationsKey]
	var reservations map[string]nodeActivationReservation
	if err := json.Unmarshal([]byte(raw), &reservations); err != nil || reservations == nil {
		return nil, fmt.Errorf("invalid activation reservation ledger in Lease %s", lease.Name)
	}
	for uid, reservation := range reservations {
		if uid == "" || reservation.NodeUID != uid || reservation.ID == "" ||
			reservation.NodeName == "" || reservation.NodeResourceVersion == "" {
			return nil, fmt.Errorf("invalid activation reservation for Node UID %q", uid)
		}
	}
	return reservations, nil
}

func (d *Driver) writeNodeActivationBudget(
	ctx context.Context, lease *coordinationv1.Lease, reservations map[string]nodeActivationReservation,
) error {
	raw, err := json.Marshal(reservations)
	if err != nil {
		return err
	}
	lease = lease.DeepCopy()
	lease.Annotations[activationReservationsKey] = string(raw)
	_, err = d.kubeClient.CoordinationV1().Leases(d.statusControllerElectionNamespace).
		Update(ctx, lease, metav1.UpdateOptions{})
	return err
}

func (d *Driver) fenceNodeActivationReservation(ctx context.Context, reservation nodeActivationReservation) error {
	nodes := d.kubeClient.CoreV1().Nodes()
	node, err := nodes.Get(ctx, reservation.NodeName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) || (err == nil && string(node.UID) != reservation.NodeUID) {
		return nil
	}
	if err != nil {
		return err
	}
	if raw := node.Annotations[nodeActivationAnnotation]; raw != "" {
		var activation struct {
			ID         string `json:"id"`
			Phase      string `json:"phase"`
			OwnsCordon bool   `json:"ownsCordon"`
		}
		if err := json.Unmarshal([]byte(raw), &activation); err != nil || activation.ID == "" {
			return errors.New("cannot release reservation with malformed Node activation state")
		}
		if activation.ID == reservation.ID {
			switch activation.Phase {
			case "Succeeded", "Recovered", "Deferred", "Cancelled":
				if reservation.OwnsCordon && activation.OwnsCordon && node.Spec.Unschedulable {
					return errActivationReservationActive
				}
			default:
				return errActivationReservationActive
			}
		}
	}
	if node.ResourceVersion != reservation.NodeResourceVersion {
		return nil
	}
	patch, err := json.Marshal(map[string]any{
		nodeMetadataKey: map[string]any{
			nodeUIDKey:             reservation.NodeUID,
			nodeResourceVersionKey: reservation.NodeResourceVersion,
			nodeAnnotationsKey:     map[string]string{nodeActivationFence: reservation.ID},
		},
	})
	if err != nil {
		return err
	}
	_, err = nodes.Patch(ctx, node.Name, types.MergePatchType, patch, metav1.PatchOptions{})
	return err
}
