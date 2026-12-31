/*
Copyright 2026 The Tekton Authors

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

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	watcherlogs "github.com/tektoncd/results/pkg/watcher/logs"
	v1alpha2pb "github.com/tektoncd/results/proto/v1alpha2/results_go_proto"
	"google.golang.org/grpc"
	grpcbackoff "google.golang.org/grpc/backoff"
	"google.golang.org/grpc/balancer/roundrobin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/util/wait"
	"knative.dev/pkg/controller"
	"knative.dev/pkg/observability/resource"
)

func TestObservabilityResource(t *testing.T) {
	t.Setenv("SYSTEM_NAMESPACE", "tekton-pipelines")
	t.Setenv("OTEL_SERVICE_NAME", "")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")

	got := resource.Default("tekton-results-watcher")
	if got.SchemaURL() == "" {
		t.Fatal("observability resource has no schema URL")
	}
	for _, attr := range got.Attributes() {
		if string(attr.Key) == "service.name" && attr.Value.AsString() == "tekton-results-watcher" {
			return
		}
	}
	t.Error("observability resource is missing the watcher service name")
}

func TestResyncPeriodDefault(t *testing.T) {
	if *resyncPeriod != controller.DefaultResyncPeriod {
		t.Errorf("resync_period default = %v, want %v", *resyncPeriod, controller.DefaultResyncPeriod)
	}
	if *resyncPeriod != 10*time.Hour {
		t.Errorf("resync_period default = %v, want 10h", *resyncPeriod)
	}
}

func TestDefaultServiceConfig(t *testing.T) {
	var config struct {
		LoadBalancingConfig []map[string]interface{} `json:"loadBalancingConfig"`
	}

	if err := json.Unmarshal([]byte(defaultServiceConfig), &config); err != nil {
		t.Fatalf("defaultServiceConfig is not valid JSON: %v", err)
	}

	if len(config.LoadBalancingConfig) == 0 {
		t.Fatal("defaultServiceConfig must contain at least one load balancing policy")
	}

	foundRoundRobin := false
	for _, policy := range config.LoadBalancingConfig {
		if _, ok := policy[roundrobin.Name]; ok {
			foundRoundRobin = true
			break
		}
	}

	if !foundRoundRobin {
		t.Errorf("defaultServiceConfig must include the round_robin load balancing policy, got: %v", config.LoadBalancingConfig)
	}
}

func TestWithResyncPeriod(t *testing.T) {
	tests := []struct {
		name    string
		period  time.Duration
		wantErr bool
	}{
		{name: "default", period: controller.DefaultResyncPeriod},
		{name: "positive override", period: 30 * time.Minute},
		{name: "zero disables resync", period: 0},
		{name: "negative rejected", period: -time.Second, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, err := withResyncPeriod(context.Background(), tc.period)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("withResyncPeriod(%v) error = nil, want error", tc.period)
				}
				return
			}
			if err != nil {
				t.Fatalf("withResyncPeriod(%v) unexpected error: %v", tc.period, err)
			}
			if got := controller.GetResyncPeriod(ctx); got != tc.period {
				t.Errorf("GetResyncPeriod() = %v, want %v", got, tc.period)
			}
		})
	}
}

func TestWithLogsClientRetriesTransientFailure(t *testing.T) {
	tests := []struct {
		name string
		code codes.Code
	}{
		{name: "unavailable", code: codes.Unavailable},
		{name: "deadline exceeded", code: codes.DeadlineExceeded},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			type contextKey struct{}
			wantValue := "logs client installed"
			attempts := 0
			inject := func(ctx context.Context, _ *grpc.ClientConn) (context.Context, error) {
				attempts++
				if attempts < 3 {
					return ctx, status.Error(tc.code, "temporary discovery failure")
				}
				return context.WithValue(ctx, contextKey{}, wantValue), nil
			}

			gotCtx, err := withLogsClient(context.Background(), nil, inject, wait.Backoff{})
			if err != nil {
				t.Fatalf("withLogsClient() unexpected error: %v", err)
			}
			if attempts != 3 {
				t.Errorf("withLogsClient() attempts = %d, want 3", attempts)
			}
			if got := gotCtx.Value(contextKey{}); got != wantValue {
				t.Errorf("withLogsClient() context value = %v, want %q", got, wantValue)
			}
		})
	}
}

func TestWithLogsClientDoesNotRetryNonTransientFailure(t *testing.T) {
	tests := []struct {
		name string
		code codes.Code
	}{
		{name: "permission denied", code: codes.PermissionDenied},
		{name: "unauthenticated", code: codes.Unauthenticated},
		{name: "unimplemented", code: codes.Unimplemented},
		{name: "invalid argument", code: codes.InvalidArgument},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			attempts := 0
			inject := func(ctx context.Context, _ *grpc.ClientConn) (context.Context, error) {
				attempts++
				return ctx, status.Error(tc.code, "non-transient discovery failure")
			}

			_, err := withLogsClient(context.Background(), nil, inject, wait.Backoff{})
			if got := status.Code(err); got != tc.code {
				t.Fatalf("withLogsClient() status code = %v, want %v (error: %v)", got, tc.code, err)
			}
			if attempts != 1 {
				t.Errorf("withLogsClient() attempts = %d, want 1", attempts)
			}
		})
	}
}

func TestWithLogsClientDoesNotRetryMissingService(t *testing.T) {
	attempts := 0
	inject := func(ctx context.Context, _ *grpc.ClientConn) (context.Context, error) {
		attempts++
		return ctx, watcherlogs.ErrLogsServiceNotEnabled
	}

	_, err := withLogsClient(context.Background(), nil, inject, wait.Backoff{})
	if !errors.Is(err, watcherlogs.ErrLogsServiceNotEnabled) {
		t.Fatalf("withLogsClient() error = %v, want %v", err, watcherlogs.ErrLogsServiceNotEnabled)
	}
	if attempts != 1 {
		t.Errorf("withLogsClient() attempts = %d, want 1", attempts)
	}
}

func TestWithLogsClientStopsWhenContextCanceled(t *testing.T) {
	baseCtx, cancel := context.WithCancel(context.Background())
	ctx := &errObservedContext{
		Context:  baseCtx,
		observed: make(chan struct{}),
	}
	attempts := 0
	inject := func(ctx context.Context, _ *grpc.ClientConn) (context.Context, error) {
		attempts++
		return ctx, status.Error(codes.Unavailable, "API unavailable")
	}

	result := make(chan error, 1)
	go func() {
		_, err := withLogsClient(ctx, nil, inject, wait.Backoff{Duration: time.Hour})
		result <- err
	}()

	select {
	case <-ctx.observed:
	case <-time.After(time.Second):
		t.Fatal("withLogsClient() did not enter backoff")
	}
	cancel()

	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("withLogsClient() error = %v, want %v", err, context.Canceled)
		}
	case <-time.After(time.Second):
		t.Fatal("withLogsClient() did not stop promptly after cancellation")
	}

	if attempts != 1 {
		t.Errorf("withLogsClient() attempts = %d, want 1", attempts)
	}
}

func TestDiscoverLogsClientUpdatesProvider(t *testing.T) {
	ctx, provider := watcherlogs.WithClientProvider(context.Background())
	if !provider.Pending() {
		t.Fatal("ClientProvider.Pending() = false, want true before discovery resolves")
	}
	want := v1alpha2pb.NewLogsClient(nil)
	inject := func(ctx context.Context, _ *grpc.ClientConn) (context.Context, error) {
		return context.WithValue(ctx, watcherlogs.Key{}, want), nil
	}

	discoverLogsClient(ctx, nil, provider, inject, wait.Backoff{})
	if provider.Pending() {
		t.Fatal("ClientProvider.Pending() = true, want false after discovery succeeds")
	}
	if got := provider.Get(); got != want {
		t.Fatalf("ClientProvider.Get() = %v, want %v", got, want)
	}
}

func TestDiscoverLogsClientResolvesWithoutClient(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{
			name: "Logs service not enabled",
			err:  watcherlogs.ErrLogsServiceNotEnabled,
		},
		{
			name: "non-retryable discovery failure",
			err:  status.Error(codes.PermissionDenied, "reflection denied"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, provider := watcherlogs.WithClientProvider(context.Background())
			inject := func(ctx context.Context, _ *grpc.ClientConn) (context.Context, error) {
				return ctx, tc.err
			}

			discoverLogsClient(ctx, nil, provider, inject, wait.Backoff{})
			if provider.Pending() {
				t.Fatal("ClientProvider.Pending() = true, want false after discovery stops")
			}
			if got := provider.Get(); got != nil {
				t.Fatalf("ClientProvider.Get() = %v, want nil", got)
			}
		})
	}
}

func TestWithLogsClientRecoversWhenServerBecomesAvailable(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen() error: %v", err)
	}
	t.Cleanup(func() {
		if err := listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			t.Errorf("Listener.Close() error: %v", err)
		}
	})

	server := grpc.NewServer()
	v1alpha2pb.RegisterLogsServer(server, &testLogsServer{})
	reflection.Register(server)
	t.Cleanup(server.Stop)

	initialConnectionRejected := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			initialConnectionRejected <- err
			return
		}
		initialConnectionRejected <- conn.Close()
	}()

	conn, err := grpc.NewClient(listener.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.WaitForReady(true)),
		grpc.WithConnectParams(grpc.ConnectParams{
			Backoff: grpcbackoff.Config{
				BaseDelay:  time.Millisecond,
				Multiplier: 1,
				MaxDelay:   time.Millisecond,
			},
			MinConnectTimeout: time.Millisecond,
		}),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient() error: %v", err)
	}
	t.Cleanup(func() {
		if err := conn.Close(); err != nil {
			t.Errorf("ClientConn.Close() error: %v", err)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	type result struct {
		ctx context.Context
		err error
	}
	var attempts atomic.Int32
	firstRetryableFailure := make(chan struct{})
	var firstRetryableFailureOnce sync.Once
	inject := func(ctx context.Context, conn *grpc.ClientConn) (context.Context, error) {
		attempts.Add(1)
		logsCtx, err := watcherlogs.WithContext(ctx, conn)
		if code := status.Code(err); code == codes.Unavailable || code == codes.DeadlineExceeded {
			firstRetryableFailureOnce.Do(func() {
				close(firstRetryableFailure)
			})
		}
		return logsCtx, err
	}
	resultCh := make(chan result, 1)
	go func() {
		logsCtx, err := withLogsClient(ctx, conn, inject, wait.Backoff{Duration: time.Millisecond})
		resultCh <- result{ctx: logsCtx, err: err}
	}()

	select {
	case <-firstRetryableFailure:
	case <-ctx.Done():
		t.Fatalf("watcher did not observe the initial server outage: %v", ctx.Err())
	}
	if err := <-initialConnectionRejected; err != nil {
		t.Fatalf("failed to simulate initial server outage: %v", err)
	}
	go func() {
		if err := server.Serve(listener); err != nil {
			return
		}
	}()

	select {
	case got := <-resultCh:
		if got.err != nil {
			t.Fatalf("withLogsClient() unexpected error after server recovery: %v", got.err)
		}
		if watcherlogs.Get(got.ctx) == nil {
			t.Fatal("withLogsClient() did not install the Logs client after server recovery")
		}
		if got := attempts.Load(); got < 2 {
			t.Fatalf("withLogsClient() attempts = %d, want at least 2", got)
		}
	case <-ctx.Done():
		t.Fatalf("withLogsClient() did not recover: %v", ctx.Err())
	}
}

type errObservedContext struct {
	context.Context
	observed chan struct{}
	once     sync.Once
}

func (c *errObservedContext) Err() error {
	err := c.Context.Err()
	if err == nil {
		c.once.Do(func() {
			close(c.observed)
		})
	}
	return err
}

type testLogsServer struct {
	v1alpha2pb.UnimplementedLogsServer
}
