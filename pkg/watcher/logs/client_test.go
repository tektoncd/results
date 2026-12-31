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

package logs

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	v1alpha2pb "github.com/tektoncd/results/proto/v1alpha2/results_go_proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	reflectionv1 "google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/testing/protocmp"
)

type reflectionServer struct {
	reflectionv1.UnimplementedServerReflectionServer
	response            *reflectionv1.ServerReflectionResponse
	err                 error
	waitForCancellation bool
	contextCanceled     chan struct{}
}

func (s *reflectionServer) ServerReflectionInfo(stream grpc.BidiStreamingServer[reflectionv1.ServerReflectionRequest, reflectionv1.ServerReflectionResponse]) error {
	if _, err := stream.Recv(); err != nil {
		return err
	}
	if s.err != nil {
		return s.err
	}
	if s.waitForCancellation {
		<-stream.Context().Done()
		return stream.Context().Err()
	}
	if err := stream.Send(s.response); err != nil {
		return err
	}
	if s.contextCanceled != nil {
		<-stream.Context().Done()
		close(s.contextCanceled)
	}
	return nil
}

func TestWithContext(t *testing.T) {
	tests := []struct {
		name       string
		server     *reflectionServer
		wantClient bool
		wantErr    error
		wantCode   codes.Code
	}{
		{
			name: "logs service available",
			server: &reflectionServer{response: listServicesResponse(
				"tekton.results.v1alpha2.Results",
				logsServiceName,
			)},
			wantClient: true,
		},
		{
			name: "logs service absent",
			server: &reflectionServer{response: listServicesResponse(
				"tekton.results.v1alpha2.Results",
			)},
			wantErr: ErrLogsServiceNotEnabled,
		},
		{
			name: "reflection RPC unavailable",
			server: &reflectionServer{
				err: status.Error(codes.Unavailable, "temporary outage"),
			},
			wantCode: codes.Unavailable,
		},
		{
			name: "reflection error response",
			server: &reflectionServer{response: &reflectionv1.ServerReflectionResponse{
				MessageResponse: &reflectionv1.ServerReflectionResponse_ErrorResponse{
					ErrorResponse: &reflectionv1.ErrorResponse{
						ErrorCode:    int32(codes.Unavailable),
						ErrorMessage: "temporary outage",
					},
				},
			}},
			wantCode: codes.Unavailable,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			conn := newReflectionClientConn(t, tc.server)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			gotCtx, err := WithContext(ctx, conn)
			switch {
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("WithContext() error = %v, want %v", err, tc.wantErr)
				}
			case tc.wantCode != codes.OK:
				if got := status.Code(err); got != tc.wantCode {
					t.Fatalf("WithContext() status code = %v, want %v (error: %v)", got, tc.wantCode, err)
				}
				if errors.Is(err, ErrLogsServiceNotEnabled) {
					t.Fatalf("WithContext() error = %v, must not be classified as missing Logs service", err)
				}
			default:
				if err != nil {
					t.Fatalf("WithContext() unexpected error: %v", err)
				}
			}

			if got := gotCtx.Value(Key{}) != nil; got != tc.wantClient {
				t.Errorf("WithContext() installed Logs client = %t, want %t", got, tc.wantClient)
			}
		})
	}
}

func TestClientProvider(t *testing.T) {
	ctx, provider := WithClientProvider(context.Background())
	if got := ClientProviderFromContext(ctx); got != provider {
		t.Fatalf("ClientProviderFromContext() = %p, want %p", got, provider)
	}
	if !provider.Pending() {
		t.Fatal("ClientProvider.Pending() = false, want true before discovery resolves")
	}
	if got := provider.Get(); got != nil {
		t.Fatalf("ClientProvider.Get() = %v, want nil", got)
	}

	want := v1alpha2pb.NewLogsClient(nil)
	provider.Resolve(want)
	if provider.Pending() {
		t.Fatal("ClientProvider.Pending() = true, want false after discovery resolves")
	}
	if got := provider.Get(); got != want {
		t.Fatalf("ClientProvider.Get() = %v, want %v", got, want)
	}
}

func TestClientProviderFromContextAdaptsDirectClient(t *testing.T) {
	want := v1alpha2pb.NewLogsClient(nil)
	ctx := context.WithValue(context.Background(), Key{}, want)

	provider := ClientProviderFromContext(ctx)
	if provider == nil {
		t.Fatal("ClientProviderFromContext() = nil, want a provider for the direct Logs client")
	}
	if provider.Pending() {
		t.Fatal("ClientProvider.Pending() = true, want false for an existing Logs client")
	}
	if got := provider.Get(); got != want {
		t.Fatalf("ClientProvider.Get() = %v, want %v", got, want)
	}
}

func TestClientProviderResolveWithoutClient(t *testing.T) {
	_, provider := WithClientProvider(context.Background())
	provider.Resolve(nil)

	if provider.Pending() {
		t.Fatal("ClientProvider.Pending() = true, want false after discovery resolves without Logs support")
	}
	if got := provider.Get(); got != nil {
		t.Fatalf("ClientProvider.Get() = %v, want nil", got)
	}
}

func TestWithContextTimesOutDiscoveryAttempt(t *testing.T) {
	conn := newReflectionClientConn(t, &reflectionServer{waitForCancellation: true})

	_, err := withContext(context.Background(), conn, 50*time.Millisecond)
	if got := status.Code(err); got != codes.DeadlineExceeded {
		t.Fatalf("withContext() status code = %v, want %v (error: %v)", got, codes.DeadlineExceeded, err)
	}
}

func TestWithContextDoesNotWaitForConnection(t *testing.T) {
	conn, err := grpc.NewClient("passthrough:///unavailable",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return nil, errors.New("connection unavailable")
		}),
		grpc.WithDefaultCallOptions(grpc.WaitForReady(true)),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient() error: %v", err)
	}
	t.Cleanup(func() {
		if err := conn.Close(); err != nil {
			t.Errorf("ClientConn.Close() error: %v", err)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err = WithContext(ctx, conn)
	if got := status.Code(err); got != codes.Unavailable {
		t.Fatalf("WithContext() status code = %v, want %v (error: %v)", got, codes.Unavailable, err)
	}
	if errors.Is(err, ErrLogsServiceNotEnabled) {
		t.Fatalf("WithContext() error = %v, must not be classified as missing Logs service", err)
	}
}

func TestWithContextClosesDiscoveryStream(t *testing.T) {
	contextCanceled := make(chan struct{})
	conn := newReflectionClientConn(t, &reflectionServer{
		response:        listServicesResponse(logsServiceName),
		contextCanceled: contextCanceled,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := WithContext(ctx, conn); err != nil {
		t.Fatalf("WithContext() unexpected error: %v", err)
	}

	select {
	case <-contextCanceled:
	case <-time.After(time.Second):
		t.Fatal("WithContext() did not close the reflection discovery stream")
	}
}

func TestDiscoverServicesHandlesStreamClosure(t *testing.T) {
	tests := []struct {
		name         string
		stream       *fakeReflectionStream
		wantResponse *reflectionv1.ServerReflectionResponse
		wantCode     codes.Code
	}{
		{
			name: "returns stream status",
			stream: &fakeReflectionStream{
				sendErr: io.EOF,
				recvErr: status.Error(codes.Unavailable, "stream closed during API rollout"),
			},
			wantCode: codes.Unavailable,
		},
		{
			name: "clean close before response is unavailable",
			stream: &fakeReflectionStream{
				sendErr: io.EOF,
				recvErr: io.EOF,
			},
			wantCode: codes.Unavailable,
		},
		{
			name:         "returns response received before close",
			stream:       &fakeReflectionStream{sendErr: io.EOF, response: listServicesResponse(logsServiceName)},
			wantResponse: listServicesResponse(logsServiceName),
			wantCode:     codes.OK,
		},
		{
			name: "clean close after send is unavailable",
			stream: &fakeReflectionStream{
				recvErr: io.EOF,
			},
			wantCode: codes.Unavailable,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			response, err := discoverServices(tc.stream)
			if got := status.Code(err); got != tc.wantCode {
				t.Fatalf("discoverServices() status code = %v, want %v (error: %v)", got, tc.wantCode, err)
			}
			if diff := cmp.Diff(tc.wantResponse, response, protocmp.Transform()); diff != "" {
				t.Errorf("discoverServices() response diff (-want +got):\n%s", diff)
			}
			if tc.stream.recvCalls != 1 {
				t.Errorf("discoverServices() Recv calls = %d, want 1", tc.stream.recvCalls)
			}
		})
	}
}

type fakeReflectionStream struct {
	response  *reflectionv1.ServerReflectionResponse
	sendErr   error
	recvErr   error
	recvCalls int
}

func (s *fakeReflectionStream) Send(*reflectionv1.ServerReflectionRequest) error {
	return s.sendErr
}

func (s *fakeReflectionStream) Recv() (*reflectionv1.ServerReflectionResponse, error) {
	s.recvCalls++
	return s.response, s.recvErr
}

func listServicesResponse(names ...string) *reflectionv1.ServerReflectionResponse {
	services := make([]*reflectionv1.ServiceResponse, 0, len(names))
	for _, name := range names {
		services = append(services, &reflectionv1.ServiceResponse{Name: name})
	}
	return &reflectionv1.ServerReflectionResponse{
		MessageResponse: &reflectionv1.ServerReflectionResponse_ListServicesResponse{
			ListServicesResponse: &reflectionv1.ListServiceResponse{Service: services},
		},
	}
}

func newReflectionClientConn(t *testing.T, reflectionServer reflectionv1.ServerReflectionServer) *grpc.ClientConn {
	t.Helper()

	listener := newPipeListener()
	server := grpc.NewServer()
	reflectionv1.RegisterServerReflectionServer(server, reflectionServer)
	go func() {
		if err := server.Serve(listener); err != nil {
			return
		}
	}()
	t.Cleanup(server.Stop)

	conn, err := grpc.NewClient("passthrough:///reflection",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(listener.DialContext),
		grpc.WithDefaultCallOptions(grpc.WaitForReady(true)),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient() error: %v", err)
	}
	t.Cleanup(func() {
		if err := conn.Close(); err != nil {
			t.Errorf("ClientConn.Close() error: %v", err)
		}
	})
	return conn
}

type pipeListener struct {
	connections chan net.Conn
	done        chan struct{}
	closeOnce   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{
		connections: make(chan net.Conn),
		done:        make(chan struct{}),
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.connections:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.closeOnce.Do(func() {
		close(l.done)
	})
	return nil
}

func (l *pipeListener) Addr() net.Addr {
	return pipeAddr("reflection")
}

func (l *pipeListener) DialContext(ctx context.Context, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.connections <- server:
		return client, nil
	case <-ctx.Done():
		_ = client.Close()
		_ = server.Close()
		return nil, ctx.Err()
	case <-l.done:
		_ = client.Close()
		_ = server.Close()
		return nil, net.ErrClosed
	}
}

type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return string(a) }
