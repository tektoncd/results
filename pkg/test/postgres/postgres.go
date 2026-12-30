//go:build e2e

// Copyright 2026 The Tekton Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package postgres provides an exclusive PostgreSQL instance for destructive
// tests in the Results Kind cluster.
package postgres

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	namespace = "results-disposable-postgres"
	pod       = "pod/tekton-results-postgres-0"
)

// Instance is valid for the lifetime of its test.
type Instance struct {
	Password    string
	kubeContext string
	port        int
}

// Start provisions a fresh database and registers cleanup. Run tests using
// this helper serially. A fixed namespace makes a second owner fail safely.
func Start(t *testing.T) *Instance {
	t.Helper()
	cluster := os.Getenv("KIND_CLUSTER_NAME")
	if cluster == "" {
		t.Fatal("set KIND_CLUSTER_NAME to the Results e2e cluster")
	}
	p := &Instance{Password: rand.Text(), kubeContext: "kind-" + cluster}
	root, err := exec.CommandContext(t.Context(), "git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Fatal(err)
	}
	overlay := filepath.Join(strings.TrimSpace(string(root)), "test/e2e/disposable-postgres")
	p.run(t, "", "create", "namespace", namespace)
	// Never adopt or delete another test's namespace if creation failed.
	t.Cleanup(func() {
		p.run(t, "", "delete", "namespace", namespace, "--timeout=90s")
	})
	p.run(t, p.Password, "create", "secret", "generic", "tekton-results-postgres",
		"--from-literal=POSTGRES_USER=postgres", "--from-file=POSTGRES_PASSWORD=/dev/stdin")
	p.run(t, "", "apply", "-k", overlay)
	p.forward(t)
	return p
}

// DSN returns the current endpoint for a role using the instance password.
func (p *Instance) DSN(user string) string {
	return fmt.Sprintf("host=127.0.0.1 port=%d dbname=postgres user=%s password=%s sslmode=disable", p.port, user, p.Password)
}

// Restart replaces only the disposable pod, preserving its data. Call DSN
// again afterwards because the old port-forward ends with the old pod.
func (p *Instance) Restart(t *testing.T) {
	t.Helper()
	// The test deliberately keeps a writer open across shutdown.
	p.run(t, "", "delete", pod, "--grace-period=5", "--timeout=90s")
	p.forward(t)
}

func (p *Instance) command(ctx context.Context, args ...string) *exec.Cmd {
	// #nosec G204 -- Only this fixture supplies kubectl subcommands and flags.
	return exec.CommandContext(ctx, "kubectl", append([]string{"--context", p.kubeContext, "-n", namespace}, args...)...)
}

func (p *Instance) run(t *testing.T, input string, args ...string) {
	t.Helper()
	// The test context is cancelled before cleanup callbacks run.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 2*time.Minute)
	defer cancel()
	cmd := p.command(ctx, args...)
	cmd.Stdin = strings.NewReader(input)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("kubectl %v: %v: %s", args, err, out)
	}
}

func (p *Instance) forward(t *testing.T) {
	t.Helper()
	p.run(t, "", "wait", "--for=create", "--for=condition=Ready", "--timeout=90s", pod)
	cmd := p.command(t.Context(), "port-forward", "--address=127.0.0.1", pod, ":5432")
	// Losing the old port-forward on restart is expected. Preserve stderr
	// for diagnostics if the test fails.
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ready := make(chan int, 1)
	go func() {
		defer close(ready)
		scanner := bufio.NewScanner(out)
		for scanner.Scan() {
			var port int
			if _, err := fmt.Sscanf(scanner.Text(), "Forwarding from 127.0.0.1:%d", &port); err == nil {
				ready <- port
			}
		}
	}()
	t.Cleanup(func() {
		_ = cmd.Wait()
		if t.Failed() && stderr.Len() > 0 {
			t.Logf("port-forward: %s", stderr.String())
		}
	})
	select {
	case port := <-ready:
		if port == 0 {
			t.Fatal("PostgreSQL port-forward exited before becoming ready")
		}
		p.port = port
	case <-time.After(20 * time.Second):
		t.Fatal("timed out starting PostgreSQL port-forward")
	}
}
