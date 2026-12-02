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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

const (
	testCompatibilityPolicy = `apiVersion: azurelustre.csi.azure.com/v1alpha1
kind: AzureLustreCompatibilityPolicy
clientSetRevision: 7
cacheTTLSeconds: 3600
mountAdmission:
  enforce: false
images:
  driver:
    jammy:
      desiredDigest: ""
      approvedDigests: []
  loader:
    jammy:
      desiredDigest: ""
      approvedDigests: []
clients:
  jammy:
    desired:
      version: "2.17.0"
      shaSuffix: "current"
    compatible:
      - version: "2.17.0"
        shaSuffix: "current"
      - version: "2.18.0"
        shaSuffix: "newer"
bootstrap:
  enabled: false
  expiresAt: ""
  csiImage:
    repository: example.invalid/azurelustre
    tag: test
    digest: ""
`
)

func TestStatusControllerRunRequiresClients(t *testing.T) {
	driver := &Driver{
		CSIDriver: CSIDriver{Name: DefaultDriverName, Version: driverVersion},
		podRole:   statusControllerPod,
	}
	err := driver.Run(t.Context(), "")
	require.ErrorContains(t, err, "node status controller requires Kubernetes clients")
}

func TestNodeStatusRequiresCleanupStartupReadiness(t *testing.T) {
	for _, test := range []struct {
		name               string
		fact               string
		driverReady        bool
		loaderReady        bool
		loaderStopped      bool
		invalidObservation string
		allowed            bool
	}{
		{name: "missing startup fact"},
		{name: "packages still installing", fact: "false"},
		{name: "driver not ready", fact: "true", loaderReady: true},
		{name: "loader not ready", fact: "true", driverReady: true, allowed: true},
		{name: "loader stopped", fact: "true", driverReady: true, loaderStopped: true, allowed: true},
		{name: "runtime ready", fact: "true", driverReady: true, loaderReady: true, allowed: true},
		{name: "missing observation", fact: "true", driverReady: true, invalidObservation: "missing"},
		{name: "expired observation", fact: "true", driverReady: true, invalidObservation: "expired"},
		{name: "future observation", fact: "true", driverReady: true, invalidObservation: "future"},
		{name: "changed policy", fact: "true", driverReady: true, invalidObservation: "policy"},
		{name: "changed module", fact: "true", driverReady: true, invalidObservation: "module"},
		{name: "unsupported module", fact: "true", driverReady: true, invalidObservation: "unsupported"},
	} {
		t.Run(test.name, func(t *testing.T) {
			node, pod, lease, _, _ := testNodeStatusObjects("test")
			pod.Spec.Containers = []corev1.Container{{Name: "azurelustre", Env: []corev1.EnvVar{{
				Name: nodeStartupDirEnv, Value: "/run/azurelustre/startup",
			}}}}
			for _, states := range [][]corev1.ContainerStatus{pod.Status.ContainerStatuses, pod.Status.InitContainerStatuses} {
				states[0].State.Running = &corev1.ContainerStateRunning{}
			}
			pod.Status.ContainerStatuses[0].Ready = test.driverReady
			pod.Status.InitContainerStatuses[0].Ready = test.loaderReady
			if test.loaderStopped {
				pod.Status.InitContainerStatuses[0].State.Running = nil
				pod.Status.InitContainerStatuses[0].State.Waiting = &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}
			}
			lease.Annotations[nodeFactAnnotationPrefix+"startup-ready"] = test.fact
			policy, err := parseCompatibilityPolicy([]byte(testCompatibilityPolicy))
			require.NoError(t, err)
			lease.Annotations[nodeFactAnnotationPrefix+"startup-observed-at"] = time.Now().UTC().Format(time.RFC3339Nano)
			lease.Annotations[nodeFactAnnotationPrefix+"startup-loaded-client"] = lease.Annotations[nodeFactAnnotationPrefix+"loaded-client"]
			lease.Annotations[nodeFactAnnotationPrefix+"startup-policy-fingerprint"] = policy.fingerprint
			switch test.invalidObservation {
			case "missing":
				delete(lease.Annotations, nodeFactAnnotationPrefix+"startup-observed-at")
			case "expired":
				lease.Annotations[nodeFactAnnotationPrefix+"startup-observed-at"] = time.Now().Add(-nodeStartupMaxAge - time.Second).Format(time.RFC3339Nano)
			case "future":
				lease.Annotations[nodeFactAnnotationPrefix+"startup-observed-at"] = time.Now().Add(time.Minute).Format(time.RFC3339Nano)
			case "policy":
				lease.Annotations[nodeFactAnnotationPrefix+"startup-policy-fingerprint"] = "previous-policy"
			case "module":
				lease.Annotations[nodeFactAnnotationPrefix+"startup-loaded-client"] = "previous-module"
			case "unsupported":
				lease.Annotations[nodeFactAnnotationPrefix+"loaded-client"] = "2.16.0_unsupported"
				lease.Annotations[nodeFactAnnotationPrefix+"startup-loaded-client"] = "2.16.0_unsupported"
			}
			driver := &Driver{}
			result := driver.computeNodeStatus(node, pod, lease, policy, nil, map[string]string{"node-ds": "desired-hash"})
			assert.Equal(t, "Current", result.reporterFreshness)
			assert.Equal(t, "Current", result.csiDelivery)
			if test.invalidObservation == "unsupported" {
				assert.Equal(t, "UnsafeResidentMismatch", result.clientCompatibility)
			} else {
				assert.Equal(t, "Exact", result.clientCompatibility)
			}
			assert.Equal(t, test.fact, result.observed[nodeFactAnnotationPrefix+"startup-ready"])
			assert.Equal(t, string(pod.UID), result.activation["podUID"])
			if test.allowed {
				assert.Equal(t, mountAdmissionAllowed, result.mountAdmission)
			} else {
				assert.Equal(t, mountAdmissionDenied, result.mountAdmission)
				assert.Equal(t, "RuntimeNotReady", result.reason)
			}
		})
	}
}

func TestNodeStatusStartupDenialPreservesEvidenceValidity(t *testing.T) {
	for _, test := range []struct {
		name      string
		freshness string
		reason    string
	}{
		{name: "stale heartbeat", freshness: "Stale", reason: "RuntimeNotReady"},
		{name: "previous pod", freshness: "Stale", reason: "RuntimeNotReady"},
		{name: "missing lease", freshness: "Missing", reason: "RuntimeNotReady"},
		{name: "missing policy", freshness: "Current", reason: "RuntimeNotReady"},
		{name: "quiesced", freshness: "Current", reason: "AdministrativeQuiescence"},
	} {
		t.Run(test.name, func(t *testing.T) {
			node, pod, lease, daemonset, _ := testNodeStatusObjects("kube-system")
			pod.Spec.Containers = []corev1.Container{{Name: "azurelustre", Env: []corev1.EnvVar{{
				Name: nodeStartupDirEnv, Value: "/run/azurelustre/startup",
			}}}}
			lease.Annotations[nodeFactAnnotationPrefix+"startup-ready"] = "false"
			policy, err := parseCompatibilityPolicy([]byte(testCompatibilityPolicy))
			require.NoError(t, err)
			switch test.name {
			case "stale heartbeat":
				lease.Spec.RenewTime = &metav1.MicroTime{Time: time.Now().Add(-2 * time.Minute)}
			case "previous pod":
				lease.Annotations[nodeFactAnnotationPrefix+"pod-uid"] = "previous-pod"
			case "missing lease":
				lease = nil
			case "missing policy":
				policy = nil
			case "quiesced":
				node.Annotations = map[string]string{mountAdmissionAnnotation: "denied"}
			}
			driver := &Driver{}
			result := driver.computeNodeStatus(node, pod, lease, policy, nil,
				map[string]string{daemonset.Name: "desired-hash"})
			assert.Equal(t, mountAdmissionDenied, result.mountAdmission)
			assert.Equal(t, test.reason, result.reason)
			assert.Equal(t, test.freshness, result.reporterFreshness)
			if lease == nil {
				assert.Empty(t, result.observed)
			} else {
				assert.Equal(t, lease.Annotations[nodeFactAnnotationPrefix+"loaded-client"],
					result.observed[nodeFactAnnotationPrefix+"loaded-client"])
				assert.NotEmpty(t, result.observed["factRenewTime"])
			}
			if test.freshness != "Current" {
				assert.Empty(t, result.activation)
				assert.Equal(t, nodeClientUnknown, result.clientCompatibility)
			} else {
				assert.Equal(t, string(pod.UID), result.activation["podUID"])
			}
		})
	}
}

func TestNodeStatusHostRuntimePreservesImageIdentityChecks(t *testing.T) {
	for _, enforce := range []bool{false, true} {
		for _, scenario := range []string{"current loader", "missing loader", "restarted loader"} {
			t.Run(fmt.Sprintf("%s/enforce=%t", scenario, enforce), func(t *testing.T) {
				node, pod, lease, _, _ := testNodeStatusObjects("test")
				pod.Spec.Containers = []corev1.Container{{Name: "azurelustre", Env: []corev1.EnvVar{{
					Name: nodeStartupDirEnv, Value: "/run/azurelustre/startup",
				}}}}
				pod.Status.ContainerStatuses[0].Ready = true
				pod.Status.ContainerStatuses[0].State.Running = &corev1.ContainerStateRunning{}
				policy, err := parseCompatibilityPolicy([]byte(testCompatibilityPolicy))
				require.NoError(t, err)
				policy.MountAdmission.Enforce = enforce
				driverDigest := "sha256:" + strings.Repeat("a", 64)
				loaderDigest := "sha256:" + strings.Repeat("b", 64)
				policy.Images.Driver["jammy"] = compatibilityPolicyImage{DesiredDigest: driverDigest, ApprovedDigests: []string{driverDigest}}
				policy.Images.Loader["jammy"] = compatibilityPolicyImage{DesiredDigest: loaderDigest, ApprovedDigests: []string{loaderDigest}}
				raw, err := json.Marshal(policy)
				require.NoError(t, err)
				policy, err = parseCompatibilityPolicy(raw)
				require.NoError(t, err)
				lease.Annotations[nodeFactAnnotationPrefix+"startup-ready"] = "true"
				lease.Annotations[nodeFactAnnotationPrefix+"startup-observed-at"] = time.Now().UTC().Format(time.RFC3339Nano)
				lease.Annotations[nodeFactAnnotationPrefix+"startup-loaded-client"] = lease.Annotations[nodeFactAnnotationPrefix+"loaded-client"]
				lease.Annotations[nodeFactAnnotationPrefix+"startup-policy-fingerprint"] = policy.fingerprint
				switch scenario {
				case "missing loader":
					pod.Status.InitContainerStatuses[0].ContainerID = ""
				case "restarted loader":
					pod.Status.InitContainerStatuses[0].ContainerID = "containerd://loader-1"
					pod.Status.InitContainerStatuses[0].RestartCount++
				}
				result := (&Driver{}).computeNodeStatus(node, pod, lease, policy, nil, map[string]string{"node-ds": "desired-hash"})
				if scenario == "current loader" {
					assert.Equal(t, mountAdmissionAllowed, result.mountAdmission)
					assert.Equal(t, "Approved", result.securityCompliance)
				} else {
					assert.False(t, factMatchesPodAndNode(lease, pod, node), "image admission must still reject missing/stale loader identity")
					assert.Equal(t, nodeStatusUnknown, result.securityCompliance, "old image evidence must not be reported as current approval")
					if enforce {
						assert.Equal(t, mountAdmissionDenied, result.mountAdmission)
					} else {
						assert.Equal(t, mountAdmissionAllowed, result.mountAdmission)
						assert.Equal(t, "Current", result.reporterFreshness)
						assert.Equal(t, "Exact", result.clientCompatibility)
					}
				}
			})
		}
	}
}

func TestLoadCompatibilityPolicyCachesTemporaryReadFailure(t *testing.T) {
	namespace := "kube-system"
	name := "compatibility-policy"
	client := fake.NewSimpleClientset(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Data:       map[string]string{compatibilityPolicyKey: testCompatibilityPolicy},
	})
	driver := &Driver{
		kubeClient:                   client,
		podNamespace:                 namespace,
		compatibilityPolicyConfigMap: name,
	}

	policy, err := driver.loadCompatibilityPolicy(t.Context())
	if err != nil {
		t.Fatalf("loadCompatibilityPolicy() error = %v", err)
	}
	if policy.ClientSetRevision != 7 {
		t.Fatalf("client set revision = %d, want 7", policy.ClientSetRevision)
	}
	client.PrependReactor("get", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("temporary transport failure")
	})
	if _, err := driver.loadCompatibilityPolicy(t.Context()); err != nil {
		t.Fatalf("cached loadCompatibilityPolicy() error = %v", err)
	}

	driver.compatibilityPolicyMu.Lock()
	driver.cachedCompatibilityPolicyAt = time.Now().Add(-2 * time.Hour)
	driver.compatibilityPolicyMu.Unlock()
	if _, err := driver.loadCompatibilityPolicy(t.Context()); err == nil {
		t.Fatal("expired compatibility policy cache unexpectedly succeeded")
	}
}

func TestLoadCompatibilityPolicyDoesNotCacheDeletion(t *testing.T) {
	namespace := "kube-system"
	client := fake.NewSimpleClientset(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "policy", Namespace: namespace},
		Data:       map[string]string{compatibilityPolicyKey: testCompatibilityPolicy},
	})
	driver := &Driver{kubeClient: client, podNamespace: namespace, compatibilityPolicyConfigMap: "policy"}
	if _, err := driver.loadCompatibilityPolicy(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := client.CoreV1().ConfigMaps(namespace).Delete(t.Context(), "policy", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := driver.loadCompatibilityPolicy(t.Context()); err == nil {
		t.Fatal("deleted policy was accepted from cache")
	}
	client.PrependReactor("get", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("temporary transport failure after deletion")
	})
	if _, err := driver.loadCompatibilityPolicy(t.Context()); err == nil {
		t.Fatal("deleted policy was resurrected after a transport failure")
	}
}

func TestLoadCompatibilityPolicyInvalidatesBadReplacement(t *testing.T) {
	for _, test := range []struct {
		name string
		data map[string]string
	}{
		{name: "missing key", data: map[string]string{}},
		{name: "malformed YAML", data: map[string]string{compatibilityPolicyKey: "clients: ["}},
		{name: "invalid policy", data: map[string]string{compatibilityPolicyKey: strings.Replace(
			testCompatibilityPolicy, "clientSetRevision: 7", "clientSetRevision: 0", 1)}},
	} {
		t.Run(test.name, func(t *testing.T) {
			configMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "policy", Namespace: "driver"},
				Data:       map[string]string{compatibilityPolicyKey: testCompatibilityPolicy},
			}
			client := fake.NewSimpleClientset(configMap)
			driver := &Driver{kubeClient: client, podNamespace: "driver", compatibilityPolicyConfigMap: "policy"}
			original, err := driver.loadCompatibilityPolicy(t.Context())
			require.NoError(t, err)

			configMap.Data = test.data
			_, err = client.CoreV1().ConfigMaps("driver").Update(t.Context(), configMap, metav1.UpdateOptions{})
			require.NoError(t, err)
			policy, err := driver.loadCompatibilityPolicy(t.Context())
			require.Error(t, err)
			require.Nil(t, policy)

			readFailure := true
			client.PrependReactor("get", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
				if readFailure {
					return true, nil, errors.New("temporary transport failure after invalid replacement")
				}
				return false, nil, nil
			})
			policy, err = driver.loadCompatibilityPolicy(t.Context())
			require.Error(t, err, "an observed invalid replacement must revoke the old cached policy")
			require.Nil(t, policy)

			readFailure = false
			configMap.Data = map[string]string{compatibilityPolicyKey: strings.Replace(
				testCompatibilityPolicy, "clientSetRevision: 7", "clientSetRevision: 8", 1)}
			_, err = client.CoreV1().ConfigMaps("driver").Update(t.Context(), configMap, metav1.UpdateOptions{})
			require.NoError(t, err)
			policy, err = driver.loadCompatibilityPolicy(t.Context())
			require.NoError(t, err)
			require.Equal(t, int64(8), policy.ClientSetRevision)
			require.NotEqual(t, original.fingerprint, policy.fingerprint)
		})
	}
}

func TestDesiredDaemonSetRevisionsRequiresMatchingObservedTemplate(t *testing.T) {
	_, _, _, daemonset, revision := testNodeStatusObjects("kube-system") //nolint:dogsled // This policy test needs only the workload objects from the shared node fixture.
	revisions := []appsv1.ControllerRevision{*revision}
	if got := desiredDaemonSetRevisions([]appsv1.DaemonSet{*daemonset}, revisions)[daemonset.Name]; got != "desired-hash" {
		t.Fatalf("matching template revision = %q", got)
	}
	daemonset.Generation = 2
	daemonset.Status.ObservedGeneration = 1
	if got := desiredDaemonSetRevisions([]appsv1.DaemonSet{*daemonset}, revisions)[daemonset.Name]; got != "" {
		t.Fatalf("unobserved generation was classified as %q", got)
	}
	daemonset.Status.ObservedGeneration = 2
	daemonset.Spec.Template.Annotations = map[string]string{"staged": "new"}
	if got := desiredDaemonSetRevisions([]appsv1.DaemonSet{*daemonset}, revisions)[daemonset.Name]; got != "" {
		t.Fatalf("old history was treated as the new desired revision: %q", got)
	}
	daemonset.Spec.Template.Annotations = nil
	revisions = append(revisions, *revision.DeepCopy())
	revisions[1].Name += "-duplicate"
	if got := desiredDaemonSetRevisions([]appsv1.DaemonSet{*daemonset}, revisions)[daemonset.Name]; got != "" {
		t.Fatalf("ambiguous histories were accepted: %q", got)
	}
}

func TestLoadCompatibilityPolicyRejectsUnknownSchema(t *testing.T) {
	namespace := "kube-system"
	client := fake.NewSimpleClientset(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "policy", Namespace: namespace},
		Data: map[string]string{
			compatibilityPolicyKey: strings.Replace(
				testCompatibilityPolicy,
				"kind: AzureLustreCompatibilityPolicy",
				"kind: AzureLustreCompatibilityPolicy\nunexpected: true",
				1),
		},
	})
	driver := &Driver{
		kubeClient:                   client,
		podNamespace:                 namespace,
		compatibilityPolicyConfigMap: "policy",
	}
	if _, err := driver.loadCompatibilityPolicy(t.Context()); err == nil {
		t.Fatal("policy containing an unknown field unexpectedly succeeded")
	}
}

func TestParseCompatibilityPolicyAcceptsActivationSettings(t *testing.T) {
	raw := testCompatibilityPolicy + `activation:
  maxConcurrentNodes: 1
  waitTimeoutSeconds: 1800
  retryDelaySeconds: 3600
  waitingMessageSeconds: 300
`
	_, err := parseCompatibilityPolicy([]byte(raw))
	require.NoError(t, err, "successor policy must not block foundation pods during a rolling upgrade")
}

func TestParseCompatibilityPolicyRequiresApprovedDesiredDigestsWhenEnforced(t *testing.T) {
	raw := strings.Replace(testCompatibilityPolicy, "enforce: false", "enforce: true", 1)
	if _, err := parseCompatibilityPolicy([]byte(raw)); err == nil {
		t.Fatal("enforced policy with empty image digests unexpectedly succeeded")
	}
}

func TestParseCompatibilityPolicyRequiresBootstrapDigest(t *testing.T) {
	raw := strings.Replace(testCompatibilityPolicy, "enabled: false", "enabled: true", 1)
	raw = strings.Replace(raw, `expiresAt: ""`,
		`expiresAt: "`+time.Now().Add(time.Hour).UTC().Format(time.RFC3339)+`"`, 1)
	if _, err := parseCompatibilityPolicy([]byte(raw)); err == nil {
		t.Fatal("enabled bootstrap policy without an immutable image digest unexpectedly succeeded")
	}

	raw = strings.Replace(raw, `digest: ""`, `digest: "sha256:`+strings.Repeat("a", 64)+`"`, 1)
	if _, err := parseCompatibilityPolicy([]byte(raw)); err != nil {
		t.Fatalf("enabled bootstrap policy with an immutable image digest failed: %v", err)
	}
}

func TestComputeNodeStatusClassifiesCompatibleSkew(t *testing.T) {
	namespace := "kube-system"
	node, pod, lease, daemonset, revision := testNodeStatusObjects(namespace)
	driver := &Driver{kubeClient: fake.NewSimpleClientset(daemonset, revision)}
	desiredRevisions := map[string]string{daemonset.Name: "desired-hash"}
	policy := &compatibilityPolicy{
		ClientSetRevision: 7,
		MountAdmission:    compatibilityPolicyAdmission{Enforce: true},
		Images: compatibilityPolicyImages{
			Driver: map[string]compatibilityPolicyImage{
				"jammy": {
					DesiredDigest:   "sha256:" + strings.Repeat("a", 64),
					ApprovedDigests: []string{"sha256:" + strings.Repeat("a", 64)},
				},
			},
			Loader: map[string]compatibilityPolicyImage{
				"jammy": {
					DesiredDigest:   "sha256:" + strings.Repeat("b", 64),
					ApprovedDigests: []string{"sha256:" + strings.Repeat("b", 64)},
				},
			},
		},
		Clients: map[string]compatibilityPolicyOS{
			"jammy": {
				Desired: clientIdentity{Version: "2.17.0", ShaSuffix: "current"},
				Compatible: []clientIdentity{
					{Version: "2.17.0", ShaSuffix: "current"},
					{Version: "2.18.0", ShaSuffix: "newer"},
				},
			},
		},
	}

	status := driver.computeNodeStatus(node, pod, lease, policy, nil, desiredRevisions)
	if status.clientCompatibility != "Exact" || status.csiDelivery != "Current" {
		t.Fatalf("exact status = client %q, CSI %q", status.clientCompatibility, status.csiDelivery)
	}
	if status.mountAdmission != "Allowed" || status.securityCompliance != "Approved" {
		t.Fatalf("status admission = %q with security %q, want approved", status.mountAdmission, status.securityCompliance)
	}

	node.Annotations = map[string]string{mountAdmissionAnnotation: "denied"}
	status = driver.computeNodeStatus(node, pod, lease, policy, nil, desiredRevisions)
	if status.mountAdmission != "Denied" || status.reason != "AdministrativeQuiescence" {
		t.Fatalf("quiesced status = admission %q, reason %q", status.mountAdmission, status.reason)
	}
	if status.clientCompatibility != "Exact" || status.reporterFreshness != "Current" || status.securityCompliance != "Approved" {
		t.Fatalf("quiescence hid the health evidence: %+v", status)
	}
	node.Annotations = nil

	lease.Annotations[nodeFactAnnotationPrefix+"loader-image-id"] = "docker-pullable://loader@sha256:" + strings.Repeat("c", 64)
	pod.Status.InitContainerStatuses[0].ImageID = "docker-pullable://loader@sha256:" + strings.Repeat("c", 64)
	status = driver.computeNodeStatus(node, pod, lease, policy, nil, desiredRevisions)
	if status.securityCompliance != "Withdrawn" || status.mountAdmission != "Denied" {
		t.Fatalf("withdrawn status = security %q, admission %q", status.securityCompliance, status.mountAdmission)
	}
	lease.Annotations[nodeFactAnnotationPrefix+"loader-image-id"] = "docker-pullable://loader@sha256:" + strings.Repeat("b", 64)
	pod.Status.InitContainerStatuses[0].ImageID = "docker-pullable://loader@sha256:" + strings.Repeat("b", 64)

	lease.Annotations[nodeFactAnnotationPrefix+"loaded-client"] = "2.18.0_newer"
	status = driver.computeNodeStatus(node, pod, lease, policy, nil, desiredRevisions)
	if status.clientCompatibility != "CompatibleNonCurrent" {
		t.Fatalf("reverse compatible skew = %q, want CompatibleNonCurrent", status.clientCompatibility)
	}

	lease.Spec.RenewTime = &metav1.MicroTime{Time: time.Now().Add(-2 * time.Minute)}
	status = driver.computeNodeStatus(node, pod, lease, policy, nil, desiredRevisions)
	if status.reporterFreshness != "Stale" || status.clientCompatibility != "ClientUnknown" {
		t.Fatalf("stale status = reporter %q, client %q", status.reporterFreshness, status.clientCompatibility)
	}
}

func TestComputeNodeStatusRejectsInvalidReporterLeases(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*coordinationv1.Lease)
	}{
		{"missing renewal", func(lease *coordinationv1.Lease) { lease.Spec.RenewTime = nil }},
		{"missing duration", func(lease *coordinationv1.Lease) { lease.Spec.LeaseDurationSeconds = nil }},
		{"zero duration", func(lease *coordinationv1.Lease) { *lease.Spec.LeaseDurationSeconds = 0 }},
		{"excessive duration", func(lease *coordinationv1.Lease) { *lease.Spec.LeaseDurationSeconds = nodeFactLeaseDuration + 1 }},
		{"future renewal", func(lease *coordinationv1.Lease) {
			lease.Spec.RenewTime = &metav1.MicroTime{Time: time.Now().Add(time.Hour)}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			node, pod, lease, daemonset, _ := testNodeStatusObjects("driver")
			policy, err := parseCompatibilityPolicy([]byte(testEnforcedCompatibilityPolicy))
			require.NoError(t, err)
			test.change(lease)
			result := (&Driver{}).computeNodeStatus(node, pod, lease, policy, nil,
				map[string]string{daemonset.Name: "desired-hash"})
			assert.Equal(t, "Stale", result.reporterFreshness)
			assert.Equal(t, "ClientUnknown", result.clientCompatibility)
			assert.Equal(t, "Denied", result.mountAdmission, "invalid heartbeat metadata cannot authorize new mounts")
		})
	}
}

func TestComputeNodeStatusRejectsMalformedImageDigests(t *testing.T) {
	for _, role := range []string{"driver", "loader"} {
		t.Run(role, func(t *testing.T) {
			node, pod, lease, daemonset, _ := testNodeStatusObjects("driver")
			policy, err := parseCompatibilityPolicy([]byte(testEnforcedCompatibilityPolicy))
			require.NoError(t, err)
			image := "docker-pullable://image@sha256:" + strings.Repeat("g", 64)
			lease.Annotations[nodeFactAnnotationPrefix+role+"-image-id"] = image
			if role == "driver" {
				pod.Status.ContainerStatuses[0].ImageID = image
			} else {
				pod.Status.InitContainerStatuses[0].ImageID = image
			}
			result := (&Driver{}).computeNodeStatus(node, pod, lease, policy, nil,
				map[string]string{daemonset.Name: "desired-hash"})
			assert.Equal(t, "Current", result.reporterFreshness)
			assert.Equal(t, "Unknown", result.securityCompliance)
			assert.Equal(t, "Denied", result.mountAdmission, "matching identities do not make a malformed digest trustworthy")
		})
	}
}

func TestComputeNodeStatusAllowsFiniteLegacyBootstrap(t *testing.T) {
	namespace := "kube-system"
	node, pod, _, daemonset, revision := testNodeStatusObjects(namespace)
	pod.Spec.Containers = []corev1.Container{{
		Name:  "azurelustre",
		Image: "example.invalid/azurelustre:legacy",
	}}
	driver := &Driver{kubeClient: fake.NewSimpleClientset(daemonset, revision)}
	desiredRevisions := map[string]string{daemonset.Name: "desired-hash"}
	policy := &compatibilityPolicy{
		MountAdmission: compatibilityPolicyAdmission{Enforce: true},
		Bootstrap: compatibilityPolicyBootstrap{
			Enabled:   true,
			ExpiresAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			CSIImage: compatibilityPolicyCSIImage{
				Repository: "example.invalid/azurelustre",
				Tag:        "legacy",
				Digest:     "sha256:" + strings.Repeat("a", 64),
			},
		},
	}

	status := driver.computeNodeStatus(node, pod, nil, policy, nil, desiredRevisions)
	if status.clientCompatibility != "LegacyBootstrapCompatible" || status.mountAdmission != "Allowed" {
		t.Fatalf("bootstrap status = client %q, admission %q", status.clientCompatibility, status.mountAdmission)
	}

	for _, image := range []string{"example.invalid/azurelustre:other", ""} {
		unapproved := pod.DeepCopy()
		if image == "" {
			unapproved.Spec.Containers = nil
		} else {
			unapproved.Spec.Containers[0].Image = image
		}
		status = driver.computeNodeStatus(node, unapproved, nil, policy, nil, desiredRevisions)
		assert.Equal(t, "Denied", status.mountAdmission, "bootstrap requires the allowlisted driver image, not just its digest")
		assert.Equal(t, "ClientUnknown", status.clientCompatibility)
	}

	policy.Bootstrap.ExpiresAt = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	status = driver.computeNodeStatus(node, pod, nil, policy, nil, desiredRevisions)
	if status.clientCompatibility != "ClientUnknown" || status.mountAdmission != "Denied" {
		t.Fatalf("expired bootstrap status = client %q, admission %q", status.clientCompatibility, status.mountAdmission)
	}
}

func TestReconcileNodeStatusesWritesStatusResource(t *testing.T) {
	namespace := "kube-system"
	node, pod, lease, daemonset, revision := testNodeStatusObjects(namespace)
	legacyFact := lease.DeepCopy()
	legacyFact.Namespace = namespace
	legacyFact.Spec.RenewTime = &metav1.MicroTime{Time: lease.Spec.RenewTime.Add(time.Second)}
	legacyFact.Annotations[nodeFactAnnotationPrefix+"loaded-client"] = "2.16.0_unsupported"
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "policy", Namespace: namespace},
		Data:       map[string]string{compatibilityPolicyKey: testCompatibilityPolicy},
	}
	driver := &Driver{
		kubeClient: fake.NewSimpleClientset(node, pod, lease, legacyFact, daemonset, revision, configMap),
		dynamicClient: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
			runtime.NewScheme(),
			map[schema.GroupVersionResource]string{nodeStatusGVR: "AzureLustreNodeStatusList"},
		),
		podNamespace:                 namespace,
		nodeFactNamespace:            testNodeFactNamespace,
		compatibilityPolicyConfigMap: "policy",
	}

	if err := driver.reconcileNodeStatuses(t.Context()); err != nil {
		t.Fatalf("reconcileNodeStatuses() error = %v", err)
	}
	object, err := driver.dynamicClient.Resource(nodeStatusGVR).Namespace(namespace).Get(
		t.Context(), node.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get reconciled status: %v", err)
	}
	clientState, _, err := unstructured.NestedString(object.Object, "status", "clientCompatibility")
	require.NoError(t, err)
	if clientState != "Exact" {
		t.Fatalf("clientCompatibility = %q, want Exact", clientState)
	}
	reporterState, _, err := unstructured.NestedString(object.Object, "status", "reporterFreshness")
	require.NoError(t, err)
	if reporterState != "Current" {
		t.Fatalf("reporterFreshness = %q, want Current", reporterState)
	}
}

func TestReconcileNodeStatusesDetectsMissingEligiblePod(t *testing.T) {
	namespace := "kube-system"
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: "node-0",
		UID:  types.UID("node-uid"),
		Labels: map[string]string{
			"kubernetes.io/os":                      "linux",
			"kubernetes.azure.com/os-sku-effective": "Ubuntu2204",
		},
	}}
	daemonset := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "node-ds",
			Namespace: namespace,
			Labels: map[string]string{
				"app":    "csi-azurelustre-node",
				"flavor": "jammy",
			},
		},
		Spec: appsv1.DaemonSetSpec{Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				NodeSelector: map[string]string{"kubernetes.io/os": "linux"},
				Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
						NodeSelectorTerms: []corev1.NodeSelectorTerm{{
							MatchExpressions: []corev1.NodeSelectorRequirement{{
								Key:      "kubernetes.azure.com/os-sku-effective",
								Operator: corev1.NodeSelectorOpIn,
								Values:   []string{"Ubuntu2204"},
							}},
						}},
					},
				}},
			},
		}},
	}
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "policy", Namespace: namespace},
		Data:       map[string]string{compatibilityPolicyKey: testCompatibilityPolicy},
	}
	for _, test := range []struct {
		name        string
		taint       corev1.Taint
		hostNetwork bool
		eligible    bool
	}{
		{"untainted", corev1.Taint{}, true, true},
		{"unschedulable", corev1.Taint{Key: corev1.TaintNodeUnschedulable, Effect: corev1.TaintEffectNoSchedule}, true, true},
		{"memory pressure", corev1.Taint{Key: corev1.TaintNodeMemoryPressure, Effect: corev1.TaintEffectNoSchedule}, true, true},
		{"disk pressure", corev1.Taint{Key: corev1.TaintNodeDiskPressure, Effect: corev1.TaintEffectNoSchedule}, true, true},
		{"pid pressure", corev1.Taint{Key: corev1.TaintNodePIDPressure, Effect: corev1.TaintEffectNoSchedule}, true, true},
		{"not ready", corev1.Taint{Key: corev1.TaintNodeNotReady, Effect: corev1.TaintEffectNoExecute}, true, true},
		{"unreachable", corev1.Taint{Key: corev1.TaintNodeUnreachable, Effect: corev1.TaintEffectNoExecute}, true, true},
		{"host network unavailable", corev1.Taint{Key: corev1.TaintNodeNetworkUnavailable, Effect: corev1.TaintEffectNoSchedule}, true, true},
		{"pod network unavailable", corev1.Taint{Key: corev1.TaintNodeNetworkUnavailable, Effect: corev1.TaintEffectNoSchedule}, false, false},
		{"wrong effect", corev1.Taint{Key: corev1.TaintNodeMemoryPressure, Effect: corev1.TaintEffectNoExecute}, true, false},
		{"system pool", corev1.Taint{Key: "CriticalAddonsOnly", Effect: corev1.TaintEffectNoSchedule}, true, false},
		{"custom pool", corev1.Taint{Key: "dedicated", Effect: corev1.TaintEffectNoSchedule}, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			testNode, testDaemonSet := node.DeepCopy(), daemonset.DeepCopy()
			if test.taint.Key != "" {
				testNode.Spec.Taints = []corev1.Taint{test.taint}
			}
			testDaemonSet.Spec.Template.Spec.HostNetwork = test.hostNetwork
			driver := &Driver{
				kubeClient: fake.NewSimpleClientset(testNode, testDaemonSet, configMap.DeepCopy()),
				dynamicClient: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
					runtime.NewScheme(),
					map[schema.GroupVersionResource]string{nodeStatusGVR: "AzureLustreNodeStatusList"},
				),
				podNamespace:                 namespace,
				nodeFactNamespace:            testNodeFactNamespace,
				compatibilityPolicyConfigMap: "policy",
			}
			require.NoError(t, driver.reconcileNodeStatuses(t.Context()))
			statuses, err := driver.dynamicClient.Resource(nodeStatusGVR).Namespace(namespace).List(
				t.Context(), metav1.ListOptions{})
			require.NoError(t, err)
			if !test.eligible {
				assert.Empty(t, statuses.Items)
				return
			}
			require.Len(t, statuses.Items, 1)
			coverage, _, err := unstructured.NestedString(statuses.Items[0].Object, "status", "schedulingCoverage")
			require.NoError(t, err)
			assert.Equal(t, "NoEligibleNodePod", coverage)
			assert.Empty(t, testDaemonSet.Spec.Template.Spec.Tolerations, "inventory must not mutate workload tolerations")
		})
	}
}

func TestReconcileNodeStatusesContinuesAfterStatusWriteFailure(t *testing.T) {
	namespace := "kube-system"
	node0, pod0, lease0, daemonset, revision := testNodeStatusObjects(namespace)
	node1, pod1, lease1, _, _ := testNodeStatusObjects(namespace)
	node1.Name = "node-1"
	node1.UID = types.UID("node-uid-1")
	pod1.Name = "node-pod-1"
	pod1.UID = types.UID("pod-uid-1")
	pod1.Spec.NodeName = node1.Name
	lease1.Name = "node-fact-1"
	lease1.Annotations[nodeFactAnnotationPrefix+"node-name"] = node1.Name
	lease1.Annotations[nodeFactAnnotationPrefix+"node-uid"] = string(node1.UID)
	lease1.Annotations[nodeFactAnnotationPrefix+"pod-name"] = pod1.Name
	lease1.Annotations[nodeFactAnnotationPrefix+"pod-uid"] = string(pod1.UID)
	holder := string(pod1.UID)
	lease1.Spec.HolderIdentity = &holder

	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "policy", Namespace: namespace},
		Data:       map[string]string{compatibilityPolicyKey: testCompatibilityPolicy},
	}
	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{nodeStatusGVR: "AzureLustreNodeStatusList"},
	)
	dynamicClient.PrependReactor("create", "azurelustrenodestatuses",
		func(action clienttesting.Action) (bool, runtime.Object, error) {
			createAction, ok := action.(clienttesting.CreateAction)
			if ok {
				object, objectOK := createAction.GetObject().(*unstructured.Unstructured)
				if objectOK && object.GetName() == node0.Name {
					return true, nil, errors.New("injected status write failure")
				}
			}
			return false, nil, nil
		})
	driver := &Driver{
		kubeClient: fake.NewSimpleClientset(
			node0, pod0, lease0, node1, pod1, lease1, daemonset, revision, configMap),
		dynamicClient:                dynamicClient,
		podNamespace:                 namespace,
		nodeFactNamespace:            testNodeFactNamespace,
		compatibilityPolicyConfigMap: "policy",
	}

	if err := driver.reconcileNodeStatuses(t.Context()); err == nil {
		t.Fatal("reconcileNodeStatuses() unexpectedly ignored the injected write failure")
	}
	if _, err := dynamicClient.Resource(nodeStatusGVR).Namespace(namespace).Get(
		t.Context(), node1.Name, metav1.GetOptions{}); err != nil {
		t.Fatalf("healthy node status was not written after another node failed: %v", err)
	}
}

func testNodeStatusObjects(namespace string) (
	*corev1.Node,
	*corev1.Pod,
	*coordinationv1.Lease,
	*appsv1.DaemonSet,
	*appsv1.ControllerRevision,
) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-0", UID: types.UID("node-uid")},
		Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{
			BootID: "boot-0", KernelVersion: "test-kernel",
		}},
	}
	daemonset := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "node-ds",
			Namespace: namespace,
			UID:       types.UID("ds-uid"),
			Labels:    map[string]string{"app": "csi-azurelustre-node", "flavor": "jammy"},
		},
	}
	controller := true
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "node-pod",
			Namespace: namespace,
			UID:       types.UID("pod-uid"),
			Labels: map[string]string{
				"app":                      "csi-azurelustre-node",
				"flavor":                   "jammy",
				"controller-revision-hash": "desired-hash",
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1",
				Kind:       "DaemonSet",
				Name:       daemonset.Name,
				UID:        daemonset.UID,
				Controller: &controller,
			}},
		},
		Spec: corev1.PodSpec{NodeName: node.Name},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:        "azurelustre",
				ImageID:     "docker-pullable://driver@sha256:" + strings.Repeat("a", 64),
				ContainerID: "containerd://driver-0",
			}},
			InitContainerStatuses: []corev1.ContainerStatus{{
				Name:        "lustre-loader",
				ImageID:     "docker-pullable://loader@sha256:" + strings.Repeat("b", 64),
				ContainerID: "containerd://loader-0",
			}},
		},
	}
	duration := int32(90)
	holder := string(pod.UID)
	lease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "node-fact",
			Namespace: testNodeFactNamespace,
			Labels:    map[string]string{"app.kubernetes.io/component": "node-fact"},
			Annotations: map[string]string{
				nodeFactAnnotationPrefix + "schema-version":       nodeFactSchemaVersion,
				nodeFactAnnotationPrefix + "node-name":            node.Name,
				nodeFactAnnotationPrefix + "node-uid":             string(node.UID),
				nodeFactAnnotationPrefix + "boot-id":              node.Status.NodeInfo.BootID,
				nodeFactAnnotationPrefix + "kernel-version":       node.Status.NodeInfo.KernelVersion,
				nodeFactAnnotationPrefix + "pod-name":             pod.Name,
				nodeFactAnnotationPrefix + "pod-uid":              string(pod.UID),
				nodeFactAnnotationPrefix + "pod-revision":         "desired-hash",
				nodeFactAnnotationPrefix + "flavor":               "jammy",
				nodeFactAnnotationPrefix + "loaded-client":        "2.17.0_current",
				nodeFactAnnotationPrefix + "driver-image-id":      "docker-pullable://driver@sha256:" + strings.Repeat("a", 64),
				nodeFactAnnotationPrefix + "loader-image-id":      "docker-pullable://loader@sha256:" + strings.Repeat("b", 64),
				nodeFactAnnotationPrefix + "driver-container-id":  "containerd://driver-0",
				nodeFactAnnotationPrefix + "loader-container-id":  "containerd://loader-0",
				nodeFactAnnotationPrefix + "driver-restart-count": "0",
				nodeFactAnnotationPrefix + "loader-restart-count": "0",
			},
		},
		Spec: coordinationv1.LeaseSpec{
			HolderIdentity:       &holder,
			LeaseDurationSeconds: &duration,
			RenewTime:            &metav1.MicroTime{Time: time.Now()},
		},
	}
	revision := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      daemonset.Name + "-desired-hash",
			Namespace: namespace,
			Labels:    map[string]string{appsv1.DefaultDaemonSetUniqueLabelKey: "desired-hash"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1",
				Kind:       "DaemonSet",
				Name:       daemonset.Name,
				UID:        daemonset.UID,
				Controller: &controller,
			}},
		},
		Revision: 2,
		Data:     runtime.RawExtension{Raw: []byte(`{"spec":{"template":{"$patch":"replace","metadata":{},"spec":{}}}}`)},
	}
	return node, pod, lease, daemonset, revision
}

func TestReconcileNodeStatusesRejectsIncompleteSnapshots(t *testing.T) {
	for _, resource := range []string{"nodes", "pods", "leases", "daemonsets", "controllerrevisions", "azurelustrenodestatuses"} {
		t.Run(resource, func(t *testing.T) {
			client := fake.NewSimpleClientset()
			statusClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
				map[schema.GroupVersionResource]string{nodeStatusGVR: "AzureLustreNodeStatusList"})
			failure := errors.New("injected list failure")
			reactor := func(clienttesting.Action) (bool, runtime.Object, error) { return true, nil, failure }
			client.PrependReactor("list", resource, reactor)
			statusClient.PrependReactor("list", resource, reactor)
			driver := &Driver{kubeClient: client, dynamicClient: statusClient, podNamespace: "driver", nodeFactNamespace: testNodeFactNamespace}

			require.ErrorIs(t, driver.reconcileNodeStatuses(t.Context()), failure)
			for _, action := range statusClient.Actions() {
				assert.Equal(t, "list", action.GetVerb(), "incomplete snapshots must not write or garbage collect statuses")
			}
		})
	}
}

func TestReconcileNodeStatusesHandlesMissingAndCompetingReporters(t *testing.T) {
	for _, test := range []struct {
		name, reason string
	}{
		{"missing pod with retained fact", "NodePodMissing"},
		{"competing pods", "AmbiguousNodePods"},
		{"unscheduled pod", "NodePodMissing"},
		{"orphaned reporters", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			node, pod, lease, daemonset, revision := testNodeStatusObjects("driver")
			objects := []runtime.Object{node, daemonset, revision, &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "policy", Namespace: "driver"},
				Data:       map[string]string{compatibilityPolicyKey: testEnforcedCompatibilityPolicy},
			}}
			switch test.name {
			case "missing pod with retained fact":
				objects = append(objects, lease)
			case "competing pods":
				second := pod.DeepCopy()
				second.Name, second.UID = "other-pod", "other-uid"
				objects = append(objects, pod, second, lease)
			case "unscheduled pod":
				pod.Spec.NodeName = ""
				objects = append(objects, pod)
			case "orphaned reporters":
				objects = []runtime.Object{pod, lease}
			}
			client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
				map[schema.GroupVersionResource]string{nodeStatusGVR: "AzureLustreNodeStatusList"})
			driver := &Driver{
				kubeClient: fake.NewSimpleClientset(objects...), dynamicClient: client,
				podNamespace: "driver", compatibilityPolicyConfigMap: "policy",
				nodeFactNamespace: testNodeFactNamespace,
			}
			require.NoError(t, driver.reconcileNodeStatuses(t.Context()))
			statuses, err := client.Resource(nodeStatusGVR).Namespace("driver").List(t.Context(), metav1.ListOptions{})
			require.NoError(t, err)
			if test.reason == "" {
				assert.Empty(t, statuses.Items, "a deleted Node must not acquire a new status")
				return
			}
			require.Len(t, statuses.Items, 1)
			assert.Equal(t, node.Name, statuses.Items[0].GetName())
			reason, _, err := unstructured.NestedString(statuses.Items[0].Object, "status", "reason")
			require.NoError(t, err)
			assert.Equal(t, test.reason, reason)
			admission, _, err := unstructured.NestedString(statuses.Items[0].Object, "status", "mountAdmission")
			require.NoError(t, err)
			assert.Equal(t, "Denied", admission)
		})
	}
}

func TestParseCompatibilityPolicyRejectsInvalidSafetyFields(t *testing.T) {
	for _, test := range []struct {
		name, message string
		change        func(*compatibilityPolicy)
	}{
		{"no clients", "contains no clients", func(p *compatibilityPolicy) { p.Clients = nil }},
		{"wrong schema", "unsupported compatibility policy", func(p *compatibilityPolicy) { p.APIVersion = "unknown/v1" }},
		{"zero revision", "revision and cache TTL must be positive", func(p *compatibilityPolicy) { p.ClientSetRevision = 0 }},
		{"negative TTL", "revision and cache TTL must be positive", func(p *compatibilityPolicy) { p.CacheTTLSeconds = -1 }},
		{"missing desired identity", "empty desired client", func(p *compatibilityPolicy) {
			p.Clients["jammy"] = compatibilityPolicyOS{Desired: clientIdentity{Version: "2.17.0"}}
		}},
		{"missing compatible identity", "empty compatible client", func(p *compatibilityPolicy) {
			client := p.Clients["jammy"]
			client.Compatible = []clientIdentity{{ShaSuffix: "current"}}
			p.Clients["jammy"] = client
		}},
		{"invalid approved digest", "approved image digest is invalid", func(p *compatibilityPolicy) {
			p.Images.Driver["jammy"] = compatibilityPolicyImage{ApprovedDigests: []string{"sha256:invalid"}}
		}},
		{"invalid bootstrap expiration", "bootstrap expiration is invalid", func(p *compatibilityPolicy) {
			p.Bootstrap.Enabled, p.Bootstrap.ExpiresAt = true, "not-a-time"
		}},
		{"missing bootstrap repository", "bootstrap image must be fully specified", func(p *compatibilityPolicy) {
			p.Bootstrap.Enabled, p.Bootstrap.ExpiresAt = true, "2099-01-01T00:00:00Z"
			p.Bootstrap.CSIImage.Repository = ""
		}},
		{"zero bootstrap expiration", "bootstrap expiration must be finite", func(p *compatibilityPolicy) {
			p.Bootstrap.Enabled, p.Bootstrap.ExpiresAt = true, time.Time{}.Format(time.RFC3339)
			p.Bootstrap.CSIImage.Digest = "sha256:" + strings.Repeat("a", 64)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			policy, err := parseCompatibilityPolicy([]byte(testCompatibilityPolicy))
			require.NoError(t, err)
			test.change(policy)
			raw, err := json.Marshal(policy)
			require.NoError(t, err)
			_, err = parseCompatibilityPolicy(raw)
			require.ErrorContains(t, err, test.message)
		})
	}
}

func TestComputeNodeStatusDeniesIncompleteCompatibilityEvidence(t *testing.T) {
	for _, test := range []struct {
		name, reason, clientState string
		change                    func(*compatibilityPolicy, *coordinationv1.Lease, map[string]string)
	}{
		{"missing flavor policy", "FlavorPolicyMissing", "ClientUnknown", func(p *compatibilityPolicy, _ *coordinationv1.Lease, _ map[string]string) {
			delete(p.Clients, "jammy")
		}},
		{"unloaded client", "LoadedClientUnknown", "ClientUnavailable", func(_ *compatibilityPolicy, lease *coordinationv1.Lease, _ map[string]string) {
			delete(lease.Annotations, nodeFactAnnotationPrefix+"loaded-client")
		}},
		{"incompatible client", "UnsupportedLoadedClient", "UnsafeResidentMismatch", func(_ *compatibilityPolicy, lease *coordinationv1.Lease, _ map[string]string) {
			lease.Annotations[nodeFactAnnotationPrefix+"loaded-client"] = "2.16.0_unsupported"
		}},
		{"unknown desired revision", "CSIDeliveryUnknown", "Exact", func(_ *compatibilityPolicy, _ *coordinationv1.Lease, revisions map[string]string) {
			clear(revisions)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			node, pod, lease, daemonset, _ := testNodeStatusObjects("driver")
			policy, err := parseCompatibilityPolicy([]byte(testEnforcedCompatibilityPolicy))
			require.NoError(t, err)
			revisions := map[string]string{daemonset.Name: "desired-hash"}
			test.change(policy, lease, revisions)
			driver := &Driver{}
			status := driver.computeNodeStatus(node, pod, lease, policy, nil, revisions)
			assert.Equal(t, "Denied", status.mountAdmission)
			assert.Equal(t, "Current", status.reporterFreshness)
			assert.Equal(t, test.reason, status.reason)
			assert.Equal(t, test.clientState, status.clientCompatibility)
		})
	}
}
