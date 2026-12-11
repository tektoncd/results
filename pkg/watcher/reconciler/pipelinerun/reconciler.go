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

package pipelinerun

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/tektoncd/results/pkg/apis/config"
	"github.com/tektoncd/results/pkg/metrics"
	"github.com/tektoncd/results/pkg/pipelinerunmetrics"

	pipelinev1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	pipelinev1beta1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1beta1"
	"github.com/tektoncd/pipeline/pkg/client/clientset/versioned"
	pipelinerunreconciler "github.com/tektoncd/pipeline/pkg/client/injection/reconciler/pipeline/v1/pipelinerun"
	pipelinev1listers "github.com/tektoncd/pipeline/pkg/client/listers/pipeline/v1"
	pipelinev1beta1listers "github.com/tektoncd/pipeline/pkg/client/listers/pipeline/v1beta1"
	"github.com/tektoncd/results/pkg/watcher/logs"
	"github.com/tektoncd/results/pkg/watcher/reconciler"
	resultsannotation "github.com/tektoncd/results/pkg/watcher/reconciler/annotation"
	"github.com/tektoncd/results/pkg/watcher/reconciler/client"
	"github.com/tektoncd/results/pkg/watcher/reconciler/dynamic"
	"github.com/tektoncd/results/pkg/watcher/results"
	pb "github.com/tektoncd/results/proto/v1alpha2/results_go_proto"
	"go.uber.org/zap"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
	"knative.dev/pkg/controller"
	"knative.dev/pkg/logging"
	knativereconciler "knative.dev/pkg/reconciler"
)

// Reconciler represents pipelineRun watcher logic
type Reconciler struct {
	// kubeClientSet allows us to talk to the k8s for core APIs
	kubeClientSet kubernetes.Interface

	resultsClient      pb.ResultsClient
	logsClientProvider *logs.ClientProvider
	customRunLister    pipelinev1beta1listers.CustomRunLister
	pipelineRunLister  pipelinev1listers.PipelineRunLister
	taskRunLister      pipelinev1listers.TaskRunLister
	pipelineClient     versioned.Interface
	cfg                *reconciler.Config
	metrics            *metrics.Recorder
	pipelineRunMetrics *pipelinerunmetrics.Recorder
	configStore        *config.Store
}

// Check that our Reconciler implements pipelinerunreconciler.Interface and pipelinerunreconciler.Finalizer
var (
	_ pipelinerunreconciler.Interface = (*Reconciler)(nil)
	_ pipelinerunreconciler.Finalizer = (*Reconciler)(nil)
)

// ReconcileKind makes new watcher reconcile cycle to handle PipelineRun.
func (r *Reconciler) ReconcileKind(ctx context.Context, pr *pipelinev1.PipelineRun) knativereconciler.Event {
	logger := logging.FromContext(ctx).With(zap.String("results.tekton.dev/kind", "PipelineRun"))

	logger.Infof("Initiating reconciliation for PipelineRun '%s/%s'", pr.Namespace, pr.Name)

	if !reconciler.IsManagedByAllowed(pr.Spec.ManagedBy, r.cfg.AllowedManagedByValues) {
		logger.Debugf("skipping PipelineRun %s/%s: managedBy %q not in allowed set", pr.Namespace, pr.Name, ptr.Deref(pr.Spec.ManagedBy, ""))
		return nil
	}
	if r.cfg.DisableStoringIncompleteRuns {
		// Skip if pipelinerun is not done
		if !pr.IsDone() {
			logger.Debugf("pipelinerun %s/%s is not done and incomplete runs are disabled, skipping storing", pr.Namespace, pr.Name)
			return nil
		}

		// Skip if pipelinerun is already stored
		if pr.Annotations != nil && pr.Annotations[resultsannotation.Stored] == "true" {
			logger.Debugf("pipelinerun %s/%s is already stored, skipping", pr.Namespace, pr.Name)
			return nil
		}
	}
	if r.logsClientProvider.Pending() {
		logger.Debugf("waiting for Logs API discovery before storing PipelineRun %s/%s", pr.Namespace, pr.Name)
		// Use the short finalizer interval so Runs resume promptly after discovery;
		// the general reconciliation interval defaults to ten minutes.
		return controller.NewRequeueAfter(r.cfg.FinalizerRequeueInterval)
	}

	pipelineRunClient := &client.PipelineRunClient{
		PipelineRunInterface: r.pipelineClient.TektonV1().PipelineRuns(pr.Namespace),
	}

	dyn := dynamic.NewDynamicReconciler(r.kubeClientSet, r.resultsClient, r.logsClientProvider.Get(), pipelineRunClient, r.cfg)
	// Tell the reconciler to wait until all underlying TaskRuns and CustomRuns
	// are ready for deletion before deleting the PipelineRun. This guarantees
	// that the TaskRuns will not be deleted before their final state being
	// properly archived into the API server.
	dyn.IsReadyForDeletionFunc = r.areAllChildRunsReadyForDeletion
	dyn.AfterDeletion = func(ctx context.Context, object results.Object) error {
		pr, ok := object.(*pipelinev1.PipelineRun)
		if !ok {
			return fmt.Errorf("expected PipelineRun, got %T", object)
		}
		if err := r.pipelineRunMetrics.DurationAndCountDeleted(ctx, r.configStore.Load().Metrics, pr); err != nil {
			// Log but don't fail reconciliation for metrics issues
			logging.FromContext(ctx).Warnf("Failed to record pipelinerun deletion metrics: %v", err)
		}
		return nil
	}
	dyn.AfterStorage = func(ctx context.Context, object results.Object, _ bool) error {
		pr, ok := object.(*pipelinev1.PipelineRun)
		if !ok {
			return fmt.Errorf("expected PipelineRun, got %T", object)
		}
		return r.metrics.RecordStorageLatency(ctx, pr)
	}

	return dyn.Reconcile(logging.WithLogger(ctx, logger), pr)
}

func (r *Reconciler) areAllChildRunsReadyForDeletion(ctx context.Context, object results.Object) (bool, error) {
	pipelineRun, ok := object.(*pipelinev1.PipelineRun)
	if !ok {
		return false, fmt.Errorf("unexpected object (must not happen): want %T, but got %T", &pipelinev1.PipelineRun{}, object)
	}

	logger := logging.FromContext(ctx)

	if len(pipelineRun.Status.ChildReferences) > 0 {
		for _, reference := range pipelineRun.Status.ChildReferences {
			switch reference.Kind {
			// ChildStatusReference.Kind is optional (TypeMeta fields are omitempty).
			// We are treating missing Kind as a TaskRun. This preserves earlier behavior.
			case "TaskRun", "":
				taskRun, err := r.taskRunLister.TaskRuns(pipelineRun.Namespace).Get(reference.Name)
				if err != nil {
					if apierrors.IsNotFound(err) {
						// Let's assume that the TaskRun in
						// question is gone and therefore, we
						// can safely ignore it.
						logger.Debugf("TaskRun %s/%s associated with PipelineRun %s is no longer available. Skipping.", pipelineRun.Namespace, reference.Name, pipelineRun.Name)
						continue
					}
					return false, fmt.Errorf("error reading TaskRun from the indexer: %w", err)
				}
				if !isTaskRunMarkedAsReadyForDeletion(taskRun) {
					logger.Debugf("TaskRun %s/%s associated with PipelineRun %s isn't yet ready to be deleted - the annotation %s is missing", taskRun.Namespace, taskRun.Name, pipelineRun.Name, resultsannotation.ChildReadyForDeletion)
					return false, nil
				}
			case "CustomRun":
				customRun, err := r.customRunLister.CustomRuns(pipelineRun.Namespace).Get(reference.Name)
				if err != nil {
					if apierrors.IsNotFound(err) {
						// Let's assume that the CustomRun in
						// question is gone and therefore, we
						// can safely ignore it.
						logger.Debugf("CustomRun %s/%s associated with PipelineRun %s is no longer available. Skipping.", pipelineRun.Namespace, reference.Name, pipelineRun.Name)
						continue
					}
					return false, fmt.Errorf("error reading CustomRun from the indexer: %w", err)
				}
				if !isCustomRunMarkedAsReadyForDeletion(customRun) {
					logger.Debugf("CustomRun %s/%s associated with PipelineRun %s isn't yet ready to be deleted - the annotation %s is missing", customRun.Namespace, customRun.Name, pipelineRun.Name, resultsannotation.ChildReadyForDeletion)
					return false, nil
				}
			default:
				logger.Warnf("Unknown child reference kind: %s for %s/%s", reference.Kind, pipelineRun.Namespace, reference.Name)
			}
		}
	}

	return true, nil
}

func isTaskRunMarkedAsReadyForDeletion(taskRun *pipelinev1.TaskRun) bool {
	if taskRun.Annotations == nil {
		return false
	}
	if _, found := taskRun.Annotations[resultsannotation.ChildReadyForDeletion]; found {
		return true
	}
	return false
}

func isCustomRunMarkedAsReadyForDeletion(customRun *pipelinev1beta1.CustomRun) bool {
	if customRun.Annotations == nil {
		return false
	}
	if _, found := customRun.Annotations[resultsannotation.ChildReadyForDeletion]; found {
		return true
	}
	return false
}

// FinalizeKind implements pipelinerunreconciler.Finalizer
// We utilize finalizers to ensure that we get a crack at storing every pipelinerun
// that we see flowing through the system.  If we don't add a finalizer, it could
// get cleaned up before we see the final state and store it.
func (r *Reconciler) FinalizeKind(ctx context.Context, pr *pipelinev1.PipelineRun) knativereconciler.Event {
	if !reconciler.IsManagedByAllowed(pr.Spec.ManagedBy, r.cfg.AllowedManagedByValues) {
		logging.FromContext(ctx).Infof("releasing finalizer for PipelineRun %s/%s: managedBy no longer in allowed set", pr.Namespace, pr.Name)
		if r.isFinalizerOwnedByMergePatch(pr) {
			logging.FromContext(ctx).Infof("Removing merge-patch finalizer on %s/%s for SSA migration (disallowed managedBy path)",
				pr.Namespace, pr.Name)
			if err := r.removeFinalizerViaMergePatch(ctx, pr); err != nil {
				logging.FromContext(ctx).Warnw("Failed to remove finalizer via merge patch",
					zap.Error(err))
				return controller.NewRequeueAfter(r.cfg.FinalizerRequeueInterval)
			}
		}
		return nil
	}
	if r.logsClientProvider.Pending() {
		logging.FromContext(ctx).Debugf("waiting for Logs API discovery before finalizing PipelineRun %s/%s", pr.Namespace, pr.Name)
		// Preserve the existing finalizer cleanup rules while discovery is pending,
		// including the store deadline and incomplete/already-stored Runs.
		return r.finalize(ctx, pr, nil)
	}

	// Reconcile the pipelinerun to ensure that it is stored in the database
	rerr := r.ReconcileKind(ctx, pr)
	if rerr != nil {
		// Keep requeue semantics in finalize() while ensuring this reconcile error is always visible.
		logging.FromContext(ctx).Warnw("reconcile during pipelinerun finalization returned error",
			zap.Error(rerr))
	}

	return r.finalize(ctx, pr, rerr)
}

func (r *Reconciler) finalize(ctx context.Context, pr *pipelinev1.PipelineRun, rerr error) (result knativereconciler.Event) {
	// MIGRATION: When finalize decides to allow deletion (returns nil), check if the
	// finalizer was added via merge patch by the old controller version. SSA cannot
	// remove finalizers it doesn't own, so we remove it via merge patch ourselves.
	// This can be removed once all pre-SSA resources are deleted.
	defer func() {
		if result != nil {
			return
		}
		if !r.isFinalizerOwnedByMergePatch(pr) {
			return
		}
		logging.FromContext(ctx).Infof("Removing merge-patch finalizer on %s/%s for SSA migration",
			pr.Namespace, pr.Name)
		if err := r.removeFinalizerViaMergePatch(ctx, pr); err != nil {
			logging.FromContext(ctx).Warnw("Failed to remove finalizer via merge patch",
				zap.Error(err))
			result = controller.NewRequeueAfter(r.cfg.FinalizerRequeueInterval)
		}
	}()

	// If logsClient isn't nil, it means we have logging storage enabled
	// and we can't use finalizers to coordinate deletion.
	if r.logsClientProvider.Get() != nil {
		return nil
	}

	// If annotation update is disabled, we can't use finalizers to coordinate deletion.
	if r.cfg.DisableAnnotationUpdate {
		return nil
	}

	// Check to make sure the PipelineRun is finished.
	if !pr.IsDone() {
		logging.FromContext(ctx).Debugf("pipelinerun %s/%s is still running", pr.Namespace, pr.Name)
		return nil
	}

	var storeDeadline, now time.Time

	// Check if the store deadline is configured
	if r.cfg.StoreDeadline != nil {
		if pr.Status.CompletionTime == nil {
			logging.FromContext(ctx).Infof("removing finalizer without wait, no completion time set for pipelinerun %s/%s",
				pr.Namespace, pr.Name)
			return nil
		}
		now = time.Now().UTC()
		storeDeadline = pr.Status.CompletionTime.UTC().Add(*r.cfg.StoreDeadline)
		if now.After(storeDeadline) {
			logging.FromContext(ctx).Debugf("store deadline: %s now: %s, completion time: %s", storeDeadline.String(), now.String(),
				pr.Status.CompletionTime.UTC().String())
			logging.FromContext(ctx).Debugf("store deadline has passed for pipelinerun %s/%s", pr.Namespace, pr.Name)
			_, ok := pr.Annotations[resultsannotation.Stored]
			if !ok {
				logging.FromContext(ctx).Errorf("pipelinerun not stored: %s/%s, uid: %s,",
					pr.Namespace, pr.Name, pr.UID)
				if err := metrics.CountRunNotStored(ctx, pr.Namespace, "PipelineRun"); err != nil {
					logging.FromContext(ctx).Errorf("error counting PipelineRun as not stored: %w", err)
				}
			}
			return nil // Proceed with deletion
		}
	}

	if pr.Annotations == nil {
		logging.FromContext(ctx).Debugf("pipelinerun %s/%s annotations are missing, now: %s, storeDeadline: %s",
			pr.Namespace, pr.Name, now.String(), storeDeadline.String())
		return controller.NewRequeueAfter(r.cfg.FinalizerRequeueInterval)
	}

	stored, ok := pr.Annotations[resultsannotation.Stored]
	if !ok {
		logging.FromContext(ctx).Debugf("stored annotation is missing on pipelinerun %s/%s, now: %s, storeDeadline: %s",
			pr.Namespace, pr.Name, now.String(), storeDeadline.String())
		return controller.NewRequeueAfter(r.cfg.FinalizerRequeueInterval)
	}
	if rerr != nil {
		return controller.NewRequeueAfter(r.cfg.FinalizerRequeueInterval)
	}
	if stored != "true" {
		logging.FromContext(ctx).Debugf("stored annotation is not true on pipelinerun %s/%s, now: %s, storeDeadline: %s",
			pr.Namespace, pr.Name, now.String(), storeDeadline.String())
		return controller.NewRequeueAfter(r.cfg.FinalizerRequeueInterval)
	}

	if missingKey, ready := r.cfg.AreRequiredAnnotationsReady(pr.Annotations); !ready {
		logging.FromContext(ctx).Debugf("required annotation %q is not ready on pipelinerun %s/%s, requeuing",
			missingKey, pr.Namespace, pr.Name)
		return controller.NewRequeueAfter(r.cfg.FinalizerRequeueInterval)
	}

	return nil
}

// isFinalizerOwnedByMergePatch checks if the finalizer was added via merge patch (Update operation).
// MIGRATION: This is a temporary migration feature to handle the upgrade scenario where
// in-flight PipelineRuns have finalizers set via merge patch by the old controller version.
// Kubernetes SSA treats (manager, Update) and (manager, Apply) as different owners, so we need
// to detect and handle the old ownership pattern.
// This function can be removed once all resources from the pre-SSA version are deleted.
func (r *Reconciler) isFinalizerOwnedByMergePatch(pr *pipelinev1.PipelineRun) bool {
	for _, mf := range pr.ManagedFields {
		// Check if this is from the old merge patch operation
		if mf.Operation == metav1.ManagedFieldsOperationUpdate {
			// Parse FieldsV1 to check if it owns the finalizers field
			// FieldsV1 is a JSON structure, we need to check if it contains f:metadata.f:finalizers
			if mf.FieldsV1 != nil && mf.FieldsV1.Raw != nil {
				// Check if this managed field entry owns finalizers AND specifically our finalizer
				if bytes.Contains(mf.FieldsV1.Raw, []byte(`"f:finalizers"`)) &&
					bytes.Contains(mf.FieldsV1.Raw, []byte(`v:\"results.tekton.dev/pipelinerun\"`)) {
					return true
				}
			}
		}
	}
	return false
}

// removeFinalizerViaMergePatch removes the finalizer using merge patch.
// MIGRATION: This is a temporary migration feature to handle the upgrade scenario where
// in-flight PipelineRuns have finalizers set via merge patch by the old controller version.
// This uses merge patch to remove finalizers that cannot be removed via SSA due to different
// ownership (manager, Update) vs (manager, Apply).
// This function can be removed once all resources from the pre-SSA version are deleted.
func (r *Reconciler) removeFinalizerViaMergePatch(ctx context.Context, pr *pipelinev1.PipelineRun) error {
	// Remove our finalizer from the list
	var newFinalizers []string
	for _, f := range pr.Finalizers {
		if f != "results.tekton.dev/pipelinerun" {
			newFinalizers = append(newFinalizers, f)
		}
	}

	mergePatch := map[string]interface{}{
		"metadata": map[string]interface{}{
			"finalizers":      newFinalizers,
			"resourceVersion": pr.ResourceVersion,
		},
	}

	patch, err := json.Marshal(mergePatch)
	if err != nil {
		return err
	}

	_, err = r.pipelineClient.TektonV1().PipelineRuns(pr.Namespace).Patch(
		ctx, pr.Name, types.MergePatchType, patch, metav1.PatchOptions{},
	)
	return err
}
