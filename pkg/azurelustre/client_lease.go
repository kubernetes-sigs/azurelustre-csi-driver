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
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pborman/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	coordination "k8s.io/client-go/kubernetes/typed/coordination/v1"
	"k8s.io/klog/v2"
)

const (
	clientUpgradeLeaseNameEnv = "AZURELUSTRE_CLIENT_UPGRADE_LEASE_NAME"
)

// Only the node driver has API credentials. The loader owns the request and
// the driver acknowledges that exact request only after the API commits it.
func (d *Driver) runClientLease(ctx context.Context) {
	d.runClientLeaseWithReader(ctx, os.ReadFile)
}

func (d *Driver) runClientLeaseWithReader(ctx context.Context, readFile func(string) ([]byte, error)) {
	leaseName := os.Getenv(clientUpgradeLeaseNameEnv)
	if leaseName == "" {
		klog.Errorf("%s is not set; voluntary Lustre client switches cannot acquire a Lease", clientUpgradeLeaseNameEnv)
		return
	}
	first := true
	for ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := d.syncClientLease(attempt, leaseName, first, readFile)
		cancel()
		if err != nil {
			klog.Errorf("Could not coordinate a Lustre client switch (compatible mounts remain available): %v", err)
		} else {
			first = false
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

func (d *Driver) syncClientLease(ctx context.Context, leaseName string, first bool, readFile func(string) ([]byte, error)) error {
	requestPath := filepath.Join(d.clientStateDir, "switch-request")
	replyPath := filepath.Join(d.clientStateDir, "switch-reply")
	request, err := readFile(requestPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if !first && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err == nil && strings.TrimSpace(string(request)) == "" {
		return errors.New("empty Lustre switch request")
	}
	reply, err := readFile(replyPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(request) != 0 && string(request) == string(reply) && !first {
		return nil
	}
	namespace, err := readFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace")
	if err != nil {
		return err
	}
	boot, err := readFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return err
	}
	node, err := d.kubeClient.CoreV1().Nodes().Get(ctx, d.NodeID, metav1.GetOptions{})
	if err != nil {
		return err
	}
	bootID := strings.TrimSpace(string(boot))
	if node.UID == "" || node.Status.NodeInfo.BootID != bootID {
		return errors.New("the Kubernetes Node does not yet report this worker's boot identity")
	}
	client := d.kubeClient.CoordinationV1().Leases(strings.TrimSpace(string(namespace)))
	ok, err := updateClientLease(ctx, client, leaseName, node.Name+"/"+string(node.UID), bootID, strings.TrimSpace(string(request)),
		func() bool {
			current, readErr := readFile(requestPath)
			return readErr == nil && string(current) == string(request)
		})
	if err != nil || !ok {
		return err
	}
	tmp, err := os.CreateTemp(d.clientStateDir, ".switch-reply-")
	if err != nil {
		return err
	}
	_, writeErr := tmp.Write(request)
	if err = errors.Join(writeErr, tmp.Close()); err == nil {
		err = os.Rename(tmp.Name(), replyPath)
	}
	if err != nil {
		return errors.Join(err, os.Remove(tmp.Name()))
	}
	return nil
}

func updateClientLease(ctx context.Context, client coordination.LeaseInterface, leaseName, node, boot, request string, stillCurrent func() bool) (bool, error) {
	lease, err := client.Get(ctx, leaseName, metav1.GetOptions{})
	if err != nil {
		return false, err
	}
	holder := ""
	if lease.Spec.HolderIdentity != nil {
		holder = *lease.Spec.HolderIdentity
	}
	parts := strings.Split(holder, "/")
	if holder != "" && (len(parts) != 4 || uuid.Parse(parts[2]) == nil || uuid.Parse(parts[3]) == nil) {
		return false, fmt.Errorf("unrecognized client upgrade Lease holder %q", holder)
	}
	if uuid.Parse(boot) == nil || node == "" {
		return false, errors.New("client upgrade Lease requires a node and boot identity")
	}
	if holder != "" && parts[0]+"/"+parts[1] == node && parts[2] != boot {
		// The driver has passed loader startup on a different boot. No work
		// from its former kernel can still execute. A timeout is not proof.
		lease.Spec.HolderIdentity = nil
		_, err = client.Update(ctx, lease, metav1.UpdateOptions{})
		return false, err
	}
	if request == "" {
		return false, nil
	}
	fields := strings.Fields(request)
	if len(fields) != 3 || (fields[0] != "claim" && fields[0] != "done") || fields[1] != boot || uuid.Parse(fields[2]) == nil {
		return false, fmt.Errorf("invalid client switch request %q", request)
	}
	identity := node + "/" + boot + "/" + fields[2]
	// Read the request again AFTER reading the Lease resourceVersion: a
	// delayed old claimant cannot recreate a reservation already released.
	if !stillCurrent() {
		return false, nil
	}
	switch {
	case fields[0] == "done":
		if holder != identity {
			return true, nil // Already released; don't touch the next holder.
		}
		lease.Spec.HolderIdentity = nil
	case holder == identity:
		return true, nil // Also recovers a successful update whose reply was lost.
	case holder == "":
		lease.Spec.HolderIdentity = &identity
	default:
		return false, nil
	}
	_, err = client.Update(ctx, lease, metav1.UpdateOptions{})
	return err == nil, err
}
