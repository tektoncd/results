// Package logs provides log streaming utilities for the watcher.
package logs

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	v1alpha2pb "github.com/tektoncd/results/proto/v1alpha2/results_go_proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	reflectionv1 "google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"
	"knative.dev/pkg/logging"
)

// Key is key to store LogsClient in the context
type Key struct{}

const (
	logsServiceName      = "tekton.results.v1alpha2.Logs"
	logsDiscoveryTimeout = 10 * time.Second
)

// ErrLogsServiceNotEnabled indicates that server reflection completed
// successfully but the Logs service was not registered.
var ErrLogsServiceNotEnabled = errors.New("logs service not enabled in server")

type clientProviderKey struct{}

// ClientProvider holds the Logs client discovered by the watcher.
type ClientProvider struct {
	mu       sync.RWMutex
	client   v1alpha2pb.LogsClient
	resolved bool
}

// WithClientProvider adds a Logs client provider with discovery initially pending
// to the context.
func WithClientProvider(ctx context.Context) (context.Context, *ClientProvider) {
	provider := &ClientProvider{}
	return context.WithValue(ctx, clientProviderKey{}, provider), provider
}

// ClientProviderFromContext returns the Logs client provider from the context.
func ClientProviderFromContext(ctx context.Context) *ClientProvider {
	provider, _ := ctx.Value(clientProviderKey{}).(*ClientProvider)
	if provider != nil {
		return provider
	}

	// Preserve support for contexts initialized directly by WithContext. This is
	// used by callers that construct watcher controllers outside the main binary.
	client, _ := ctx.Value(Key{}).(v1alpha2pb.LogsClient)
	if client == nil {
		return nil
	}
	return &ClientProvider{client: client, resolved: true}
}

// Resolve completes Logs API discovery and updates the client returned by the
// provider. A nil client means discovery completed with Logs disabled.
func (p *ClientProvider) Resolve(client v1alpha2pb.LogsClient) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.client = client
	p.resolved = true
}

// Get returns the currently available Logs client.
func (p *ClientProvider) Get() v1alpha2pb.LogsClient {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.client
}

// Pending reports whether Logs API discovery is still in progress.
func (p *ClientProvider) Pending() bool {
	if p == nil {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return !p.resolved
}

// WithContext includes the Logs client to the context.
func WithContext(ctx context.Context, conn *grpc.ClientConn) (context.Context, error) {
	return withContext(ctx, conn, logsDiscoveryTimeout)
}

func withContext(ctx context.Context, conn *grpc.ClientConn, timeout time.Duration) (context.Context, error) {
	discoveryCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	reflectionInfo, err := reflectionv1.NewServerReflectionClient(conn).ServerReflectionInfo(discoveryCtx, grpc.WaitForReady(false))
	if err != nil {
		return ctx, err
	}
	defer func() {
		_ = reflectionInfo.CloseSend()
	}()

	response, err := discoverServices(reflectionInfo)
	if err != nil {
		return ctx, err
	}
	if reflectionErr := response.GetErrorResponse(); reflectionErr != nil {
		code := codes.Unknown
		if reflectionErr.ErrorCode > int32(codes.OK) && reflectionErr.ErrorCode <= int32(codes.Unauthenticated) {
			code = codes.Code(reflectionErr.ErrorCode)
		}
		return ctx, status.Error(code, reflectionErr.ErrorMessage)
	}
	services := response.GetListServicesResponse()
	if services == nil {
		return ctx, errors.New("server reflection response did not include a service list")
	}
	for _, service := range services.GetService() {
		if service.Name == logsServiceName {
			return context.WithValue(ctx, Key{}, v1alpha2pb.NewLogsClient(conn)), nil
		}
	}
	return ctx, ErrLogsServiceNotEnabled
}

type reflectionStream interface {
	Send(*reflectionv1.ServerReflectionRequest) error
	Recv() (*reflectionv1.ServerReflectionResponse, error)
}

func discoverServices(stream reflectionStream) (*reflectionv1.ServerReflectionResponse, error) {
	err := stream.Send(&reflectionv1.ServerReflectionRequest{
		MessageRequest: &reflectionv1.ServerReflectionRequest_ListServices{
			ListServices: "*",
		},
	})
	if err != nil {
		if errors.Is(err, io.EOF) {
			response, recvErr := stream.Recv()
			switch {
			case recvErr == nil:
				return response, nil
			case errors.Is(recvErr, io.EOF):
				return nil, status.Error(codes.Unavailable, "server closed reflection stream before responding")
			default:
				return nil, recvErr
			}
		}
		return nil, err
	}

	response, err := stream.Recv()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, status.Error(codes.Unavailable, "server closed reflection stream before responding")
		}
		return nil, err
	}
	return response, nil
}

// Get extracts the Logs client from the context.
func Get(ctx context.Context) v1alpha2pb.LogsClient {
	untyped := ctx.Value(Key{})
	if untyped == nil {
		logging.FromContext(ctx).Info(
			"Unable to fetch Logs Client from context, either disabled from config or disabled from server side")
		return nil
	}
	return untyped.(v1alpha2pb.LogsClient)
}
