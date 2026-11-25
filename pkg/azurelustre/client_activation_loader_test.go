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
	"strings"
	"testing"
	"time"

	"github.com/pborman/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testBootstrapState(identity, target string) *clientBootstrapState {
	modules := map[string]bootstrapModuleIdentity{}
	for _, module := range []string{"lnet", "ksocklnd", "mgc", "lustre"} {
		modules[module] = bootstrapModuleIdentity{Version: target, SrcVersion: "AABBCC"}
	}
	return &clientBootstrapState{Identity: identity, PackageDigest: strings.Repeat("a", 64), Modules: modules}
}

func TestActivationLoaderInterruptedBootstrap(t *testing.T) {
	for _, failure := range []string{"after LNet insertion", "runtime health"} {
		t.Run(failure, func(t *testing.T) {
			request := testActivationState()
			dir := t.TempDir()
			resident := ""
			modulesPresent, packagesInstalled := false, false
			loads, preparations, restores := 0, 0, 0
			newLoader := func() *clientActivationLoader {
				return &clientActivationLoader{
					dir: dir, identity: request.identity(),
					loaded: func() string { return resident },
					modulesGone: func() error {
						if modulesPresent {
							return errors.New("LNet is resident, independently of Lustre identity")
						}
						return nil
					},
					bootstrapSnapshot: func(context.Context) (*clientBootstrapState, error) {
						require.True(t, packagesInstalled, "a restarted container must restore its packages first")
						return testBootstrapState(request.identity(), request.Target), nil
					},
					checkBootstrap: func(*clientBootstrapState) error { return nil },
					run: func(_ context.Context, role, client string) error {
						switch role {
						case loaderBootstrapPrepareRole:
							require.False(t, modulesPresent)
							preparations++
							packagesInstalled = true
						case loaderBootstrapRestoreRole:
							require.Equal(t, request.Target, client)
							restores++
							packagesInstalled = true
						case loaderRuntimeRole:
							require.Equal(t, "load", client)
							record, err := readActivationFile[clientBootstrapState](dir, bootstrapIntentFile)
							require.NoError(t, err)
							require.NotNil(t, record, "intent must precede the first module insertion")
							loads++
							modulesPresent = true
							if loads == 1 && failure == "after LNet insertion" {
								return errors.New("transient LNet configuration failure")
							}
							resident = request.Target
						default:
							t.Fatalf("unexpected bootstrap action %s", role)
						}
						return nil
					},
					probe: func(context.Context) error {
						if loads == 1 {
							return errors.New("runtime not healthy")
						}
						return nil
					},
				}
			}
			require.Error(t, newLoader().start(t.Context(), request.Target))
			require.True(t, modulesPresent)
			if failure == "after LNet insertion" {
				require.Empty(t, resident)
			}
			record, err := readActivationFile[clientBootstrapState](dir, bootstrapIntentFile)
			require.NoError(t, err)
			require.NotNil(t, record)
			packagesInstalled = false
			require.NoError(t, newLoader().start(t.Context(), request.Target))
			assert.Equal(t, request.Target, resident)
			assert.Equal(t, 1, preparations)
			assert.Equal(t, 1, restores)
			assert.Equal(t, 2, loads)
			record, err = readActivationFile[clientBootstrapState](dir, bootstrapIntentFile)
			require.NoError(t, err)
			assert.Nil(t, record, "completed bootstrap must not authorize later repairs")
		})
	}
}

func TestActivationLoaderRefusesUnownedBootstrap(t *testing.T) {
	for _, scenario := range []string{
		"missing intent", "other Pod", "other boot", "other target", "wrong packaged client",
		"missing module identity", "corrupt intent", "changed cache", "changed resident modules", "changed restored packages",
	} {
		t.Run(scenario, func(t *testing.T) {
			request := testActivationState()
			state := testBootstrapState(request.identity(), request.Target)
			g := &clientActivationLoader{
				dir: t.TempDir(), identity: request.identity(),
				loaded:      func() string { return "" },
				modulesGone: func() error { return errors.New("partial stack remains") },
				checkBootstrap: func(*clientBootstrapState) error {
					if scenario == "changed cache" || scenario == "changed resident modules" {
						return errors.New(scenario)
					}
					return nil
				},
				bootstrapSnapshot: func(context.Context) (*clientBootstrapState, error) {
					changed := testBootstrapState(request.identity(), request.Target)
					changed.Modules["lnet"] = bootstrapModuleIdentity{SrcVersion: "changed"}
					return changed, nil
				},
				run: func(_ context.Context, role, _ string) error {
					require.Equal(t, "changed restored packages", scenario, "unverified bootstrap must not mutate")
					require.Equal(t, loaderBootstrapRestoreRole, role, "must not load mismatched packages")
					return nil
				},
			}
			switch scenario {
			case "other Pod":
				other := request
				other.PodUID = uuid.New()
				state.Identity = other.identity()
			case "other boot":
				other := request
				other.BootID = uuid.New()
				state.Identity = other.identity()
			case "other target":
				state.Identity = strings.ReplaceAll(state.Identity, request.Target, request.Source)
			case "wrong packaged client":
				state.Modules["lustre"] = bootstrapModuleIdentity{Version: request.Source, SrcVersion: "AABBCC"}
			case "missing module identity":
				delete(state.Modules, "lnet")
			}
			if scenario == "corrupt intent" {
				require.NoError(t, writeActivationBytes(g.dir, bootstrapIntentFile, []byte("{")))
			} else if scenario != "missing intent" {
				require.NoError(t, writeActivationFile(g.dir, bootstrapIntentFile, state))
			}
			require.Error(t, g.start(t.Context(), request.Target))
		})
	}
}

func TestActivationLoaderStartupRouting(t *testing.T) {
	for _, scenario := range []string{"empty after reboot", "healthy target", "healthy previous client", "interrupted activation"} {
		t.Run(scenario, func(t *testing.T) {
			request := testActivationState()
			resident := request.Source
			wantRole := loaderPrepareRole
			switch scenario {
			case "empty after reboot":
				resident, wantRole = "", loaderBootstrapPrepareRole
			case "healthy target":
				resident, wantRole = request.Target, "loader-bootstrap"
			case "interrupted activation":
				resident, wantRole = "", loaderResumeRole
			}
			var roles []string
			g := &clientActivationLoader{
				dir: t.TempDir(), identity: request.identity(), started: "current loader",
				loaded: func() string { return resident },
				modulesGone: func() error {
					if scenario == "empty after reboot" {
						return nil
					}
					return errors.New("modules present")
				},
				run: func(_ context.Context, role, _ string) error {
					roles = append(roles, role)
					if role == loaderRuntimeRole {
						resident = request.Target
					}
					return nil
				},
				probe:          func(context.Context) error { return nil },
				checkBootstrap: func(*clientBootstrapState) error { return nil },
				bootstrapSnapshot: func(context.Context) (*clientBootstrapState, error) {
					return testBootstrapState(request.identity(), request.Target), nil
				},
			}
			if scenario == "interrupted activation" {
				require.NoError(t, writeActivationFile(g.dir, activationRequestFile, request))
				// Even a damaged bootstrap record must not hijack activation recovery.
				require.NoError(t, writeActivationBytes(g.dir, bootstrapIntentFile, []byte("{")))
			}
			if scenario == "empty after reboot" {
				stale := testBootstrapState("previous boot", request.Target)
				require.NoError(t, writeActivationFile(g.dir, bootstrapIntentFile, stale))
			}
			require.NoError(t, g.start(t.Context(), request.Target))
			expected := []string{wantRole}
			if scenario == "empty after reboot" {
				expected = append(expected, loaderRuntimeRole)
			}
			assert.Equal(t, expected, roles)
			prepared, err := readActivationBytes(g.dir, activationPreparedFile)
			if wantRole == loaderPrepareRole || wantRole == loaderResumeRole {
				require.NoError(t, err)
				assert.Equal(t, g.started, string(prepared))
			} else {
				require.ErrorIs(t, err, os.ErrNotExist)
			}
		})
	}
}

func TestVerifyBootstrapPartialModules(t *testing.T) {
	for _, scenario := range []string{"owned LNet only", "different build", "different version same srcversion", "unreadable identity", "unrecorded module", "inconsistent proc and sysfs"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			procModules, moduleDir := filepath.Join(dir, "modules"), filepath.Join(dir, "sys")
			module := "lnet"
			if scenario == "unrecorded module" {
				module = "ko2iblnd"
			}
			path := filepath.Join(moduleDir, module)
			require.NoError(t, os.MkdirAll(path, 0o700))
			require.NoError(t, os.WriteFile(procModules, []byte(module+" 65536 0 - Live 0\n"), 0o600))
			srcVersion, version := "AABBCC", "2.17.0_target"
			if scenario == "different build" {
				srcVersion = "DDEEFF"
			}
			if scenario == "different version same srcversion" {
				version = "2.17.0_other"
			}
			if scenario != "unreadable identity" {
				require.NoError(t, os.WriteFile(filepath.Join(path, "srcversion"), []byte(srcVersion), 0o600))
			}
			require.NoError(t, os.WriteFile(filepath.Join(path, "version"), []byte(version), 0o600))
			if scenario == "inconsistent proc and sysfs" {
				require.NoError(t, os.Remove(filepath.Join(path, "version")))
				require.NoError(t, os.Remove(filepath.Join(path, "srcversion")))
				require.NoError(t, os.Remove(path))
			}
			expected := testBootstrapState("identity", "2.17.0_target").Modules
			err := verifyBootstrapModules(expected, procModules, moduleDir)
			if scenario == "owned LNet only" {
				require.NoError(t, err, "missing Lustre is precisely the recoverable partial-bootstrap case")
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestBootstrapPackageSnapshot(t *testing.T) {
	for _, scenario := range []string{"matching", "wrong kernel", "missing build identity"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			target := "2.17.0_target"
			kernel, err := os.ReadFile("/proc/sys/kernel/osrelease")
			require.NoError(t, err)
			root, err := os.OpenRoot(dir)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, root.Close()) })
			cache := filepath.Join("packages", target, strings.TrimSpace(string(kernel)))
			require.NoError(t, root.MkdirAll(cache, 0o700))
			require.NoError(t, root.WriteFile(filepath.Join(cache, "SHA256SUMS"), []byte("original artifacts\n"), 0o600))
			build := "AABBCC"
			if scenario == "missing build identity" {
				build = ""
			}
			vermagic := strings.TrimSpace(string(kernel))
			if scenario == "wrong kernel" {
				vermagic = "wrong-kernel"
			}
			script := "#!/bin/sh\ncase \"$1\" in lnet|ksocklnd|mgc|lustre) ;; *) exit 1 ;; esac\n" +
				"printf '%s\\n' 'version: " + target + "' 'srcversion: " + build + "' 'vermagic: " + vermagic + " SMP'\n"
			require.NoError(t, root.WriteFile("modinfo", []byte(script), 0o600))
			require.NoError(t, root.Chmod("modinfo", 0o700))
			t.Setenv("PATH", dir)
			state, err := snapshotClientBootstrap(t.Context(), dir, "this Pod and boot", target)
			if scenario != "matching" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.NoError(t, root.WriteFile(filepath.Join(cache, "SHA256SUMS"), []byte("different artifacts\n"), 0o600))
			digest, err := bootstrapPackageDigest(dir, target)
			require.NoError(t, err)
			assert.NotEqual(t, state.PackageDigest, digest, "resume must pin the original artifacts, not just a version label")
		})
	}
}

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
