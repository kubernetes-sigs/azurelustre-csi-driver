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
	"regexp"
	"time"

	"github.com/pborman/uuid"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/klog/v2"
)

const (
	activationWaiting   = "Waiting"
	activationSwitching = "Switching"
	activationSucceeded = "Succeeded"
	activationRecovered = "Recovered"
	activationDeferred  = "Deferred"
	activationFailed    = "Failed"
	activationCancelled = "Cancelled"

	activationIntentFile     = "activation-intent.json"
	activationRequestFile    = "activation-request.json"
	activationResultFile     = "activation-result.json"
	activationPermissionFile = "activation-permission.json"
	activationLoadFile       = "activation-load.json"
	activationPreparedFile   = "client-packages-ready"
	activationHeartbeatFile  = "loader-heartbeat"
	activationGuidanceURL    = "https://github.com/kubernetes-sigs/azurelustre-csi-driver/blob/development/docs/csi-debug.md#client-activation-and-pausing-workloads"
	maxActivationSeconds     = int64((1<<63 - 1) / time.Second)
)

var (
	activationClientPattern  = regexp.MustCompile(`^[0-9][a-zA-Z0-9.+_-]*_[a-zA-Z0-9.+_-]+$`)
	activationPercentPattern = regexp.MustCompile(`^(100|[1-9][0-9]?)%$`)
)

type clientActivationPolicy struct {
	MaxConcurrentNodes    *intstr.IntOrString `json:"maxConcurrentNodes"`
	WaitTimeoutSeconds    int64               `json:"waitTimeoutSeconds"`
	RetryDelaySeconds     int64               `json:"retryDelaySeconds"`
	WaitingMessageSeconds int64               `json:"waitingMessageSeconds"`
}

func (p *clientActivationPolicy) normalize() error {
	if p.MaxConcurrentNodes == nil {
		p.MaxConcurrentNodes = new(intstr.FromInt32(1))
	}
	if p.WaitTimeoutSeconds == 0 {
		p.WaitTimeoutSeconds = 1800
	}
	if p.RetryDelaySeconds == 0 {
		p.RetryDelaySeconds = 3600
	}
	if p.WaitingMessageSeconds == 0 {
		p.WaitingMessageSeconds = 300
	}
	if !validActivationSeconds(p.WaitTimeoutSeconds) || !validActivationSeconds(p.RetryDelaySeconds) ||
		!validActivationSeconds(p.WaitingMessageSeconds) {
		return errors.New("activation timeouts must be positive, representable durations")
	}
	_, err := p.budget(1)
	return err
}

func validActivationSeconds(value int64) bool {
	return value > 0 && value <= maxActivationSeconds
}

func (p *clientActivationPolicy) budget(nodes int) (int, error) {
	value := p.MaxConcurrentNodes
	if value == nil {
		return 1, nil
	}
	if (value.Type == intstr.Int && value.IntVal < 1) ||
		(value.Type == intstr.String && !activationPercentPattern.MatchString(value.StrVal)) {
		return 0, errors.New("activation maxConcurrentNodes must be a positive count or 1%-100%")
	}
	return intstr.GetScaledValueFromIntOrPercent(value, nodes, true)
}

type nodeActivationState struct {
	ID                    string    `json:"id"`
	NodeUID               string    `json:"nodeUID"`
	PodUID                string    `json:"podUID"`
	BootID                string    `json:"bootID"`
	Source                string    `json:"source"`
	Target                string    `json:"target"`
	PolicyFingerprint     string    `json:"policyFingerprint"`
	Phase                 string    `json:"phase"`
	OwnsCordon            bool      `json:"ownsCordon"`
	Deadline              time.Time `json:"deadline"`
	RetryAfter            time.Time `json:"retryAfter,omitzero"`
	LastNotice            time.Time `json:"lastNotice"`
	RetryDelaySeconds     int64     `json:"retryDelaySeconds"`
	WaitingMessageSeconds int64     `json:"waitingMessageSeconds"`
	Message               string    `json:"message,omitempty"`
}

func (s nodeActivationState) holdingSlot() bool {
	switch s.Phase {
	case activationSucceeded, activationRecovered, activationDeferred, activationCancelled:
		return false
	default:
		return true
	}
}

func (s nodeActivationState) identity() string {
	return s.BootID + " " + s.PodUID + " " + s.Target
}

func (s nodeActivationState) validate() error {
	if uuid.Parse(s.ID) == nil || uuid.Parse(s.PodUID) == nil || uuid.Parse(s.BootID) == nil ||
		s.NodeUID == "" || !activationClientPattern.MatchString(s.Source) ||
		!activationClientPattern.MatchString(s.Target) || s.Source == s.Target ||
		s.Deadline.IsZero() || !validActivationSeconds(s.RetryDelaySeconds) ||
		!validActivationSeconds(s.WaitingMessageSeconds) {
		return errors.New("activation state has an invalid identity or deadline")
	}
	return nil
}

func readNodeActivation(node *corev1.Node) (*nodeActivationState, error) {
	raw := node.Annotations[nodeActivationAnnotation]
	if raw == "" {
		return nil, nil
	}
	var state nodeActivationState
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		return nil, err
	}
	if err := state.validate(); err != nil {
		return nil, err
	}
	if state.NodeUID != string(node.UID) {
		return nil, errors.New("activation belongs to another Node UID")
	}
	return &state, nil
}

type clientActivationResult struct {
	Request     nodeActivationState `json:"request"`
	Outcome     string              `json:"outcome"`
	Client      string              `json:"client"`
	CompletedAt time.Time           `json:"completedAt"`
	Message     string              `json:"message,omitempty"`
}

type clientActivationPermission struct {
	ID                string    `json:"id"`
	Identity          string    `json:"identity"`
	Client            string    `json:"client"`
	PolicyFingerprint string    `json:"policyFingerprint,omitempty"`
	ExpiresAt         time.Time `json:"expiresAt,omitzero"`
}

func readActivationFile[T any](dir, name string) (*T, error) {
	raw, err := readActivationBytes(dir, name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var value T
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	return &value, nil
}

func writeActivationFile(dir, name string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return writeActivationBytes(dir, name, raw)
}

func writeActivationBytes(dir, name string, raw []byte) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer closeActivationRoot(root)
	temp := ".activation-" + uuid.New()
	file, err := root.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if err := root.Remove(temp); err != nil && !errors.Is(err, os.ErrNotExist) {
			klog.ErrorS(err, "could not remove temporary activation record")
		}
	}()
	_, writeErr := file.Write(raw)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return root.Rename(temp, name)
}

func readActivationBytes(dir, name string) ([]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer closeActivationRoot(root)
	return root.ReadFile(name)
}

func removeActivationFile(dir, name string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer closeActivationRoot(root)
	err = root.Remove(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func closeActivationRoot(root *os.Root) {
	if err := root.Close(); err != nil {
		klog.ErrorS(err, "could not close activation directory")
	}
}

func (d *Driver) freshActivationPolicy(ctx context.Context) (*compatibilityPolicy, error) {
	cm, err := d.kubeClient.CoreV1().ConfigMaps(d.podNamespace).
		Get(ctx, d.compatibilityPolicyConfigMap, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	// Unlike normal mount admission, disruptive operations cannot use the
	// status controller's cached policy after a failed API read.
	return parseCompatibilityPolicy([]byte(cm.Data[compatibilityPolicyKey]))
}

func activationClientSupported(policy *compatibilityPolicy, flavor, client string) bool {
	if policy == nil || client == "" {
		return false
	}
	clients, ok := policy.Clients[flavor]
	return ok && (client == desiredClientIdentity(clients.Desired.Version, clients.Desired.ShaSuffix) ||
		clientIsCompatible(client, clients.Compatible))
}
