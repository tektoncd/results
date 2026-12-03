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

// Package apiclient constructs the authenticated clients shared by the
// performance benchmark and its compliance suite.
package apiclient

import (
	"errors"
	"fmt"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"k8s.io/client-go/transport"

	"github.com/tektoncd/results/test/e2e/client"
)

// Clients bundles the public API transports used by the test tools.
type Clients struct {
	GRPC client.GRPCClient
	REST client.RESTClient
}

// Close releases REST idle connections and shuts down the gRPC client.
func (c *Clients) Close() error {
	c.REST.CloseIdleConnections()
	return c.GRPC.Close()
}

// Config locates and authenticates against the deployed API server.
type Config struct {
	ServerAddress string
	ServerName    string
	CertFile      string
	TokenFile     string
}

// New constructs authenticated gRPC and REST clients from cfg. CertFile is
// required because the test tools never skip TLS verification.
func New(cfg Config) (*Clients, error) {
	if cfg.CertFile == "" {
		return nil, fmt.Errorf("TLS verification failed: %w", errors.New("TLS certificate not found"))
	}

	creds, err := credentials.NewClientTLSFromFile(cfg.CertFile, cfg.ServerName)
	if err != nil {
		return nil, fmt.Errorf("loading TLS cert %q: %w", cfg.CertFile, err)
	}

	callOptions := []grpc.CallOption{
		grpc.PerRPCCredentials(&client.CustomCredentials{
			TokenSource:         transport.NewCachedFileTokenSource(cfg.TokenFile),
			ImpersonationConfig: &transport.ImpersonationConfig{},
		}),
		grpc.MaxCallRecvMsgSize(100 * 1024 * 1024),
	}
	grpcOptions := []grpc.DialOption{
		grpc.WithDefaultCallOptions(callOptions...),
		grpc.WithTransportCredentials(creds),
	}
	gc, err := client.NewGRPCClient(cfg.ServerAddress, grpcOptions...)
	if err != nil {
		return nil, fmt.Errorf("creating gRPC client: %w", err)
	}

	restConfig := &transport.Config{
		TLS: transport.TLSConfig{
			CAFile:     cfg.CertFile,
			ServerName: cfg.ServerName,
		},
		BearerTokenFile: cfg.TokenFile,
	}
	rc, err := client.NewRESTClient(cfg.ServerAddress, client.WithConfig(restConfig))
	if err != nil {
		_ = gc.Close()
		return nil, fmt.Errorf("creating REST client: %w", err)
	}

	return &Clients{GRPC: gc, REST: rc}, nil
}
