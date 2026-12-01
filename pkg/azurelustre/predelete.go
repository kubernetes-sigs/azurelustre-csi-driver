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
	"sort"
	"strings"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
)

const (
	persistentVolumePageLimit int64 = 500
	preDeleteNodePageLimit    int64 = 500
)

var (
	preDeleteListBackoff = wait.Backoff{
		Duration: 2 * time.Second,
		Factor:   1,
		Steps:    6,
	}
	preDeleteKubeClientFactory = getKubeClient
)

type persistentVolumeLister interface {
	List(ctx context.Context, options metav1.ListOptions) (*corev1.PersistentVolumeList, error)
}

// CheckPersistentVolumesBeforeUninstall blocks uninstall while this driver owns PersistentVolumes.
func CheckPersistentVolumesBeforeUninstall(ctx context.Context, driverName string) error {
	kubeClient, err := preDeleteKubeClientFactory()
	if err != nil {
		return fmt.Errorf("create in-cluster Kubernetes client: %w", err)
	}

	return checkPersistentVolumesBeforeUninstall(
		ctx,
		kubeClient.CoreV1().PersistentVolumes(),
		driverName,
		preDeleteListBackoff,
	)
}

// CheckNodeActivationsBeforeUninstall pauses new grants before checking durable ownership.
func CheckNodeActivationsBeforeUninstall(ctx context.Context, controlNamespace string) error {
	if strings.TrimSpace(controlNamespace) == "" {
		return errors.New("STATUS_CONTROLLER_ELECTION_NAMESPACE is required for activation teardown")
	}
	client, err := preDeleteKubeClientFactory()
	if err != nil {
		return fmt.Errorf("create in-cluster Kubernetes client: %w", err)
	}
	driver := &Driver{kubeClient: client, statusControllerElectionNamespace: controlNamespace}
	if err := driver.checkNodeActivationsBeforeUninstall(ctx); err != nil {
		return fmt.Errorf("activation teardown blocked; retain the driver and control namespace for recovery: %w", err)
	}
	return nil
}

func (d *Driver) checkNodeActivationsBeforeUninstall(ctx context.Context) error {
	namespace, err := d.kubeClient.CoreV1().Namespaces().Get(
		ctx, d.statusControllerElectionNamespace, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		// Controllers cannot create this namespace. A legacy/removed install
		// needs no interlock, but surviving Node ownership still blocks teardown.
		return d.checkInactiveNodeActivations(ctx)
	}
	if err != nil {
		return err
	}
	if namespace.DeletionTimestamp != nil {
		return errors.New("activation control namespace is already terminating")
	}
	var paused *coordinationv1.Lease
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		leases := d.kubeClient.CoordinationV1().Leases(d.statusControllerElectionNamespace)
		lease, getErr := leases.Get(ctx, nodeActivationBudgetLease, metav1.GetOptions{})
		if apierrors.IsNotFound(getErr) {
			// Never replace a lost ledger while Node obligations survive.
			if nodeErr := d.checkInactiveNodeActivations(ctx); nodeErr != nil {
				return nodeErr
			}
			lease, getErr = d.getNodeActivationBudget(ctx)
		}
		if getErr != nil {
			return getErr
		}
		if _, readErr := readNodeActivationReservations(lease); readErr != nil {
			return readErr
		}
		if _, alreadyPaused := lease.Annotations[activationTeardownKey]; alreadyPaused {
			paused = lease
			return nil
		}
		// This update conflicts with reservation writes on the same Lease.
		// Retain the marker across failure/restart; only an explicit cancellation
		// of teardown may reopen grants.
		lease = lease.DeepCopy()
		lease.Annotations[activationTeardownKey] = "requested"
		var updateErr error
		paused, updateErr = leases.Update(ctx, lease, metav1.UpdateOptions{})
		return updateErr
	})
	if err != nil {
		return err
	}
	reservations, err := readNodeActivationReservations(paused)
	if err != nil {
		return err
	}
	if len(reservations) != 0 {
		names := make([]string, 0, len(reservations))
		for _, reservation := range reservations {
			names = append(names, reservation.NodeName)
		}
		sort.Strings(names)
		return fmt.Errorf("new grants are paused; activation reservations remain for Nodes: %s", strings.Join(names, ", "))
	}
	return d.checkInactiveNodeActivations(ctx)
}

func (d *Driver) checkInactiveNodeActivations(ctx context.Context) error {
	options := metav1.ListOptions{Limit: preDeleteNodePageLimit}
	for {
		page, err := d.kubeClient.CoreV1().Nodes().List(ctx, options)
		if err != nil {
			return fmt.Errorf("list Nodes before uninstall: %w", err)
		}
		for i := range page.Items {
			node := &page.Items[i]
			state, err := readNodeActivation(node)
			if err != nil {
				return fmt.Errorf("node %s has invalid activation state: %w", node.Name, err)
			}
			if state != nil && (state.holdingSlot() || state.OwnsCordon) {
				return fmt.Errorf("node %s still owns activation %s (%s)", node.Name, state.ID, state.Phase)
			}
		}
		if page.Continue == "" {
			return nil
		}
		options.Continue = page.Continue
	}
}

func checkPersistentVolumesBeforeUninstall(
	ctx context.Context,
	lister persistentVolumeLister,
	driverName string,
	backoff wait.Backoff,
) error {
	if strings.TrimSpace(driverName) == "" {
		return errors.New("CSI driver name must not be empty")
	}

	var persistentVolumeNames []string
	var listErr error
	retryErr := wait.ExponentialBackoffWithContext(ctx, backoff, func(ctx context.Context) (bool, error) {
		persistentVolumeNames, listErr = listPersistentVolumesForDriver(ctx, lister, driverName)
		return listErr == nil, nil
	})
	if retryErr != nil {
		if wait.Interrupted(retryErr) && ctx.Err() == nil && listErr != nil {
			return fmt.Errorf("list PersistentVolumes after %d attempts: %w", backoff.Steps, listErr)
		}
		return fmt.Errorf("list PersistentVolumes: %w", retryErr)
	}

	if len(persistentVolumeNames) > 0 {
		return fmt.Errorf(
			"found %d PersistentVolume(s) still using CSI driver %q: %s",
			len(persistentVolumeNames),
			driverName,
			strings.Join(persistentVolumeNames, ", "),
		)
	}

	return nil
}

func listPersistentVolumesForDriver(
	ctx context.Context,
	lister persistentVolumeLister,
	driverName string,
) ([]string, error) {
	options := metav1.ListOptions{Limit: persistentVolumePageLimit}
	persistentVolumeNames := make([]string, 0)

	for {
		page, err := lister.List(ctx, options)
		if err != nil {
			return nil, err
		}

		for index := range page.Items {
			persistentVolume := &page.Items[index]
			if persistentVolume.Spec.CSI != nil && persistentVolume.Spec.CSI.Driver == driverName {
				persistentVolumeNames = append(persistentVolumeNames, persistentVolume.Name)
			}
		}

		if page.Continue == "" {
			break
		}
		options.Continue = page.Continue
	}

	sort.Strings(persistentVolumeNames)
	return persistentVolumeNames, nil
}
