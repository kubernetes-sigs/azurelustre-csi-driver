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
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/pborman/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog/v2"
)

const (
	clientStartupDirEnv = "AZURELUSTRE_NODE_STARTUP_DIR"
	clientStartupDir    = "/run/azurelustre-startup"
	clientRuntimeMaxAge = 90 * time.Second
)

type clientRuntimeObservation struct {
	loaded string
	at     time.Time
}

type clientStartup struct {
	dir, identity string
	supported     map[string]bool
	ready         atomic.Pointer[clientRuntimeObservation]
	readFile      func(string) ([]byte, error)
	install       func(context.Context) error
	probe         func(context.Context) error
	onReady       func()
	retryDelay    time.Duration
	probeInterval time.Duration
}

func newClientStartup(dir, desired string, compatible []string) (*clientStartup, error) {
	if dir != clientStartupDir {
		return nil, errors.New("client startup requires the private /run/azurelustre-startup volume")
	}
	info, err := os.Stat(clientStartupDir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("client startup path is not a directory")
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return nil, err
	}
	bootID, podUID := strings.TrimSpace(string(boot)), os.Getenv("POD_UID")
	return newClientStartupState(dir, desired, compatible, bootID, podUID)
}

func newClientStartupState(dir, desired string, compatible []string, bootID, podUID string) (*clientStartup, error) {
	if uuid.Parse(bootID) == nil || uuid.Parse(podUID) == nil || desired == "" {
		return nil, errors.New("client startup requires boot, Pod and desired-client identities")
	}
	s := &clientStartup{
		dir:           dir,
		identity:      bootID + " " + podUID + " " + desired,
		supported:     map[string]bool{desired: true},
		readFile:      os.ReadFile,
		retryDelay:    time.Minute,
		probeInterval: 5 * time.Second,
		install: func(ctx context.Context) error {
			cmd := exec.CommandContext(ctx, "/app/start.sh")
			cmd.Env = append(os.Environ(), "AZURELUSTRE_CSI_ROLE=driver-utils")
			return runClientStartupCommand(cmd)
		},
		probe: func(ctx context.Context) error {
			return runClientStartupCommand(exec.CommandContext(ctx, "/app/readinessProbe.sh", "--runtime"))
		},
	}
	for _, client := range compatible {
		s.supported[client] = true
	}
	return s, s.clearReady()
}

func runClientStartupCommand(cmd *exec.Cmd) error {
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 5 * time.Second
	return cmd.Run()
}

func (s *clientStartup) loadedClient() (string, error) {
	data, err := s.readFile("/sys/module/lustre/version")
	if err != nil {
		return "", err
	}
	loaded := strings.TrimSpace(string(data))
	if !s.supported[loaded] {
		return "", fmt.Errorf("resident client %q is not qualified for this driver and userspace", loaded)
	}
	return loaded, nil
}

func (s *clientStartup) clearReady() error {
	err := os.Remove(filepath.Join(s.dir, "driver-ready"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (s *clientStartup) publishReady(observation *clientRuntimeObservation) error {
	file, err := os.CreateTemp(s.dir, ".driver-ready-")
	if err != nil {
		return err
	}
	defer func() {
		if err := os.Remove(file.Name()); err != nil && !errors.Is(err, os.ErrNotExist) {
			klog.ErrorS(err, "could not remove temporary client readiness record")
		}
	}()
	_, writeErr := fmt.Fprintf(file, "%s %s %d\n", s.identity, observation.loaded, observation.at.Unix())
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), filepath.Join(s.dir, "driver-ready"))
}

func waitForClientStartup(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (s *clientStartup) run(ctx context.Context) {
	defer func() {
		s.ready.Store(nil)
		if err := s.clearReady(); err != nil {
			klog.ErrorS(err, "could not clear client readiness")
		}
	}()
	for ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, 10*time.Minute)
		err := s.install(attempt)
		cancel()
		if err == nil {
			break
		}
		klog.ErrorS(err, "Lustre userspace setup failed; CSI cleanup remains available")
		if !waitForClientStartup(ctx, s.retryDelay) {
			return
		}
	}
	lastError := ""
	for ctx.Err() == nil {
		loaded, err := s.loadedClient()
		attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
		if err == nil {
			err = s.probe(attempt)
		}
		cancel()
		if err == nil {
			after, observeErr := s.loadedClient()
			err = observeErr
			if err == nil && loaded != after {
				err = errors.New("resident client changed during the runtime probe")
			}
		}
		var observation *clientRuntimeObservation
		if err == nil && ctx.Err() == nil {
			observation = &clientRuntimeObservation{loaded: loaded, at: time.Now()}
			err = s.publishReady(observation)
		}
		if err != nil || ctx.Err() != nil {
			observation = nil
		}
		s.ready.Store(observation)
		if observation == nil {
			if clearErr := s.clearReady(); clearErr != nil {
				klog.ErrorS(clearErr, "could not clear failed client readiness")
			}
		}
		if err != nil && err.Error() != lastError {
			klog.ErrorS(err, "Lustre runtime is not ready for new mounts; cleanup remains available")
			lastError = err.Error()
		} else if err == nil {
			lastError = ""
		}
		if observation != nil && s.onReady != nil {
			s.onReady()
		}
		if !waitForClientStartup(ctx, s.probeInterval) {
			return
		}
	}
}

func (d *Driver) checkClientStartup() error {
	s := d.clientStartup
	if s == nil {
		return nil
	}
	observation := s.ready.Load()
	if observation != nil && time.Since(observation.at) >= 0 && time.Since(observation.at) <= clientRuntimeMaxAge {
		if loaded, err := s.loadedClient(); err == nil && loaded == observation.loaded {
			return nil
		}
	}
	return status.Error(codes.Unavailable, "Lustre userspace or compatible runtime is not ready; cleanup remains available")
}

func (d *Driver) startClientStartup(ctx context.Context) func() {
	if d.clientStartup == nil {
		d.removeNotReadyTaintIfNeeded()
		return func() {}
	}
	worker, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	taintRemovalStarted := false
	d.clientStartup.onReady = func() {
		if !taintRemovalStarted && d.checkClientStartup() == nil {
			d.removeNotReadyTaintIfNeeded()
			taintRemovalStarted = true
		}
	}
	go func() {
		defer close(done)
		d.clientStartup.run(worker)
	}()
	return func() { cancel(); <-done }
}
