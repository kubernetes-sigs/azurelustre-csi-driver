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
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog/v2"
)

// Each operation opens its own file description. Closing it releases only that
// operation's shared lock. Neither container may unlink or replace the lock file.
func withClientLock(ctx context.Context, dir string, needsClient bool, run func() error) error {
	if dir == "" { // Mock mounts do not use host kernel modules.
		return run()
	}
	f, err := os.OpenFile(filepath.Join(dir, "lustre-client.lock"), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0o600) // #nosec G304 -- private node state directory, never a CSI request path
	if err != nil {
		return status.Errorf(codes.Unavailable, "open Lustre client lock: %v", err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			klog.ErrorS(err, "could not close Lustre client lock")
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return status.FromContextError(err).Err()
		}
		err = unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB)
		if err == nil {
			break
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return status.Errorf(codes.Unavailable, "acquire Lustre client lock: %v", err)
		}
		select {
		case <-ctx.Done():
			return status.FromContextError(ctx.Err()).Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	if needsClient {
		_, err = os.Lstat(filepath.Join(dir, "activation-incomplete"))
		if err == nil {
			return status.Error(codes.Unavailable, "Lustre client activation is incomplete; the loader must finish before mounting")
		}
		if !errors.Is(err, os.ErrNotExist) {
			return status.Errorf(codes.Unavailable, "check Lustre client activation: %v", err)
		}
	}
	return run()
}

func (d *Driver) withMountLock(ctx context.Context, needsClient bool, run func() error) error {
	return withClientLock(ctx, d.clientStateDir, needsClient, func() error {
		select {
		case <-ctx.Done():
			return status.FromContextError(ctx.Err()).Err()
		case d.kernelModuleLock <- struct{}{}:
			defer func() { <-d.kernelModuleLock }()
		}
		if err := ctx.Err(); err != nil {
			return status.FromContextError(err).Err()
		}
		if needsClient {
			if err := d.checkClientStartup(); err != nil {
				return err
			}
		}
		return run()
	})
}
