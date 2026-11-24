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
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"k8s.io/klog/v2"
)

const (
	loaderPrepareRole = "loader-prepare"
	loaderResumeRole  = "loader-resume"
	loaderVerifyRole  = "loader-verify"
	loaderInstallRole = "loader-install"
	loaderRuntimeRole = "loader-runtime"
)

var activationModules = []string{
	"lustre", "mgc", "mdc", "osc", "lov", "lmv", "fid", "fld",
	"obdclass", "ptlrpc", "ptlrpc_gss", "lnet", "libcfs", "ksocklnd", "ko2iblnd", "lnet_selftest",
}

type clientActivationLoader struct {
	dir, identity, started string
	working                atomic.Bool
	run                    func(context.Context, string, string) error
	loaded                 func() string
	modulesGone            func() error
	unload                 func(context.Context) error
	probe                  func(context.Context) error
	permit                 func(context.Context, nodeActivationState, string) error
	readPolicy             func() (*compatibilityPolicy, error)
}

// RunNodeClientLoader is the credential-free loader entry point. It never
// constructs Kubernetes or Azure clients; the node driver authorizes switches
// through the Pod-private, identity-bound request and permission files.
func RunNodeClientLoader(ctx context.Context) error {
	reconcileInterval := 30 * time.Second
	if interval := os.Getenv("AZURELUSTRE_CSI_LNET_RECONCILE_INTERVAL"); interval != "" {
		var err error
		reconcileInterval, err = time.ParseDuration(interval + "s")
		if err != nil || reconcileInterval <= 0 {
			return errors.New("LNet reconciliation interval must be a positive number of seconds")
		}
	}
	target := desiredClientIdentity(os.Getenv("LUSTRE_VERSION"), os.Getenv("CLIENT_SHA_SUFFIX"))
	identity, err := readNodeStartupIdentity(target)
	if err != nil {
		return err
	}
	dir := os.Getenv(nodeStartupDirEnv)
	if !filepath.IsAbs(dir) || filepath.Clean(dir) == "/" {
		return errors.New("client loader requires a private absolute startup directory")
	}
	started, err := readActivationBytes(dir, "loader-started")
	if err != nil || !strings.HasPrefix(strings.TrimSpace(string(started)), identity+" ") {
		return errors.New("client loader startup record does not match this Pod and boot")
	}
	g := &clientActivationLoader{
		dir: dir, identity: identity, started: strings.TrimSpace(string(started)),
		run: func(ctx context.Context, role, client string) error {
			attempt, cancel := context.WithTimeout(ctx, 10*time.Minute)
			defer cancel()
			cmd := exec.CommandContext(attempt, "/app/entrypoint.sh")
			cmd.Env = append(os.Environ(), "AZURELUSTRE_CSI_ROLE="+role, "AZURELUSTRE_ACTIVATION_CLIENT="+client)
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
			return runStartupCommand(cmd)
		},
		loaded: func() string {
			raw, err := os.ReadFile("/sys/module/lustre/version")
			if err != nil {
				return ""
			}
			return strings.TrimSpace(string(raw))
		},
		readPolicy: func() (*compatibilityPolicy, error) {
			raw, err := os.ReadFile("/etc/azurelustre/compatibility/policy.yaml")
			if err != nil {
				return nil, err
			}
			return parseCompatibilityPolicy(raw)
		},
		modulesGone: verifyActivationModulesGone,
		probe: func(ctx context.Context) error {
			attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(attempt, "/app/readinessProbe.sh", "--runtime")
			cmd.Env = append(os.Environ(), "AZURELUSTRE_CSI_ROLE=driver")
			return runStartupCommand(cmd)
		},
	}
	g.unload = func(ctx context.Context) error {
		if err := g.modulesGone(); err == nil {
			return nil
		}
		attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(attempt, "lustre_rmmod")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		return errors.Join(runStartupCommand(cmd), g.modulesGone())
	}
	g.permit = g.waitPermission
	worker, cancel := context.WithCancel(ctx)
	g.working.Store(true)
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		g.heartbeat(worker)
	}()
	defer func() {
		cancel()
		<-heartbeatDone
		if err := removeActivationFile(dir, "loader-ready"); err != nil {
			klog.ErrorS(err, "could not clear loader readiness")
		}
	}()
	request, err := readActivationFile[nodeActivationState](dir, activationRequestFile)
	if err != nil {
		return err
	}
	pending := request != nil && request.identity() == identity
	source := g.loaded()
	if !pending && (source == target || g.modulesGone() == nil) {
		if err := g.run(worker, "loader-bootstrap", ""); err != nil {
			return err
		}
		if g.loaded() != target {
			return errors.New("bootstrap did not establish the requested resident client")
		}
	} else {
		role := loaderPrepareRole
		if pending {
			if err := request.validate(); err != nil || request.Phase != activationSwitching {
				return errors.New("invalid interrupted activation request")
			}
			role, source = loaderResumeRole, request.Source
		}
		if err := g.run(worker, role, source); err != nil {
			return err
		}
		if err := writeActivationBytes(dir, activationPreparedFile, []byte(g.started)); err != nil {
			return err
		}
	}
	if err := writeActivationBytes(dir, "loader-ready", []byte(g.started)); err != nil {
		return err
	}
	g.working.Store(false)
	lastReconcile := time.Time{}
	for worker.Err() == nil {
		request, err := readActivationFile[nodeActivationState](dir, activationRequestFile)
		if err != nil {
			return err
		}
		if request != nil && request.identity() == identity {
			if err := g.processRequest(worker, *request); err != nil {
				if worker.Err() != nil {
					return nil
				}
				return err
			}
		}
		if time.Since(lastReconcile) >= reconcileInterval {
			attempt, stop := context.WithTimeout(worker, 30*time.Second)
			err := g.run(attempt, loaderRuntimeRole, "reconcile")
			stop()
			if err != nil && worker.Err() == nil {
				klog.ErrorS(err, "LNet configuration reconciliation failed")
			}
			lastReconcile = time.Now()
		}
		if !waitForStartupPoll(worker, min(2*time.Second, reconcileInterval)) {
			break
		}
	}
	return nil
}

func (g *clientActivationLoader) heartbeat(ctx context.Context) {
	for ctx.Err() == nil {
		_, err := os.Stat("/sys/module/lnet")
		if g.working.Load() || err == nil {
			record := fmt.Sprintf("%s %d", g.started, time.Now().Unix())
			if err := writeActivationBytes(g.dir, activationHeartbeatFile, []byte(record)); err != nil {
				klog.ErrorS(err, "could not publish loader heartbeat")
			}
		}
		if !waitForStartupPoll(ctx, 5*time.Second) {
			return
		}
	}
}

func (g *clientActivationLoader) processRequest(ctx context.Context, request nodeActivationState) error {
	if err := request.validate(); err != nil || request.identity() != g.identity || request.Phase != activationSwitching {
		return errors.New("loader refuses an invalid or stale activation request")
	}
	completed, err := readActivationFile[clientActivationResult](g.dir, activationResultFile)
	if err != nil {
		return err
	}
	if completed != nil && completed.Request.ID == request.ID {
		return nil
	}
	g.working.Store(true)
	defer g.working.Store(false)
	attempt, cancel := context.WithTimeout(ctx, 25*time.Minute)
	defer cancel()
	result := clientActivationResult{Request: request}
	switchErr := g.activateClient(attempt, request, request.Target)
	switch {
	case ctx.Err() != nil:
		// Interrupted attempts resume under the same request; a final result
		// must never be published while child processes can still mutate.
		return ctx.Err()
	case switchErr == nil:
		result.Outcome = activationSucceeded
		result.Message = "The requested Lustre client and runtime are active."
	default:
		recoveryErr := g.activateClient(attempt, request, request.Source)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if recoveryErr == nil {
			result.Outcome = activationRecovered
			result.Message = fmt.Sprintf("Target activation failed (%v); restored supported client %s.", switchErr, request.Source)
		} else {
			result.Outcome = activationFailed
			result.Message = fmt.Sprintf("Activation failed: %v; recovery failed: %v. Keep the node cordoned. %s",
				switchErr, recoveryErr, activationGuidanceURL)
		}
	}
	result.Client = g.loaded()
	result.CompletedAt = time.Now().UTC()
	// This is the final action for this request. Replaying a completed request
	// could unload a node that the controller has already returned to service.
	return writeActivationFile(g.dir, activationResultFile, result)
}

func (g *clientActivationLoader) activateClient(ctx context.Context, request nodeActivationState, client string) error {
	if err := g.permit(ctx, request, client); err != nil {
		return err
	}
	if g.verifyRuntime(ctx, client) == nil {
		return nil
	}
	if current := g.loaded(); current != "" && current != request.Source && current != request.Target {
		return fmt.Errorf("resident client changed unexpectedly to %q", current)
	}
	if err := g.run(ctx, loaderVerifyRole, client); err != nil {
		return err
	}
	if err := g.unload(ctx); err != nil {
		return err
	}
	if err := g.modulesGone(); err != nil {
		return err
	}
	if err := g.run(ctx, loaderInstallRole, client); err != nil {
		return err
	}
	if err := g.permit(ctx, request, client); err != nil {
		return err
	}
	if err := g.run(ctx, loaderRuntimeRole, "load"); err != nil {
		return err
	}
	return g.verifyRuntime(ctx, client)
}

func (g *clientActivationLoader) verifyRuntime(ctx context.Context, client string) error {
	if g.loaded() != client {
		return errors.New("resident client does not match the installed client")
	}
	if err := g.probe(ctx); err != nil {
		return err
	}
	if g.loaded() != client {
		return errors.New("resident client changed during the health check")
	}
	return nil
}

func (g *clientActivationLoader) waitPermission(ctx context.Context, request nodeActivationState, client string) error {
	load := clientActivationPermission{ID: request.ID, Identity: g.identity, Client: client}
	if err := writeActivationFile(g.dir, activationLoadFile, load); err != nil {
		return err
	}
	attempt, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	for attempt.Err() == nil {
		permit, err := readActivationFile[clientActivationPermission](g.dir, activationPermissionFile)
		if err != nil {
			return err
		}
		if permit != nil && permit.ID == load.ID && permit.Identity == load.Identity &&
			permit.Client == client && time.Now().Before(permit.ExpiresAt) &&
			time.Until(permit.ExpiresAt) <= 10*time.Second {
			policy, err := g.readPolicy()
			if err != nil {
				return err
			}
			if policy.fingerprint == permit.PolicyFingerprint {
				return nil
			}
		}
		if !waitForStartupPoll(attempt, 200*time.Millisecond) {
			break
		}
	}
	return fmt.Errorf("fresh authorization to activate %s is unavailable: %w", client, attempt.Err())
}

func verifyActivationModulesGone() error {
	raw, err := os.ReadFile("/proc/modules")
	if err != nil {
		return err
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && slices.Contains(activationModules, fields[0]) {
			return fmt.Errorf("module %s remains resident", fields[0])
		}
	}
	for _, module := range activationModules {
		if _, err := os.Stat(filepath.Join("/sys/module", module)); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("module %s is present or its absence cannot be verified", module)
		}
	}
	return nil
}
