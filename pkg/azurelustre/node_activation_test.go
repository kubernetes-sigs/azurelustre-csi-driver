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
	"strings"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/pborman/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	mount "k8s.io/mount-utils"
)

func activationTestDriver(t *testing.T) (*Driver, *corev1.Node, *corev1.Pod, *coordinationv1.Lease, nodeActivationState) {
	t.Helper()
	client, nodes := activationBudgetTestClient(t, 1)
	node := nodes[0]
	original, pod, lease, _, _ := testNodeStatusObjects("driver")
	state := testActivationState()
	state.Phase = activationWaiting
	node.Status.NodeInfo.BootID = state.BootID
	node.Status.NodeInfo.KernelVersion = original.Status.NodeInfo.KernelVersion
	node.Spec.Unschedulable = true
	pod.UID = types.UID(state.PodUID)
	pod.Spec.Containers = []corev1.Container{{Name: "azurelustre", Env: []corev1.EnvVar{{
		Name: nodeStartupDirEnv, Value: "/run/azurelustre/startup",
	}}}}
	lease.Spec.HolderIdentity = new(state.PodUID)
	for name, value := range map[string]string{
		"node-uid": string(node.UID), "boot-id": state.BootID, "pod-uid": state.PodUID,
		"activation-prepared": "true", "loaded-client": state.Source, "desired-client": state.Target,
	} {
		lease.Annotations[nodeFactAnnotationPrefix+name] = value
	}
	raw := strings.NewReplacer("2.18.0", "2.16.0", "newer", "previous").Replace(testCompatibilityPolicy)
	policy, err := parseCompatibilityPolicy([]byte(raw))
	require.NoError(t, err)
	state.PolicyFingerprint = policy.fingerprint
	annotation, err := json.Marshal(state)
	require.NoError(t, err)
	node.Annotations[nodeActivationAnnotation] = string(annotation)
	require.NoError(t, client.Tracker().Update(corev1.SchemeGroupVersion.WithResource("nodes"), node, ""))
	_, err = client.CoreV1().Pods(pod.Namespace).Create(t.Context(), pod, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = client.CoreV1().ConfigMaps(pod.Namespace).Create(t.Context(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "policy"}, Data: map[string]string{compatibilityPolicyKey: raw},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	driver, _, _ := newNodeMountTestDriver(t)
	driver.NodeID = node.Name
	driver.kubeClient = client
	driver.podNamespace, driver.podName, driver.nodeFlavor = pod.Namespace, pod.Name, "jammy"
	driver.compatibilityPolicyConfigMap, driver.statusControllerElectionNamespace = "policy", "control"
	driver.mountAdmissionPolicyPath = "projected-policy"
	driver.mountAdmissionReadFile = func(string) ([]byte, error) { return []byte(raw), nil }
	driver.nodeFactReadFile = func(string) ([]byte, error) { return []byte(state.Source), nil }
	driver.nodeStartup = testNodeStartup(t)
	driver.nodeStartup.identity = state.identity()
	driver.nodeActivation = newNodeActivation(driver.nodeStartup)
	record := writeTestLoaderReady(t, driver.nodeStartup)
	require.NoError(t, writeActivationBytes(driver.nodeActivation.dir, activationPreparedFile, []byte(record)))
	return driver, node, pod, lease, state
}

func TestActivationPolicyBudget(t *testing.T) {
	for _, test := range []struct {
		value string
		nodes int
		want  int
	}{
		{"1", 50, 1},
		{"3", 50, 3},
		{"10%", 11, 2},
		{"100%", 11, 11},
		{"0", 10, 0},
		{"0%", 10, 0},
		{"101%", 10, 0},
		{"-1", 10, 0},
	} {
		t.Run(test.value, func(t *testing.T) {
			policy := clientActivationPolicy{MaxConcurrentNodes: new(intstr.Parse(test.value))}
			err := policy.normalize()
			if test.want == 0 {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			got, err := policy.budget(test.nodes)
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
	policy := clientActivationPolicy{WaitTimeoutSeconds: maxActivationSeconds + 1}
	require.Error(t, policy.normalize())
}

func TestActivationWaitTimeoutAndCordonOwnership(t *testing.T) {
	for _, owned := range []bool{false, true} {
		t.Run(map[bool]string{false: "external cordon", true: "owned cordon"}[owned], func(t *testing.T) {
			driver, node, pod, lease, state := activationTestDriver(t)
			state.OwnsCordon = owned
			state.Deadline = time.Now().Add(-time.Minute)
			updated, err := driver.advanceNodeActivation(t.Context(), node, pod, lease, &state, nil, errors.New("API offline"), time.Now())
			require.NoError(t, err)
			require.NotNil(t, updated)
			next, err := readNodeActivation(updated)
			require.NoError(t, err)
			assert.Equal(t, activationDeferred, next.Phase)
			assert.Equal(t, !owned, updated.Spec.Unschedulable)
			assert.False(t, next.OwnsCordon)
			assert.True(t, next.RetryAfter.After(time.Now().Add(59*time.Minute)))
		})
	}
	driver, node, pod, lease, state := activationTestDriver(t)
	state.Phase, state.Deadline = activationSwitching, time.Now().Add(-time.Hour)
	next, err := driver.advanceNodeActivation(t.Context(), node, pod, lease, &state, nil, errors.New("API offline"), time.Now())
	require.ErrorContains(t, err, "API offline")
	assert.Nil(t, next, "switching never uncordons on timeout")
}

func TestActivationCompletionNeedsPostResultHealth(t *testing.T) {
	for _, scenario := range []string{"old observation", "healthy B", "healthy A", "withdrawn A", "Pod replaced", "reboot", "missing boot evidence", "stale loader image", "failed then repaired"} {
		t.Run(scenario, func(t *testing.T) {
			driver, node, pod, lease, state := activationTestDriver(t)
			policy, err := driver.freshActivationPolicy(t.Context())
			require.NoError(t, err)
			state.Phase = activationSwitching
			completed := time.Now().Add(-time.Second)
			loaded, observed := state.Target, time.Now()
			outcome := activationSucceeded
			expected := activationSucceeded
			switch scenario {
			case "old observation":
				observed = completed.Add(-time.Second)
				expected = ""
			case "healthy A":
				loaded, expected = state.Source, activationRecovered
			case "withdrawn A":
				loaded, expected = state.Source, ""
				clients := policy.Clients["jammy"]
				clients.Compatible = nil
				policy.Clients["jammy"] = clients
			case "Pod replaced":
				pod.UID = types.UID(uuid.New())
				lease.Spec.HolderIdentity = new(string(pod.UID))
				lease.Annotations[nodeFactAnnotationPrefix+"pod-uid"] = string(pod.UID)
				expected = activationFailed
			case "reboot":
				node.Status.NodeInfo.BootID = uuid.New()
				lease.Annotations[nodeFactAnnotationPrefix+"boot-id"] = node.Status.NodeInfo.BootID
				expected = activationRecovered
			case "missing boot evidence":
				node.Status.NodeInfo.BootID = ""
				lease.Annotations[nodeFactAnnotationPrefix+"boot-id"] = ""
				expected = ""
			case "stale loader image":
				policy.MountAdmission.Enforce = true
				for _, images := range []map[string]compatibilityPolicyImage{policy.Images.Driver, policy.Images.Loader} {
					digest := "sha256:" + strings.Repeat("a", 64)
					images["jammy"] = compatibilityPolicyImage{DesiredDigest: digest, ApprovedDigests: []string{digest}}
				}
				lease.Annotations[nodeFactAnnotationPrefix+"loader-image-id"] = pod.Status.ContainerStatuses[0].ImageID
				expected = ""
			case "failed then repaired":
				outcome = activationFailed
			}
			for name, value := range map[string]string{
				"loaded-client": loaded, "startup-loaded-client": loaded,
				"startup-ready": "true", "startup-policy-fingerprint": policy.fingerprint,
				"startup-observed-at": observed.UTC().Format(time.RFC3339Nano),
			} {
				lease.Annotations[nodeFactAnnotationPrefix+name] = value
			}
			result := clientActivationResult{Request: state, Outcome: outcome, Client: loaded, CompletedAt: completed}
			if scenario == "failed then repaired" {
				result.Client = ""
			}
			raw, err := json.Marshal(result)
			require.NoError(t, err)
			lease.Annotations[nodeFactAnnotationPrefix+"activation-result"] = string(raw)
			updated, err := driver.advanceNodeActivation(t.Context(), node, pod, lease, &state, policy, nil, time.Now())
			require.NoError(t, err)
			if expected == "" {
				assert.Nil(t, updated)
				return
			}
			require.NotNil(t, updated)
			next, err := readNodeActivation(updated)
			require.NoError(t, err)
			assert.Equal(t, expected, next.Phase)
			assert.Equal(t, expected == activationFailed, updated.Spec.Unschedulable)
			if scenario == "failed then repaired" {
				assert.Contains(t, next.Message, "fresh observations now prove")
			}
		})
	}
}

func TestActivationWaitDoesNotRaceMountsOrTimeout(t *testing.T) {
	driver, node, pod, lease, state := activationTestDriver(t)
	driver.nodeActivation.blocked.Store(false)
	unlock, err := driver.lockActivationMount()
	require.NoError(t, err)
	require.NoError(t, driver.reconcileLocalActivation(t.Context()))
	request, err := readActivationFile[nodeActivationState](driver.nodeActivation.dir, activationRequestFile)
	require.NoError(t, err)
	assert.Nil(t, request, "in-flight publish excludes switching")
	unlock()
	// Any visible Lustre mount, including foreign or temporary mounts, blocks.
	driver.mounter.Interface = mount.NewFakeMounter([]mount.MountPoint{{Type: "lustre", Path: "/foreign"}})
	require.NoError(t, driver.reconcileLocalActivation(t.Context()))
	assert.False(t, driver.nodeActivation.blocked.Load())
	driver.mounter.Interface = mount.NewFakeMounter(nil)
	require.NoError(t, driver.reconcileLocalActivation(t.Context()))
	request, err = readActivationFile[nodeActivationState](driver.nodeActivation.dir, activationRequestFile)
	require.NoError(t, err)
	require.NotNil(t, request)
	assert.Equal(t, activationSwitching, request.Phase)
	_, err = driver.lockActivationMount()
	require.Error(t, err)
	// Controller timeout using its old Waiting snapshot must lose the CAS.
	state.Deadline = time.Now().Add(-time.Minute)
	_, err = driver.advanceNodeActivation(t.Context(), node, pod, lease, &state, nil, errors.New("offline"), time.Now())
	require.True(t, apierrors.IsConflict(err))
}

func TestActivationLostPatchResponseResumesWithoutOpeningGate(t *testing.T) {
	driver, node, _, _, state := activationTestDriver(t)
	client, ok := driver.kubeClient.(*fake.Clientset)
	require.True(t, ok)
	patchReactors := append([]clienttesting.Reactor(nil), client.ReactionChain...)
	client.PrependReactor("patch", "nodes", func(action clienttesting.Action) (bool, runtime.Object, error) {
		for _, reactor := range patchReactors {
			if reactor.Handles(action) {
				handled, object, err := reactor.React(action)
				if handled {
					require.NoError(t, err)
					require.NotNil(t, object)
					return true, nil, errors.New("lost PATCH response")
				}
			}
		}
		return true, nil, errors.New("missing CAS reactor")
	})
	require.ErrorContains(t, driver.reconcileLocalActivation(t.Context()), "lost PATCH")
	committed, err := client.CoreV1().Nodes().Get(t.Context(), node.Name, metav1.GetOptions{})
	require.NoError(t, err)
	committedState, err := readNodeActivation(committed)
	require.NoError(t, err)
	require.NotNil(t, committedState)
	assert.Equal(t, state.ID, committedState.ID)
	assert.Equal(t, activationSwitching, committedState.Phase)
	assert.True(t, driver.nodeActivation.blocked.Load())
	// Driver restart reconstructs exclusion from intent and the committed Node.
	driver.nodeActivation = newNodeActivation(driver.nodeStartup)
	require.NoError(t, driver.reconcileLocalActivation(t.Context()))
	request, err := readActivationFile[nodeActivationState](driver.nodeActivation.dir, activationRequestFile)
	require.NoError(t, err)
	require.NotNil(t, request)
	assert.Equal(t, activationSwitching, request.Phase)
	assert.True(t, driver.nodeActivation.blocked.Load())
}

func TestActivationRecordRemovalCannotReopenInflightRequest(t *testing.T) {
	driver, node, _, _, state := activationTestDriver(t)
	state.Phase = activationSwitching
	require.NoError(t, writeActivationFile(driver.nodeActivation.dir, activationIntentFile, state))
	require.NoError(t, writeActivationFile(driver.nodeActivation.dir, activationRequestFile, state))
	delete(node.Annotations, nodeActivationAnnotation)
	_, err := driver.kubeClient.CoreV1().Nodes().Update(t.Context(), node, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.ErrorContains(t, driver.reconcileLocalActivation(t.Context()), "unfinished loader request")
	assert.True(t, driver.nodeActivation.blocked.Load())
}

func TestActivationFreshPolicyRequiredForPermission(t *testing.T) {
	driver, node, _, _, state := activationTestDriver(t)
	state.Phase = activationSwitching
	load := clientActivationPermission{ID: state.ID, Identity: state.identity(), Client: state.Target}
	require.NoError(t, writeActivationFile(driver.nodeActivation.dir, activationLoadFile, load))
	require.NoError(t, driver.authorizeActivationLoad(t.Context(), node, state))
	permit, err := readActivationFile[clientActivationPermission](driver.nodeActivation.dir, activationPermissionFile)
	require.NoError(t, err)
	require.NotNil(t, permit)
	assert.Equal(t, state.PolicyFingerprint, permit.PolicyFingerprint)
	require.NoError(t, removeActivationFile(driver.nodeActivation.dir, activationPermissionFile))
	_, err = driver.loadCompatibilityPolicy(t.Context())
	require.NoError(t, err)
	client, ok := driver.kubeClient.(*fake.Clientset)
	require.True(t, ok)
	client.PrependReactor("get", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("API unavailable")
	})
	require.ErrorContains(t, driver.authorizeActivationLoad(t.Context(), node, state), "API unavailable")
	permit, err = readActivationFile[clientActivationPermission](driver.nodeActivation.dir, activationPermissionFile)
	require.NoError(t, err)
	assert.Nil(t, permit, "a cached policy cannot authorize disruption")
}

func TestActivationControllerGrantDeferAndRetry(t *testing.T) {
	driver, node, pod, lease, _ := activationTestDriver(t)
	delete(node.Annotations, nodeActivationAnnotation)
	node.Spec.Unschedulable = false
	_, err := driver.kubeClient.CoreV1().Nodes().Update(t.Context(), node, metav1.UpdateOptions{})
	require.NoError(t, err)
	daemonsets := []appsv1.DaemonSet{{}}
	facts := map[string]*coordinationv1.Lease{node.Name: lease}
	revisions := map[string]string{"node-ds": "desired-hash"}
	// A withdrawn source must not prevent activation to an approved target.
	lease.Annotations[nodeFactAnnotationPrefix+"loaded-client"] = "2.15.0_withdrawn"
	require.NoError(t, driver.reconcileNodeActivations(t.Context(), []corev1.Node{*node}, []corev1.Pod{*pod}, facts, revisions, daemonsets))
	current, err := driver.kubeClient.CoreV1().Nodes().Get(t.Context(), node.Name, metav1.GetOptions{})
	require.NoError(t, err)
	state, err := readNodeActivation(current)
	require.NoError(t, err)
	require.NotNil(t, state)
	assert.True(t, current.Spec.Unschedulable)
	assert.Equal(t, activationWaiting, state.Phase)
	state.Deadline = time.Now().Add(-time.Minute)
	current, err = driver.patchNodeActivation(t.Context(), current, *state, nil)
	require.NoError(t, err)
	require.NoError(t, driver.reconcileNodeActivations(t.Context(), []corev1.Node{*current}, []corev1.Pod{*pod}, facts, revisions, daemonsets))
	current, err = driver.kubeClient.CoreV1().Nodes().Get(t.Context(), node.Name, metav1.GetOptions{})
	require.NoError(t, err)
	next, err := readNodeActivation(current)
	require.NoError(t, err)
	assert.Equal(t, activationDeferred, next.Phase)
	assert.False(t, current.Spec.Unschedulable)
	budget, err := driver.getNodeActivationBudget(t.Context())
	require.NoError(t, err)
	reservations, err := readNodeActivationReservations(budget)
	require.NoError(t, err)
	assert.Empty(t, reservations)
	require.NoError(t, driver.reconcileNodeActivations(t.Context(), []corev1.Node{*current}, []corev1.Pod{*pod}, facts, revisions, daemonsets))
	after, err := driver.kubeClient.CoreV1().Nodes().Get(t.Context(), node.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, current.ResourceVersion, after.ResourceVersion, "retry delay prevents immediate re-cordon")
}

func TestActivationControllerRefusesLostLedger(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(map[bool]string{false: "reservation removed", true: "Lease removed"}[missing], func(t *testing.T) {
			driver, node, pod, lease, _ := activationTestDriver(t)
			if !missing {
				_, err := driver.getNodeActivationBudget(t.Context())
				require.NoError(t, err)
			}
			err := driver.reconcileNodeActivations(t.Context(), []corev1.Node{*node}, []corev1.Pod{*pod},
				map[string]*coordinationv1.Lease{node.Name: lease}, nil, []appsv1.DaemonSet{{}})
			require.Error(t, err)
			current, err := driver.kubeClient.CoreV1().Nodes().Get(t.Context(), node.Name, metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, node.ResourceVersion, current.ResourceVersion)
		})
	}
}

func TestActivationGatePreservesCleanupAndMountedRetries(t *testing.T) {
	driver, mounter, _ := newNodeMountTestDriver(t)
	driver.nodeActivation = newNodeActivation(testNodeStartup(t))
	target := t.TempDir()
	mounter.MountPoints = []mount.MountPoint{{Device: "127.0.0.1@tcp:/lustrefs", Path: target, Type: "lustre"}}
	request := &csi.NodePublishVolumeRequest{
		VolumeId: "volume#lustrefs#127.0.0.1##f#", TargetPath: target,
		VolumeContext: map[string]string{VolumeContextMGSIPAddress: "127.0.0.1"},
		VolumeCapability: &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
		},
	}
	// Hold exclusive activation serialization: neither cleanup nor mounted
	// retries may need that lock, even while the gate is closed.
	driver.nodeActivation.mu.Lock()
	defer driver.nodeActivation.mu.Unlock()
	_, err := driver.NodePublishVolume(t.Context(), request)
	require.NoError(t, err)
	_, err = driver.NodeUnpublishVolume(t.Context(), &csi.NodeUnpublishVolumeRequest{
		VolumeId: request.GetVolumeId(), TargetPath: target,
	})
	require.NoError(t, err)
	assert.Empty(t, mounter.MountPoints)
}
