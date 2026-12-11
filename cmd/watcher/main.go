/*
Copyright 2020 The Tekton Authors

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

// Package main provides the entry point for the Results watcher.
package main

import (
	"context"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"time"

	"github.com/tektoncd/results/pkg/watcher/logs"

	creds "github.com/tektoncd/results/pkg/watcher/grpc"
	"github.com/tektoncd/results/pkg/watcher/reconciler"
	"github.com/tektoncd/results/pkg/watcher/reconciler/customrun"
	"github.com/tektoncd/results/pkg/watcher/reconciler/pipelinerun"
	"github.com/tektoncd/results/pkg/watcher/reconciler/taskrun"
	v1alpha2pb "github.com/tektoncd/results/proto/v1alpha2/results_go_proto"
	"golang.org/x/oauth2"
	"google.golang.org/grpc"
	grpcbackoff "google.golang.org/grpc/backoff"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/credentials/oauth"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/transport"
	filteredinformerfactory "knative.dev/pkg/client/injection/kube/informers/factory/filtered"
	"knative.dev/pkg/configmap"
	"knative.dev/pkg/controller"
	"knative.dev/pkg/injection"
	"knative.dev/pkg/injection/sharedmain"
	"knative.dev/pkg/logging"
	"knative.dev/pkg/signals"
	_ "knative.dev/pkg/system/testing"
)

const (
	// Service Account token path. See https://kubernetes.io/docs/tasks/access-application-cluster/access-cluster/#accessing-the-api-from-a-pod
	// This is a fixed path which does not contain a hard-coded secret or credential
	podTokenPath             = "/var/run/secrets/kubernetes.io/serviceaccount/token" //nolint:gosec
	finalizerRequeueInterval = 10 * time.Second
	defaultServiceConfig     = `{"loadBalancingConfig":[{"round_robin":{}}]}`
)

var (
	apiAddr                      = flag.String("api_addr", "localhost:8080", "Address of API server to report to")
	authMode                     = flag.String("auth_mode", "", "Authentication mode to use when making requests. If not set, no additional credentials will be used in the request. Valid values: [google]")
	disableCRDUpdate             = flag.Bool("disable_crd_update", false, "Disables Tekton CRD annotation update on reconcile.")
	authToken                    = flag.String("token", "", "Authentication token to use in requests. If not specified, on-cluster configuration is assumed.")
	completedRunGracePeriod      = flag.Duration("completed_run_grace_period", 0, "Grace period duration before Runs should be deleted. If 0, Runs will not be deleted. If < 0, Runs will be deleted immediately.")
	threadiness                  = flag.Int("threadiness", controller.DefaultThreadsPerController, "Number of threads (Go routines) allocated to each controller")
	qps                          = flag.Float64("qps", float64(rest.DefaultQPS), "Kubernetes client QPS setting")
	burst                        = flag.Int("burst", rest.DefaultBurst, "Kubernetes client Burst setting")
	logsAPI                      = flag.Bool("logs_api", false, "Disable sending logs. If not set, the logs will be sent only if server support API for it")
	logsTimestamps               = flag.Bool("logs_timestamps", false, "Collect logs with timestamps")
	labelSelector                = flag.String("label_selector", "", "Selector (label query) to filter objects to be deleted. Matching objects must satisfy all labels requirements to be eligible for deletion")
	resyncPeriod                 = flag.Duration("resync_period", controller.DefaultResyncPeriod, "How often the informers resync, which re-enqueues every cached Run for reconciliation. 0 disables periodic resync. Defaults to the knative default of 10h.")
	requeueInterval              = flag.Duration("requeue_interval", 10*time.Minute, "How long the Watcher waits to reprocess keys on certain events (e.g. an object doesn't match the provided selectors)")
	namespace                    = flag.String("namespace", corev1.NamespaceAll, "Should the Watcher only watch a single namespace, then this value needs to be set to the namespace name otherwise leave it empty.")
	summaryLabels                = flag.String("summary_labels", "tekton.dev/pipeline", "List of Labels keys separated by comma which should be part of the summary of the result")
	summaryAnnotations           = flag.String("summary_annotations", "", "List of Annotations keys separated by comma which should be part of the summary of the result")
	checkOwner                   = flag.Bool("check_owner", true, "If enabled, owner references will be checked while deleting objects")
	updateLogTimeout             = flag.Duration("update_log_timeout", 300*time.Second, "How log the Watcher waits for the UpdateLog operation for storing logs to complete before it aborts.")
	dynamicReconcileTimeout      = flag.Duration("dynamic_reconcile_timeout", 30*time.Second, "How long the Watcher waits for the dynamic reconciler to complete before it aborts.")
	storeEvent                   = flag.Bool("store_event", false, "If enabled, events related to runs will also be stored")
	disableStoringIncompleteRuns = flag.Bool("disable_storing_incomplete_runs", false, "If enabled, Runs will not be stored until they are complete. If disabled, Runs will be initially stored upon creation and continuously upserted until after they're deleted")
	storeDeadline                = flag.Duration("store_deadline", 10*time.Minute, "How long to wait for storing the PipelineRun and TaskRun resources before aborting and clearing the finalizer in case of delete event")
	forwardBuffer                = flag.Duration("forward_buffer", 150*time.Second, "This determines duration since completion time of TaskRun to wait for forwarder to finish")
	managedByValues              = flag.String("managed_by_values", "", "Comma-separated list of additional spec.managedBy values the watcher will process. Runs with unset, empty, whitespace-only or \"tekton.dev/pipeline\" managedBy values are always accepted.")
	requiredAnnotations          = newAnnotationFlag("required_annotation", "Repeatable flag. Use \"key=value\" to require an exact match, or just \"key\" to require existence of the annotation regardless of its value. The stored annotation is always implicitly required.")
	// Retry indefinitely. Steps controls how many times the delay grows before
	// remaining at Cap; it does not limit the number of retry attempts.
	logsClientRetryBackoff = wait.Backoff{Duration: time.Second, Factor: 2, Jitter: 0.2, Steps: 6, Cap: 30 * time.Second}
)

// withResyncPeriod returns a context carrying the informer resync period.
// A period of 0 disables periodic resync; negative values are rejected.
func withResyncPeriod(ctx context.Context, period time.Duration) (context.Context, error) {
	if period < 0 {
		return ctx, fmt.Errorf("resync period must be non-negative, got %v", period)
	}
	return controller.WithResyncPeriod(ctx, period), nil
}

func main() {
	disableHighAvailability := flag.Bool("disable-ha", false, "Whether to disable high-availability functionality for this component.  This flag will be deprecated "+
		"and removed when we have promoted this feature to stable, so do not pass it without filing an "+
		"issue upstream!")
	flag.Parse()

	// Allow users to customize the number of workers used to process the
	// controller's workqueue.
	controller.DefaultThreadsPerController = *threadiness

	ctx := signals.NewContext()

	// Allow users to customize how often informers resync (and therefore how
	// often every cached object is re-enqueued).
	ctx, err := withResyncPeriod(ctx, *resyncPeriod)
	if err != nil {
		log.Fatalf("invalid -resync_period: %v", err)
	}

	ctx = filteredinformerfactory.WithSelectors(ctx, "app.kubernetes.io/name")

	conn, err := connectToAPIServer(*apiAddr, *authMode)
	if err != nil {
		log.Fatalf("did not connect: %v", err)
	}
	defer func() {
		if err := conn.Close(); err != nil {
			log.Printf("error closing connection: %v", err)
		}
	}()
	results := v1alpha2pb.NewResultsClient(conn)

	// Discover Logs API support without blocking controller and health probe startup.
	if *logsAPI {
		var logsClientProvider *logs.ClientProvider
		ctx, logsClientProvider = logs.WithClientProvider(ctx)
		go discoverLogsClient(ctx, conn, logsClientProvider, logs.WithContext, logsClientRetryBackoff)
	} else {
		log.Printf("logs disable in watcher")
	}

	cfg := &reconciler.Config{
		DisableAnnotationUpdate:      *disableCRDUpdate,
		CompletedResourceGracePeriod: *completedRunGracePeriod,
		RequeueInterval:              *requeueInterval,
		CheckOwner:                   *checkOwner,
		UpdateLogTimeout:             updateLogTimeout,
		DynamicReconcileTimeout:      dynamicReconcileTimeout,
		StoreEvent:                   *storeEvent,
		StoreDeadline:                storeDeadline,
		FinalizerRequeueInterval:     finalizerRequeueInterval,
		ForwardBuffer:                forwardBuffer,
		LogsTimestamps:               *logsTimestamps,
		SummaryLabels:                *summaryLabels,
		SummaryAnnotations:           *summaryAnnotations,
		DisableStoringIncompleteRuns: *disableStoringIncompleteRuns,
		AllowedManagedByValues:       reconciler.ParseManagedByValues(*managedByValues),
		RequiredAnnotations:          map[string]reconciler.AnnotationRequirement(*requiredAnnotations),
	}

	log.Printf("dynamic reconcile timeout %s and update log timeout is %s", cfg.DynamicReconcileTimeout.String(), cfg.UpdateLogTimeout.String())
	log.Printf("managed_by_values: %v", sets.List(cfg.AllowedManagedByValues))

	if selector := *labelSelector; selector != "" {
		if err := cfg.SetLabelSelector(selector); err != nil {
			log.Fatalf("Malformed -label_selector value: %v", err)
		}
	}
	if *disableHighAvailability {
		ctx = sharedmain.WithHADisabled(ctx)
	}

	ctors := []injection.ControllerConstructor{
		func(ctx context.Context, cmw configmap.Watcher) *controller.Impl {
			return pipelinerun.NewControllerWithConfig(ctx, results, cfg, cmw)
		}, func(ctx context.Context, cmw configmap.Watcher) *controller.Impl {
			return taskrun.NewControllerWithConfig(ctx, results, cfg, cmw)
		}, func(ctx context.Context, cmw configmap.Watcher) *controller.Impl {
			return customrun.NewControllerWithConfig(ctx, results, cfg, cmw)
		},
	}

	// This parses flags.
	k8scfg := injection.ParseAndGetRESTConfigOrDie()

	if qps != nil {
		k8scfg.QPS = float32(*qps) * float32(len(ctors))
	}
	if burst != nil {
		k8scfg.Burst = *burst * len(ctors)
	}

	sharedmain.MainWithConfig(
		injection.WithNamespaceScope(ctx, *namespace), "watcher", k8scfg, ctors...,
	)
}

func discoverLogsClient(
	ctx context.Context,
	conn *grpc.ClientConn,
	provider *logs.ClientProvider,
	inject func(context.Context, *grpc.ClientConn) (context.Context, error),
	retry wait.Backoff,
) {
	logsCtx, err := withLogsClient(ctx, conn, inject, retry)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		provider.Resolve(nil)
		if errors.Is(err, logs.ErrLogsServiceNotEnabled) {
			logging.FromContext(ctx).Info("Logs API is not enabled in the server; logs will not be stored")
		} else {
			logging.FromContext(ctx).Warnf("Unable to inject Logs client; logs will not be stored: %v", err)
		}
		return
	}
	provider.Resolve(logs.Get(logsCtx))
}

func withLogsClient(
	ctx context.Context,
	conn *grpc.ClientConn,
	inject func(context.Context, *grpc.ClientConn) (context.Context, error),
	retry wait.Backoff,
) (context.Context, error) {
	for {
		logsCtx, err := inject(ctx, conn)
		if err == nil {
			return logsCtx, nil
		}
		if errors.Is(err, logs.ErrLogsServiceNotEnabled) {
			return ctx, err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctx, ctxErr
		}
		if code := status.Code(err); code != codes.Unavailable && code != codes.DeadlineExceeded {
			return ctx, fmt.Errorf("non-retryable Logs API discovery error: %w", err)
		}

		delay := retry.Step()
		logging.FromContext(ctx).Warnf("Unable to discover Logs API, retrying in %s: %v", delay, err)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx, ctx.Err()
		case <-timer.C:
		}
	}
}

func connectToAPIServer(apiAddr string, authMode string) (*grpc.ClientConn, error) {
	// Load TLS certs
	certs, err := loadCerts()
	if err != nil {
		log.Fatalf("error loading cert pool: %v", err)
	}
	cred := credentials.NewClientTLSFromCert(certs, "")

	connectParams := grpc.ConnectParams{
		Backoff:           grpcbackoff.DefaultConfig,
		MinConnectTimeout: 1 * time.Minute,
	}

	opts := []grpc.DialOption{
		grpc.WithDefaultServiceConfig(defaultServiceConfig),
		grpc.WithConnectParams(connectParams),
		grpc.WithDefaultCallOptions(grpc.WaitForReady(true)),
	}

	// Add in additional credentials to requests if desired.
	switch authMode {
	case "google":
		opts = append(
			opts,
			grpc.WithAuthority(apiAddr),
			grpc.WithTransportCredentials(cred),
			grpc.WithDefaultCallOptions(grpc.PerRPCCredentials(creds.Google())),
		)
	case "token":
		var ts oauth2.TokenSource
		if t := *authToken; t != "" {
			ts = oauth2.StaticTokenSource(&oauth2.Token{AccessToken: t})
		} else {
			ts = transport.NewCachedFileTokenSource(podTokenPath)
		}
		opts = append(
			opts,
			grpc.WithDefaultCallOptions(grpc.PerRPCCredentials(oauth.TokenSource{TokenSource: ts})),
			grpc.WithTransportCredentials(cred),
		)
	case "insecure":
		opts = append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()))
	}

	log.Printf("dialing %s...\n", apiAddr)
	return grpc.NewClient(apiAddr, opts...)
}

func loadCerts() (*x509.CertPool, error) {
	// Setup TLS certs to the server.
	f, err := os.Open("/etc/tls/tls.crt")
	if err != nil {
		log.Println("no local cluster cert found, defaulting to system pool...")
		return x509.SystemCertPool()
	}
	defer func() {
		if err := f.Close(); err != nil {
			log.Printf("error closing cert file: %v", err)
		}
	}()
	b, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("unable to read TLS cert file: %v", err)
	}

	certs, err := x509.SystemCertPool()
	if err != nil {
		return nil, fmt.Errorf("error loading cert pool: %v", err)
	}
	if ok := certs.AppendCertsFromPEM(b); !ok {
		return nil, fmt.Errorf("unable to add cert to pool")
	}
	return certs, nil
}

func newAnnotationFlag(name, usage string) *reconciler.AnnotationFlag {
	f := &reconciler.AnnotationFlag{}
	flag.Var(f, name, usage)
	return f
}
