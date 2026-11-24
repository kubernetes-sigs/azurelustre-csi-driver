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
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
)

type nodeActivation struct {
	mu       sync.RWMutex
	blocked  atomic.Bool
	dir      string
	identity string
}

func newNodeActivation(startup *nodeStartup) *nodeActivation {
	a := &nodeActivation{dir: startup.dir, identity: startup.identity}
	a.blocked.Store(true)
	return a
}

func (d *Driver) lockActivationMount() (func(), error) {
	a := d.nodeActivation
	if a == nil {
		return func() {}, nil
	}
	a.mu.RLock()
	if a.blocked.Load() {
		a.mu.RUnlock()
		return nil, status.Error(codes.Unavailable, "Lustre client activation is gating new mounts; cleanup remains available")
	}
	return a.mu.RUnlock, nil
}

func (d *Driver) startNodeActivation(ctx context.Context) func() {
	if d.nodeActivation == nil {
		return func() {}
	}
	worker, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for worker.Err() == nil {
			attempt, stop := context.WithTimeout(worker, 15*time.Second)
			err := d.reconcileLocalActivation(attempt)
			stop()
			if err != nil {
				klog.V(2).Infof("Node activation remains pending: %v", err)
			}
			if !waitForStartupPoll(worker, 2*time.Second) {
				return
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func (a *nodeActivation) prepared() bool {
	started, err := os.ReadFile(filepath.Join(a.dir, "loader-started"))
	if err != nil || !strings.HasPrefix(strings.TrimSpace(string(started)), a.identity+" ") {
		return false
	}
	prepared, err := os.ReadFile(filepath.Join(a.dir, activationPreparedFile))
	return err == nil && strings.TrimSpace(string(prepared)) == strings.TrimSpace(string(started))
}

func (d *Driver) reconcileLocalActivation(ctx context.Context) error {
	a := d.nodeActivation
	if d.kubeClient == nil {
		return errors.New("activation requires the node Kubernetes client")
	}
	node, err := d.kubeClient.CoreV1().Nodes().Get(ctx, d.NodeID, metav1.GetOptions{})
	if err != nil {
		return err
	}
	state, err := readNodeActivation(node)
	if err != nil {
		a.blocked.Store(true)
		return err
	}
	request, err := readActivationFile[nodeActivationState](a.dir, activationRequestFile)
	if err != nil {
		a.blocked.Store(true)
		return err
	}
	result, err := readActivationFile[clientActivationResult](a.dir, activationResultFile)
	if err != nil {
		a.blocked.Store(true)
		return err
	}
	inFlight := request != nil && request.BootID == strings.Fields(a.identity)[0] &&
		(result == nil || result.Request.ID != request.ID)
	if inFlight && (state == nil || state.ID != request.ID ||
		(state.Phase != activationSwitching && state.Phase != activationFailed)) {
		a.blocked.Store(true)
		return errors.New("unfinished loader request lost its switching state")
	}
	if state == nil || !state.holdingSlot() {
		intent, err := readActivationFile[nodeActivationState](a.dir, activationIntentFile)
		if err != nil {
			return err
		}
		// A missing/replaced API record is not proof that an issued unload has
		// finished. Keep the local gate closed until its completion is known.
		if intent != nil && (state == nil || state.ID != intent.ID) {
			result, err := readActivationFile[clientActivationResult](a.dir, activationResultFile)
			if err != nil || result == nil || result.Request.ID != intent.ID {
				a.blocked.Store(true)
				return errors.New("activation intent lost its API record before completion")
			}
		}
		if err := removeActivationFile(a.dir, activationIntentFile); err != nil {
			return err
		}
		if err := removeActivationFile(a.dir, activationRequestFile); err != nil {
			return err
		}
		a.blocked.Store(false)
		return nil
	}
	if state.identity() != a.identity {
		a.blocked.Store(true)
		return errors.New("activation belongs to another Pod, boot or desired client")
	}
	if state.Phase == activationWaiting {
		return d.tryBeginNodeActivation(ctx, node, *state)
	}
	a.blocked.Store(true)
	if state.Phase != activationSwitching && state.Phase != activationFailed {
		return errors.New("unknown activation phase")
	}
	intent, err := readActivationFile[nodeActivationState](a.dir, activationIntentFile)
	if err != nil || intent == nil || intent.ID != state.ID || intent.identity() != a.identity {
		return errors.New("switching activation has no matching local intent")
	}
	if request == nil || request.ID != state.ID {
		if state.Phase != activationSwitching {
			return errors.New("failed activation cannot start a new loader request")
		}
		if !a.mu.TryLock() {
			return nil
		}
		defer a.mu.Unlock()
		if err := d.checkActivationMounts(); err != nil {
			return err
		}
		if err := writeActivationFile(a.dir, activationRequestFile, state); err != nil {
			return err
		}
	}
	if result != nil && result.Request.ID == state.ID {
		return nil
	}
	return d.authorizeActivationLoad(ctx, node, *state)
}

func (d *Driver) tryBeginNodeActivation(ctx context.Context, node *corev1.Node, state nodeActivationState) error {
	a := d.nodeActivation
	a.blocked.Store(false)
	if !node.Spec.Unschedulable || !time.Now().Before(state.Deadline) || !a.prepared() {
		a.blocked.Store(false)
		return nil
	}
	if !a.mu.TryLock() {
		return nil
	}
	defer a.mu.Unlock()
	if err := d.checkActivationMounts(); err != nil {
		a.blocked.Store(false)
		return nil
	}
	policy, err := d.freshActivationPolicy(ctx)
	if err != nil {
		return err
	}
	projected, err := d.readMountAdmissionPolicy()
	if err != nil {
		return err
	}
	desired := policy.Clients[d.nodeFlavor].Desired
	if policy.fingerprint != state.PolicyFingerprint || projected.fingerprint != policy.fingerprint ||
		desiredClientIdentity(desired.Version, desired.ShaSuffix) != state.Target ||
		d.readNodeFactFile("/sys/module/lustre/version") != state.Source {
		return errors.New("activation source or policy changed before switching")
	}
	pod, err := d.kubeClient.CoreV1().Pods(d.podNamespace).Get(ctx, d.podName, metav1.GetOptions{})
	if err != nil || pod == nil || string(pod.UID) != state.PodUID || pod.DeletionTimestamp != nil {
		return errors.New("activation Pod identity is unavailable or changed")
	}
	if !time.Now().Before(state.Deadline) {
		return nil
	}
	a.blocked.Store(true)
	// Persist exclusion before the API transition, so a driver restart cannot
	// reopen mounting after Switching was committed but before request delivery.
	if err := writeActivationFile(a.dir, activationIntentFile, state); err != nil {
		return err
	}
	state.Phase = activationSwitching
	state.Message = "Mounts are quiescent; switching the client without forced module removal."
	if _, err := d.patchNodeActivation(ctx, node, state, nil); err != nil {
		// The response may be lost after a successful PATCH. Do not clear the
		// intent or reopen mounts until a fresh Node read resolves that case.
		return err
	}
	d.nodeStartup.ready.Store(nil)
	if err := d.nodeStartup.clearReady(); err != nil {
		return err
	}
	return writeActivationFile(a.dir, activationRequestFile, state)
}

func (d *Driver) checkActivationMounts() error {
	if d.mounter == nil || d.mounter.Interface == nil {
		return errors.New("activation mount inventory is unavailable")
	}
	mounts, err := d.mounter.List()
	if err != nil {
		return err
	}
	for _, mount := range mounts {
		if mount.Type == "lustre" {
			return fmt.Errorf("lustre mount still present at %s", mount.Path)
		}
	}
	return nil
}

func (d *Driver) authorizeActivationLoad(ctx context.Context, node *corev1.Node, state nodeActivationState) error {
	a := d.nodeActivation
	load, err := readActivationFile[clientActivationPermission](a.dir, activationLoadFile)
	if err != nil || load == nil {
		return err
	}
	if load.ID != state.ID || load.Identity != a.identity ||
		(load.Client != state.Source && load.Client != state.Target) {
		return errors.New("loader permission request does not match the activation")
	}
	current, err := readActivationFile[clientActivationPermission](a.dir, activationPermissionFile)
	if err != nil {
		return err
	}
	if current != nil && current.ID == load.ID && current.Client == load.Client &&
		time.Until(current.ExpiresAt) > 5*time.Second {
		return nil
	}
	pod, err := d.kubeClient.CoreV1().Pods(d.podNamespace).Get(ctx, d.podName, metav1.GetOptions{})
	if err != nil || pod == nil || string(pod.UID) != state.PodUID || pod.DeletionTimestamp != nil ||
		!node.Spec.Unschedulable || node.DeletionTimestamp != nil {
		return errors.New("activation identity or cordon changed")
	}
	policy, err := d.freshActivationPolicy(ctx)
	if err != nil {
		return err
	}
	projected, err := d.readMountAdmissionPolicy()
	if err != nil || projected.fingerprint != policy.fingerprint ||
		!activationClientSupported(policy, d.nodeFlavor, load.Client) {
		return errors.New("requested runtime is not currently approved by API and projected policy")
	}
	fact := d.collectNodeFact(node, pod)
	imageFacts := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
		nodeFactAnnotationPrefix + "driver-image-id": fact.driverImageID,
		nodeFactAnnotationPrefix + "loader-image-id": fact.loaderImageID,
	}}}
	if policy.MountAdmission.Enforce && !activationImagesApproved(imageFacts, d.nodeFlavor, policy) {
		return errors.New("activation images are no longer approved")
	}
	load.PolicyFingerprint = policy.fingerprint
	load.ExpiresAt = time.Now().Add(10 * time.Second)
	return writeActivationFile(a.dir, activationPermissionFile, load)
}

func (d *Driver) addNodeActivationFacts(annotations map[string]string) {
	a := d.nodeActivation
	if a == nil {
		return
	}
	annotations[nodeFactAnnotationPrefix+"activation-prepared"] = strconv.FormatBool(a.prepared())
	result, err := readActivationFile[clientActivationResult](a.dir, activationResultFile)
	if err == nil && result != nil && result.Request.identity() == a.identity {
		if raw, err := json.Marshal(result); err == nil {
			annotations[nodeFactAnnotationPrefix+"activation-result"] = string(raw)
		}
	}
}
