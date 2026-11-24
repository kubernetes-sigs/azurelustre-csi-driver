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
	"testing"
	"time"

	"github.com/pborman/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testActivationState() nodeActivationState {
	return nodeActivationState{
		ID: uuid.New(), NodeUID: "uid-0", PodUID: uuid.New(), BootID: uuid.New(),
		Source: "2.16.0_previous", Target: "2.17.0_current",
		Phase: activationSwitching, OwnsCordon: true,
		Deadline: time.Now().Add(time.Minute), RetryDelaySeconds: 3600, WaitingMessageSeconds: 300,
	}
}

func TestActivationLoaderTransactions(t *testing.T) {
	for _, scenario := range []struct {
		name        string
		failure     string
		withdrawn   bool
		outcome     string
		wantInstall []string
	}{
		{name: "A to B", outcome: activationSucceeded, wantInstall: []string{"2.17.0_current"}},
		{name: "cache unavailable preserves healthy A", failure: "preflight", outcome: activationRecovered},
		{name: "busy unload preserves A", failure: "busy", outcome: activationRecovered},
		{name: "partial unload restores A", failure: "partial-unload", outcome: activationRecovered, wantInstall: []string{"2.16.0_previous"}},
		{name: "partial B installation restores A", failure: "install", outcome: activationRecovered, wantInstall: []string{"2.17.0_current", "2.16.0_previous"}},
		{name: "wrong resident version restores A", failure: "version", outcome: activationRecovered, wantInstall: []string{"2.17.0_current", "2.16.0_previous"}},
		{name: "unhealthy target restores A", failure: "health", outcome: activationRecovered, wantInstall: []string{"2.17.0_current", "2.16.0_previous"}},
		{name: "withdrawn A is not recovered", failure: "install", withdrawn: true, outcome: activationFailed, wantInstall: []string{"2.17.0_current"}},
		{name: "B withdrawn after installation", failure: "permission", outcome: activationRecovered, wantInstall: []string{"2.17.0_current", "2.16.0_previous"}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			request := testActivationState()
			resident, installed := request.Source, request.Source
			var installs []string
			unloads, permissions, loads := 0, 0, 0
			g := &clientActivationLoader{
				dir: t.TempDir(), identity: request.identity(),
				loaded: func() string { return resident },
				modulesGone: func() error {
					if resident != "" {
						return errors.New("modules remain")
					}
					return nil
				},
				permit: func(_ context.Context, _ nodeActivationState, client string) error {
					permissions++
					if (client == request.Source && scenario.withdrawn) ||
						(client == request.Target && scenario.failure == "permission" && len(installs) > 0) {
						return errors.New("client withdrawn")
					}
					return nil
				},
				unload: func(context.Context) error {
					unloads++
					if unloads == 1 && scenario.failure == "busy" {
						return errors.New("busy")
					}
					resident = ""
					if unloads == 1 && scenario.failure == "partial-unload" {
						return errors.New("partial unload")
					}
					return nil
				},
				run: func(_ context.Context, role, client string) error {
					switch role {
					case loaderVerifyRole:
						if client == request.Target && scenario.failure == "preflight" {
							return errors.New("invalid cache")
						}
					case loaderInstallRole:
						require.Empty(t, resident, "packages must not change under resident modules")
						installs = append(installs, client)
						installed = client
						if client == request.Target && scenario.failure == "install" {
							return errors.New("partially installed target")
						}
					case loaderRuntimeRole:
						loads++
						resident = installed
						if installed == request.Target && scenario.failure == "version" {
							resident = request.Source
						}
					default:
						t.Fatalf("unexpected stage %s", role)
					}
					return nil
				},
				probe: func(context.Context) error {
					if installed == request.Target && (scenario.failure == "health" || scenario.failure == "version") {
						return errors.New("unhealthy runtime")
					}
					return nil
				},
			}
			require.NoError(t, g.processRequest(t.Context(), request))
			result, err := readActivationFile[clientActivationResult](g.dir, activationResultFile)
			require.NoError(t, err)
			require.NotNil(t, result)
			assert.Equal(t, scenario.outcome, result.Outcome)
			assert.Equal(t, scenario.wantInstall, installs)
			assert.Equal(t, resident, result.Client)
			expectedCounts := []int{len(installs), unloads, permissions, loads}
			// A restarted worker must not replay even a failed final result.
			require.NoError(t, g.processRequest(t.Context(), request))
			actualCounts := []int{len(installs), unloads, permissions, loads}
			assert.Equal(t, expectedCounts, actualCounts)
		})
	}
}

func TestActivationLoaderRefusesStaleRequest(t *testing.T) {
	request := testActivationState()
	g := &clientActivationLoader{dir: t.TempDir(), identity: request.identity()}
	request.PodUID = uuid.New()
	require.ErrorContains(t, g.processRequest(t.Context(), request), "stale")
	request = testActivationState()
	g.identity = request.identity()
	request.Phase = activationWaiting
	require.ErrorContains(t, g.processRequest(t.Context(), request), "invalid")
}

func TestActivationLoaderInterruptedAttemptHasNoFinalResult(t *testing.T) {
	request := testActivationState()
	ctx, cancel := context.WithCancel(t.Context())
	g := &clientActivationLoader{
		dir: t.TempDir(), identity: request.identity(),
		permit: func(context.Context, nodeActivationState, string) error {
			cancel()
			return ctx.Err()
		},
	}
	require.ErrorIs(t, g.processRequest(ctx, request), context.Canceled)
	result, err := readActivationFile[clientActivationResult](g.dir, activationResultFile)
	require.NoError(t, err)
	assert.Nil(t, result)
}

func TestActivationLoaderPermissionBinding(t *testing.T) {
	for _, scenario := range []string{"current", "expired", "other Pod", "other request", "other client", "changed policy", "future expiry"} {
		t.Run(scenario, func(t *testing.T) {
			request := testActivationState()
			policy, err := parseCompatibilityPolicy([]byte(testCompatibilityPolicy))
			require.NoError(t, err)
			permit := clientActivationPermission{
				ID: request.ID, Identity: request.identity(), Client: request.Target,
				ExpiresAt: time.Now().Add(9 * time.Second), PolicyFingerprint: policy.fingerprint,
			}
			switch scenario {
			case "expired":
				permit.ExpiresAt = time.Now().Add(-time.Second)
			case "other Pod":
				permit.Identity = "old Pod"
			case "other request":
				permit.ID = uuid.New()
			case "other client":
				permit.Client = request.Source
			case "changed policy":
				permit.PolicyFingerprint = "old policy"
			case "future expiry":
				permit.ExpiresAt = time.Now().Add(time.Hour)
			}
			g := &clientActivationLoader{
				dir: t.TempDir(), identity: request.identity(),
				readPolicy: func() (*compatibilityPolicy, error) { return policy, nil },
			}
			require.NoError(t, writeActivationFile(g.dir, activationPermissionFile, permit))
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
			defer cancel()
			err = g.waitPermission(ctx, request, request.Target)
			if scenario == "current" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}
