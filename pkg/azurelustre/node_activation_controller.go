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
	"sort"
	"time"

	"github.com/pborman/uuid"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
)

func (d *Driver) reconcileNodeActivations(
	ctx context.Context, nodes []corev1.Node, pods []corev1.Pod,
	facts map[string]*coordinationv1.Lease, revisions map[string]string, daemonsets []appsv1.DaemonSet,
) error {
	if d.statusControllerElectionNamespace == "" {
		return nil
	}
	policy, policyErr := d.freshActivationPolicy(ctx)
	nodesByName := make(map[string]*corev1.Node, len(nodes))
	podsByNode := make(map[string]*corev1.Pod, len(pods))
	podCounts := make(map[string]int, len(pods))
	fleet := 0
	for i := range nodes {
		node := &nodes[i]
		nodesByName[node.Name] = node
		if matchingNodeDaemonSet(node, daemonsets) != nil {
			fleet++
		}
	}
	for i := range pods {
		pod := &pods[i]
		podCounts[pod.Spec.NodeName]++
		podsByNode[pod.Spec.NodeName] = pod
	}
	lease, err := d.kubeClient.CoordinationV1().Leases(d.statusControllerElectionNamespace).
		Get(ctx, nodeActivationBudgetLease, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		for _, node := range nodesByName {
			state, stateErr := readNodeActivation(node)
			if stateErr != nil || (state != nil && (state.holdingSlot() || state.OwnsCordon)) {
				return errors.New("activation ledger is missing while Node activation state exists; refusing to reset the budget")
			}
		}
		lease, err = d.getNodeActivationBudget(ctx)
	}
	if err != nil {
		return err
	}
	reservations, err := readNodeActivationReservations(lease)
	if err != nil {
		return err
	}
	for _, node := range nodesByName {
		state, stateErr := readNodeActivation(node)
		if stateErr != nil || (state != nil && (state.holdingSlot() || state.OwnsCordon) &&
			reservations[string(node.UID)].ID != state.ID) {
			return errors.New("node activation has no matching budget reservation; refusing new grants")
		}
	}
	var failures []error
	now := time.Now().UTC()
	for uid, reservation := range reservations {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		node := nodesByName[reservation.NodeName]
		var state *nodeActivationState
		if node != nil && string(node.UID) == uid {
			state, err = readNodeActivation(node)
			if err != nil {
				failures = append(failures, fmt.Errorf("node %s: %w", node.Name, err))
				continue
			}
		}
		if state != nil && state.ID == reservation.ID && state.holdingSlot() {
			pod := podsByNode[node.Name]
			if podCounts[node.Name] != 1 {
				pod = nil
			}
			updated, updateErr := d.advanceNodeActivation(ctx, node, pod, facts[node.Name], state, policy, policyErr, now)
			if updateErr != nil {
				failures = append(failures, updateErr)
				continue
			}
			if updated != nil {
				nodesByName[node.Name] = updated
				state, err = readNodeActivation(updated)
				if err != nil {
					failures = append(failures, err)
					continue
				}
			}
			if state.holdingSlot() {
				continue
			}
		}
		if err := d.releaseNodeActivation(ctx, uid, reservation.ID); err != nil {
			failures = append(failures, err)
		} else {
			delete(reservations, uid)
		}
	}
	if policyErr != nil || policy == nil {
		return errors.Join(errors.Join(failures...), policyErr)
	}
	limit, err := policy.Activation.budget(fleet)
	if err != nil {
		return errors.Join(errors.Join(failures...), err)
	}
	names := make([]string, 0, len(nodesByName))
	for name := range nodesByName {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if len(reservations) >= limit || ctx.Err() != nil {
			break
		}
		node, pod := nodesByName[name], podsByNode[name]
		if podCounts[name] != 1 || matchingNodeDaemonSet(node, daemonsets) == nil ||
			!d.nodeActivationEligible(node, pod, facts[name], policy, revisions, now) {
			continue
		}
		state, stateErr := readNodeActivation(node)
		if stateErr != nil || (state != nil && state.holdingSlot()) {
			continue
		}
		target := facts[name].Annotations[nodeFactAnnotationPrefix+"desired-client"]
		if state != nil && state.Target == target && now.Before(state.RetryAfter) {
			continue
		}
		request := nodeActivationState{
			ID: uuid.New(), NodeUID: string(node.UID), PodUID: string(pod.UID),
			BootID: facts[name].Annotations[nodeFactAnnotationPrefix+"boot-id"],
			Source: facts[name].Annotations[nodeFactAnnotationPrefix+"loaded-client"], Target: target,
			PolicyFingerprint: policy.fingerprint, Phase: activationWaiting,
			OwnsCordon: !node.Spec.Unschedulable, LastNotice: now,
			Deadline:              now.Add(time.Duration(policy.Activation.WaitTimeoutSeconds) * time.Second),
			RetryDelaySeconds:     policy.Activation.RetryDelaySeconds,
			WaitingMessageSeconds: policy.Activation.WaitingMessageSeconds,
			Message:               "Waiting for existing Lustre mounts to be released without eviction. " + activationGuidanceURL,
		}
		if err := request.validate(); err != nil {
			failures = append(failures, err)
			continue
		}
		reservation, err := d.reserveNodeActivation(ctx, node, request.ID, limit)
		if err != nil {
			failures = append(failures, err)
			break
		}
		if reservation == nil {
			break
		}
		reservations[reservation.NodeUID] = *reservation
		raw, err := json.Marshal(request)
		if err == nil {
			_, err = d.cordonReservedNode(ctx, *reservation, string(raw))
		}
		if err != nil {
			// A lost PATCH response may hide a successful cordon. The release
			// primitive checks the live Node and fences before freeing its slot.
			failures = append(failures, err, d.releaseNodeActivation(ctx, reservation.NodeUID, reservation.ID))
			continue
		}
		klog.Infof("Node %s waiting for Lustre client activation %s -> %s; no Pods will be evicted. %s",
			node.Name, request.Source, request.Target, activationGuidanceURL)
	}
	return errors.Join(failures...)
}

func (d *Driver) nodeActivationEligible(
	node *corev1.Node, pod *corev1.Pod, lease *coordinationv1.Lease,
	policy *compatibilityPolicy, revisions map[string]string, now time.Time,
) bool {
	if pod == nil || lease == nil || node.DeletionTimestamp != nil || pod.DeletionTimestamp != nil ||
		!nodeStartupEnabled(pod) || !factMatchesPodAndNode(lease, pod, node) || !factIsFresh(lease, now) ||
		csiDeliveryState(pod, pod.Labels["controller-revision-hash"], revisions) != nodeStatusCurrent {
		return false
	}
	fact := lease.Annotations
	clients, ok := policy.Clients[pod.Labels["flavor"]]
	target := desiredClientIdentity(clients.Desired.Version, clients.Desired.ShaSuffix)
	if !ok || fact[nodeFactAnnotationPrefix+"activation-prepared"] != "true" ||
		fact[nodeFactAnnotationPrefix+"desired-client"] != target ||
		fact[nodeFactAnnotationPrefix+"loaded-client"] == target ||
		!activationClientPattern.MatchString(fact[nodeFactAnnotationPrefix+"loaded-client"]) {
		return false
	}
	// An unsupported resident A can still be drained and upgraded to approved
	// B. Requiring A's startup-ready observation here would strand withdrawn A.
	return !policy.MountAdmission.Enforce || activationImagesApproved(lease, pod.Labels["flavor"], policy)
}

func activationImagesApproved(lease *coordinationv1.Lease, flavor string, policy *compatibilityPolicy) bool {
	state := classifySecurityCompliance(lease, flavor, policy.Images)
	return state == nodeSecurityApproved || state == nodeSecurityNonCurrentApproved
}

func (d *Driver) advanceNodeActivation(
	ctx context.Context, node *corev1.Node, pod *corev1.Pod, lease *coordinationv1.Lease,
	state *nodeActivationState, policy *compatibilityPolicy, policyErr error, now time.Time,
) (*corev1.Node, error) {
	if state.Phase == activationWaiting {
		if policyErr == nil && policy != nil && pod != nil && lease != nil &&
			factMatchesHostRuntime(lease, pod, node) && factIsFresh(lease, now) {
			if lease.Annotations[nodeFactAnnotationPrefix+"loaded-client"] == state.Target &&
				startupObservationMatchesPolicy(lease, policy, now) &&
				activationClientSupported(policy, pod.Labels["flavor"], state.Target) &&
				(!policy.MountAdmission.Enforce || (factMatchesPodAndNode(lease, pod, node) &&
					activationImagesApproved(lease, pod.Labels["flavor"], policy))) {
				return d.finishNodeActivation(ctx, node, *state, activationSucceeded,
					"The target client became healthy before switching was necessary.", now)
			}
			boot := lease.Annotations[nodeFactAnnotationPrefix+"boot-id"]
			if boot != state.BootID && uuid.Parse(boot) != nil {
				return d.finishNodeActivation(ctx, node, *state, activationDeferred,
					"The node rebooted before switching; the old request was cancelled.", now)
			}
		}
		message := ""
		switch {
		case !now.Before(state.Deadline):
			message = "The pre-switch wait expired; activation is deferred. " + activationGuidanceURL
		case !node.Spec.Unschedulable || pod == nil || string(pod.UID) != state.PodUID:
			message = "The waiting activation was superseded by a scheduling or Pod change."
		case policyErr == nil && policy != nil &&
			desiredClientIdentity(policy.Clients[pod.Labels["flavor"]].Desired.Version,
				policy.Clients[pod.Labels["flavor"]].Desired.ShaSuffix) != state.Target:
			message = "The desired client changed before switching; activation is deferred."
		}
		if message != "" {
			return d.finishNodeActivation(ctx, node, *state, activationDeferred, message, now)
		}
		if now.Sub(state.LastNotice) >= time.Duration(state.WaitingMessageSeconds)*time.Second {
			next := *state
			next.LastNotice = now
			updated, err := d.patchNodeActivation(ctx, node, next, nil)
			if err == nil {
				klog.Infof("Node %s still waiting for existing Lustre mounts before activation; pause or finish the owning workloads. %s",
					node.Name, activationGuidanceURL)
			}
			return updated, err
		}
		return nil, nil
	}
	if state.Phase != activationSwitching && state.Phase != activationFailed {
		return nil, nil
	}
	if policyErr != nil {
		return nil, policyErr
	}
	if policy == nil || pod == nil || lease == nil ||
		!factMatchesHostRuntime(lease, pod, node) || !factIsFresh(lease, now) {
		return nil, nil
	}
	fact := lease.Annotations
	loaded := fact[nodeFactAnnotationPrefix+"loaded-client"]
	healthy := startupObservationMatchesPolicy(lease, policy, now) &&
		activationClientSupported(policy, pod.Labels["flavor"], loaded) &&
		(!policy.MountAdmission.Enforce || (factMatchesPodAndNode(lease, pod, node) &&
			activationImagesApproved(lease, pod.Labels["flavor"], policy)))
	if fact[nodeFactAnnotationPrefix+"boot-id"] != state.BootID {
		if healthy && uuid.Parse(fact[nodeFactAnnotationPrefix+"boot-id"]) != nil {
			return d.finishNodeActivation(ctx, node, *state, activationRecovered,
				"Activation was interrupted by reboot; a healthy supported runtime is established: "+loaded, now)
		}
		return nil, nil
	}
	if string(pod.UID) != state.PodUID {
		next := *state
		next.Phase = activationFailed
		next.Message = "Pod replacement interrupted switching. Keep this node cordoned; inspect runtime and recover before returning it to service. " + activationGuidanceURL
		if next.Phase == state.Phase && next.Message == state.Message {
			return nil, nil
		}
		return d.patchNodeActivation(ctx, node, next, nil)
	}
	var result clientActivationResult
	if fact[nodeFactAnnotationPrefix+"activation-result"] == "" {
		return nil, nil
	}
	if err := json.Unmarshal([]byte(fact[nodeFactAnnotationPrefix+"activation-result"]), &result); err != nil {
		return nil, fmt.Errorf("invalid activation result: %w", err)
	}
	if result.Request.ID != state.ID || result.Request.identity() != state.identity() ||
		result.CompletedAt.IsZero() || result.CompletedAt.After(now.Add(30*time.Second)) {
		return nil, nil
	}
	observed, err := time.Parse(time.RFC3339Nano, fact[nodeFactAnnotationPrefix+"startup-observed-at"])
	if healthy && err == nil && observed.After(result.CompletedAt) &&
		(loaded == result.Client || result.Outcome == activationFailed) && (loaded == state.Target || loaded == state.Source) {
		phase := activationRecovered
		if loaded == state.Target {
			phase = activationSucceeded
		}
		message := result.Message
		if result.Outcome == activationFailed {
			message = "The failed transaction is finished; fresh observations now prove a healthy supported runtime: " + loaded
		}
		return d.finishNodeActivation(ctx, node, *state, phase, message, now)
	}
	if result.Outcome == activationFailed && state.Phase != activationFailed {
		next := *state
		next.Phase = activationFailed
		next.Message = result.Message
		return d.patchNodeActivation(ctx, node, next, nil)
	}
	return nil, nil
}

func (d *Driver) finishNodeActivation(
	ctx context.Context, node *corev1.Node, state nodeActivationState, phase, message string, now time.Time,
) (*corev1.Node, error) {
	var unschedulable *bool
	if state.OwnsCordon {
		unschedulable = new(false)
		state.OwnsCordon = false
	}
	state.Phase = phase
	state.Message = message
	state.RetryAfter = now.Add(time.Duration(state.RetryDelaySeconds) * time.Second)
	return d.patchNodeActivation(ctx, node, state, unschedulable)
}

func (d *Driver) patchNodeActivation(
	ctx context.Context, node *corev1.Node, state nodeActivationState, unschedulable *bool,
) (*corev1.Node, error) {
	raw, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	patch := map[string]any{nodeMetadataKey: map[string]any{
		nodeUIDKey: node.UID, nodeResourceVersionKey: node.ResourceVersion,
		nodeAnnotationsKey: map[string]string{nodeActivationAnnotation: string(raw)},
	}}
	if unschedulable != nil {
		patch["spec"] = map[string]any{"unschedulable": *unschedulable}
	}
	payload, err := json.Marshal(patch)
	if err != nil {
		return nil, err
	}
	return d.kubeClient.CoreV1().Nodes().Patch(ctx, node.Name, types.MergePatchType, payload, metav1.PatchOptions{})
}
