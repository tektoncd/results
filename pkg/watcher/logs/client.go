// Package logs provides log streaming utilities for the watcher.
package logs

import (
	"context"
	"errors"
	"io"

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
	logsServiceName = "tekton.results.v1alpha2.Logs"
)

// ErrLogsServiceNotEnabled indicates that server reflection completed
// successfully but the Logs service was not registered.
var ErrLogsServiceNotEnabled = errors.New("logs service not enabled in server")

// WithContext includes the Logs client to the context.
func WithContext(ctx context.Context, conn *grpc.ClientConn) (context.Context, error) {
	discoveryCtx, cancel := context.WithCancel(ctx)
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
		return ctx, errors.New("server reflection error: " + reflectionErr.ErrorMessage)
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
