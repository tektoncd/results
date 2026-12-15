// Copyright 2020 The Tekton Authors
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

// Package taskrun provides the TaskRun reconciler controller.
package taskrun

import (
	"context"

	taskrunreconciler "github.com/tektoncd/pipeline/pkg/client/injection/reconciler/pipeline/v1/taskrun"
	"github.com/tektoncd/results/pkg/apis/config"
	"github.com/tektoncd/results/pkg/metrics"
	"github.com/tektoncd/results/pkg/taskrunmetrics"
	"github.com/tektoncd/results/pkg/watcher/logs"
	"github.com/tektoncd/results/pkg/watcher/reconciler"
	pb "github.com/tektoncd/results/proto/v1alpha2/results_go_proto"
	"knative.dev/pkg/configmap"
	"knative.dev/pkg/controller"
	"knative.dev/pkg/logging"

	pipelineclient "github.com/tektoncd/pipeline/pkg/client/injection/client"
	taskruninformer "github.com/tektoncd/pipeline/pkg/client/injection/informers/pipeline/v1/taskrun"
	"k8s.io/client-go/tools/cache"
	kubeclient "knative.dev/pkg/client/injection/kube/client"
)

// NewController creates a Controller for watching TaskRuns.
func NewController(ctx context.Context, resultsClient pb.ResultsClient, cmw configmap.Watcher) *controller.Impl {
	return NewControllerWithConfig(ctx, resultsClient, &reconciler.Config{}, cmw)
}

// NewControllerWithConfig creates a Controller for watching TaskRuns by config.
func NewControllerWithConfig(ctx context.Context, resultsClient pb.ResultsClient, cfg *reconciler.Config, cmw configmap.Watcher) *controller.Impl {
	informer := taskruninformer.Get(ctx)
	lister := informer.Lister()
	logger := logging.FromContext(ctx)
	configStore := config.NewStore(logger.Named("config-store"))
	configStore.WatchConfigs(cmw)

	// Initialize metrics once at startup
	metrics.EnsureMetricsInitialized(logger)
	taskRunMetrics, err := taskrunmetrics.NewRecorder(ctx)
	if err != nil {
		logger.Errorf("Failed to create taskrun metrics recorder: %v. Metrics will not be recorded.", err)
	}

	c := &Reconciler{
		kubeClientSet:      kubeclient.Get(ctx),
		resultsClient:      resultsClient,
		logsClientProvider: logs.ClientProviderFromContext(ctx),
		taskRunLister:      lister,
		pipelineClient:     pipelineclient.Get(ctx),
		cfg:                cfg,
		configStore:        configStore,
		metrics:            metrics.NewRecorder(),
		taskRunMetrics:     taskRunMetrics,
	}

	managedByFilter := reconciler.TaskRunFilterFunc(cfg.AllowedManagedByValues)

	impl := taskrunreconciler.NewImpl(ctx, c, func(_ *controller.Impl) controller.Options {
		return controller.Options{
			// This results taskrun reconciler shouldn't mutate the taskrun's status.
			SkipStatusUpdates:               true,
			ConfigStore:                     configStore,
			FinalizerName:                   "results.tekton.dev/taskrun",
			UseServerSideApplyForFinalizers: true,
			FinalizerFieldManager:           "tekton-results-watcher/finalizers",
			PromoteFilterFunc:               managedByFilter,
		}
	})

	_, err = informer.Informer().AddEventHandler(cache.FilteringResourceEventHandler{
		FilterFunc: managedByFilter,
		Handler:    controller.HandleAll(impl.Enqueue),
	})
	if err != nil {
		logger.Panicf("Couldn't register TaskRun informer event handler: %v", err)
	}

	return impl
}
