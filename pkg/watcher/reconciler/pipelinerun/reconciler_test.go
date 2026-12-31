// Copyright 2023 The Tekton Authors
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
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	pipelinev1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	pipelinev1beta1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1beta1"
	fakeversioned "github.com/tektoncd/pipeline/pkg/client/clientset/versioned/fake"
	pipelinev1listers "github.com/tektoncd/pipeline/pkg/client/listers/pipeline/v1"
	pipelinev1beta1listers "github.com/tektoncd/pipeline/pkg/client/listers/pipeline/v1beta1"
	"github.com/tektoncd/results/pkg/watcher/logs"
	"github.com/tektoncd/results/pkg/watcher/reconciler"
	resultsannotation "github.com/tektoncd/results/pkg/watcher/reconciler/annotation"
	"go.uber.org/zap/zaptest"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
	apis "knative.dev/pkg/apis"
	duckv1 "knative.dev/pkg/apis/duck/v1"
	"knative.dev/pkg/controller"
	"knative.dev/pkg/logging"
	knativereconciler "knative.dev/pkg/reconciler"
)

func TestReconcile(t *testing.T) {
	for _, tc := range []struct {
		name string
		pr   *pipelinev1.PipelineRun
		cfg  *reconciler.Config
		want knativereconciler.Event
	}{
		{
			name: "incomplete run with disable storing - skip",
			pr: &pipelinev1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pr",
					Namespace: "test-ns",
				},
				Status: pipelinev1.PipelineRunStatus{
					Status: duckv1.Status{
						Conditions: duckv1.Conditions{
							apis.Condition{
								Type:   apis.ConditionSucceeded,
								Status: corev1.ConditionUnknown,
							},
						},
					},
				},
			},
			cfg: &reconciler.Config{
				DisableStoringIncompleteRuns: true,
			},
			want: nil,
		},
		{
			name: "disallowed managedBy - skip",
			pr: &pipelinev1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pr",
					Namespace: "test-ns",
				},
				Spec: pipelinev1.PipelineRunSpec{
					ManagedBy: ptr.To("custom-controller"),
				},
			},
			cfg: &reconciler.Config{
				AllowedManagedByValues: reconciler.ParseManagedByValues(""),
			},
			want: nil,
		},
		{
			name: "already stored - skip",
			pr: &pipelinev1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pr",
					Namespace: "test-ns",
					Annotations: map[string]string{
						resultsannotation.Stored: "true",
					},
				},
				Status: pipelinev1.PipelineRunStatus{
					Status: duckv1.Status{
						Conditions: duckv1.Conditions{
							apis.Condition{
								Type:   apis.ConditionSucceeded,
								Status: corev1.ConditionTrue,
							},
						},
					},
				},
			},
			cfg: &reconciler.Config{
				DisableStoringIncompleteRuns: true,
			},
			want: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			ctx = logging.WithLogger(ctx, zaptest.NewLogger(t).Sugar())

			r := &Reconciler{
				cfg: tc.cfg,
			}
			got := r.ReconcileKind(ctx, tc.pr)
			if got != tc.want {
				t.Errorf("ReconcileKind() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPendingLogsDiscovery(t *testing.T) {
	logsDiscoveryInterval := time.Second
	storeDeadline := time.Hour
	completed := func(completionTime time.Time, annotations map[string]string) *pipelinev1.PipelineRun {
		return &pipelinev1.PipelineRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "test-pr",
				Namespace:   "test-ns",
				Annotations: annotations,
			},
			Status: pipelinev1.PipelineRunStatus{
				Status: duckv1.Status{Conditions: duckv1.Conditions{{
					Type:   apis.ConditionSucceeded,
					Status: corev1.ConditionTrue,
				}}},
				PipelineRunStatusFields: pipelinev1.PipelineRunStatusFields{
					CompletionTime: &metav1.Time{Time: completionTime},
				},
			},
		}
	}

	tests := []struct {
		name          string
		pr            *pipelinev1.PipelineRun
		wantReconcile bool
		wantFinalize  bool
	}{
		{
			name:          "completed unstored run waits for discovery",
			pr:            completed(time.Now(), nil),
			wantReconcile: true,
			wantFinalize:  true,
		},
		{
			name: "incomplete run is skipped",
			pr: &pipelinev1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "test-ns"},
				Status: pipelinev1.PipelineRunStatus{Status: duckv1.Status{Conditions: duckv1.Conditions{{
					Type:   apis.ConditionSucceeded,
					Status: corev1.ConditionUnknown,
				}}}},
			},
		},
		{
			name: "already stored run is skipped",
			pr: completed(time.Now(), map[string]string{
				resultsannotation.Stored: "true",
			}),
		},
		{
			name:          "expired run is released by finalizer",
			pr:            completed(time.Now().Add(-2*storeDeadline), nil),
			wantReconcile: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, provider := logs.WithClientProvider(context.Background())
			ctx = logging.WithLogger(ctx, zaptest.NewLogger(t).Sugar())
			r := &Reconciler{
				logsClientProvider: provider,
				cfg: &reconciler.Config{
					DisableStoringIncompleteRuns: true,
					RequeueInterval:              time.Hour,
					FinalizerRequeueInterval:     logsDiscoveryInterval,
					StoreDeadline:                &storeDeadline,
				},
			}

			gotReconcile := r.ReconcileKind(ctx, tc.pr)
			if ok, duration := controller.IsRequeueKey(gotReconcile); tc.wantReconcile {
				if !ok || duration != logsDiscoveryInterval {
					t.Errorf("ReconcileKind() requeue = (%v, %v), want (true, %v)", ok, duration, logsDiscoveryInterval)
				}
			} else if gotReconcile != nil {
				t.Errorf("ReconcileKind() = %v, want nil", gotReconcile)
			}

			gotFinalize := r.FinalizeKind(ctx, tc.pr)
			if ok, duration := controller.IsRequeueKey(gotFinalize); tc.wantFinalize {
				if !ok || duration != logsDiscoveryInterval {
					t.Errorf("FinalizeKind() requeue = (%v, %v), want (true, %v)", ok, duration, logsDiscoveryInterval)
				}
			} else if gotFinalize != nil {
				t.Errorf("FinalizeKind() = %v, want nil", gotFinalize)
			}
		})
	}
}

func TestAreAllUnderlyingTaskRunsReadyForDeletion(t *testing.T) {
	tests := []struct {
		name string
		in   *pipelinev1.PipelineRun
		want bool
	}{
		{
			name: "all underlying TaskRuns are ready to be deleted",
			in: &pipelinev1.PipelineRun{
				Status: pipelinev1.PipelineRunStatus{
					PipelineRunStatusFields: pipelinev1.PipelineRunStatusFields{
						ChildReferences: []pipelinev1.ChildStatusReference{
							{
								TypeMeta: runtime.TypeMeta{
									Kind:       "TaskRun",
									APIVersion: "tekton.dev/v1",
								},
								Name: "foo",
							},
						},
					},
				},
			},
			want: true,
		},
		{
			name: "one TaskRun is ready to be deleted whereas the other is not",
			in: &pipelinev1.PipelineRun{
				Status: pipelinev1.PipelineRunStatus{
					PipelineRunStatusFields: pipelinev1.PipelineRunStatusFields{
						ChildReferences: []pipelinev1.ChildStatusReference{
							{
								TypeMeta: runtime.TypeMeta{
									Kind:       "TaskRun",
									APIVersion: "tekton.dev/v1",
								},
								Name: "foo",
							},
							{
								TypeMeta: runtime.TypeMeta{
									Kind:       "TaskRun",
									APIVersion: "tekton.dev/v1",
								},
								Name: "bar",
							},
						},
					},
				},
			},
			want: false,
		},
		{
			name: "consider that missing TaskRuns can be deleted",
			in: &pipelinev1.PipelineRun{
				Status: pipelinev1.PipelineRunStatus{
					PipelineRunStatusFields: pipelinev1.PipelineRunStatusFields{
						ChildReferences: []pipelinev1.ChildStatusReference{
							{
								TypeMeta: runtime.TypeMeta{
									Kind:       "TaskRun",
									APIVersion: "tekton.dev/v1",
								},
								Name: "foo",
							},
							{
								TypeMeta: runtime.TypeMeta{
									Kind:       "TaskRun",
									APIVersion: "tekton.dev/v1",
								},
								Name: "baz",
							},
						},
					},
				},
			},
			want: true,
		},
	}

	indexer := cache.NewIndexer(cache.DeletionHandlingMetaNamespaceKeyFunc, cache.Indexers{})

	// Put a few objects into the indexer.
	if err := indexer.Add(&pipelinev1.TaskRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "foo",
			Namespace: corev1.NamespaceDefault,
			Annotations: map[string]string{
				resultsannotation.ChildReadyForDeletion: "true",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	if err := indexer.Add(&pipelinev1.TaskRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "bar",
			Namespace: corev1.NamespaceDefault,
		},
	}); err != nil {
		t.Fatal(err)
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reconciler := &Reconciler{
				taskRunLister: pipelinev1listers.NewTaskRunLister(indexer),
			}

			test.in.Namespace = corev1.NamespaceDefault

			ctx := context.Background()
			ctx = logging.WithLogger(ctx, zaptest.NewLogger(t).Sugar())
			got, err := reconciler.areAllChildRunsReadyForDeletion(ctx, test.in)
			if err != nil {
				t.Fatal(err)
			}

			if test.want != got {
				t.Fatalf("Want %t, but got %t", test.want, got)
			}
		})
	}
}

func mergePatchFinalizerManagedFields(finalizerName string) []metav1.ManagedFieldsEntry {
	raw := fmt.Sprintf(`{"f:metadata":{"f:finalizers":{".":{},"v:\"%s\"":{}}}}`, finalizerName)
	return []metav1.ManagedFieldsEntry{{
		Operation: metav1.ManagedFieldsOperationUpdate,
		FieldsV1:  &metav1.FieldsV1{Raw: []byte(raw)},
	}}
}

func TestFinalize(t *testing.T) {
	storeDeadline := time.Hour
	finalizerRequeueInterval := time.Second

	cfg := &reconciler.Config{
		StoreDeadline:            &storeDeadline,
		FinalizerRequeueInterval: finalizerRequeueInterval,
	}

	for _, tc := range []struct {
		name           string
		pr             *pipelinev1.PipelineRun
		cfg            *reconciler.Config
		reconcileError knativereconciler.Event
		patchErr       error
		want           knativereconciler.Event
	}{
		{
			name: "pipelinerun still running - skip finalization",
			pr: &pipelinev1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pr",
					Namespace: "test-ns",
				},
				Status: pipelinev1.PipelineRunStatus{
					Status: duckv1.Status{
						Conditions: duckv1.Conditions{
							apis.Condition{
								Type:   apis.ConditionSucceeded,
								Status: corev1.ConditionUnknown,
							},
						},
					},
				},
			},
			cfg:  cfg,
			want: nil,
		},
		{
			name: "store deadline passed - proceed with deletion",
			pr: &pipelinev1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pr",
					Namespace: "test-ns",
				},
				Status: pipelinev1.PipelineRunStatus{
					Status: duckv1.Status{
						Conditions: duckv1.Conditions{
							apis.Condition{
								Type:   apis.ConditionSucceeded,
								Status: corev1.ConditionTrue,
							},
						},
					},
					PipelineRunStatusFields: pipelinev1.PipelineRunStatusFields{
						CompletionTime: &metav1.Time{Time: time.Now().Add(-2 * time.Hour)},
					},
				},
			},
			cfg:  cfg,
			want: nil,
		},
		{
			name: "missing annotations - requeue",
			pr: &pipelinev1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pr",
					Namespace: "test-ns",
				},
				Status: pipelinev1.PipelineRunStatus{
					Status: duckv1.Status{
						Conditions: duckv1.Conditions{
							apis.Condition{
								Type:   apis.ConditionSucceeded,
								Status: corev1.ConditionTrue,
							},
						},
					},
					PipelineRunStatusFields: pipelinev1.PipelineRunStatusFields{
						CompletionTime: &metav1.Time{Time: time.Now()},
					},
				},
			},
			cfg:  cfg,
			want: controller.NewRequeueAfter(finalizerRequeueInterval),
		},
		{
			name: "stored annotation missing - requeue",
			pr: &pipelinev1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pr",
					Namespace: "test-ns",
					Annotations: map[string]string{
						"demo": "demo",
					},
				},
				Status: pipelinev1.PipelineRunStatus{
					Status: duckv1.Status{
						Conditions: duckv1.Conditions{
							apis.Condition{
								Type:   apis.ConditionSucceeded,
								Status: corev1.ConditionTrue,
							},
						},
					},
					PipelineRunStatusFields: pipelinev1.PipelineRunStatusFields{
						CompletionTime: &metav1.Time{Time: time.Now()},
					},
				},
			},
			cfg:  cfg,
			want: controller.NewRequeueAfter(finalizerRequeueInterval),
		},
		{
			name: "stored annotation not true - requeue",
			pr: &pipelinev1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pr",
					Namespace: "test-ns",
					Annotations: map[string]string{
						resultsannotation.Stored: "false",
					},
				},
				Status: pipelinev1.PipelineRunStatus{
					Status: duckv1.Status{
						Conditions: duckv1.Conditions{
							apis.Condition{
								Type:   apis.ConditionSucceeded,
								Status: corev1.ConditionTrue,
							},
						},
					},
					PipelineRunStatusFields: pipelinev1.PipelineRunStatusFields{
						CompletionTime: &metav1.Time{Time: time.Now()},
					},
				},
			},
			cfg:  cfg,
			want: controller.NewRequeueAfter(finalizerRequeueInterval),
		},
		{
			name: "reconcile error - requeue",
			pr: &pipelinev1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pr",
					Namespace: "test-ns",
					Annotations: map[string]string{
						resultsannotation.Stored: "true",
					},
				},
				Status: pipelinev1.PipelineRunStatus{
					Status: duckv1.Status{
						Conditions: duckv1.Conditions{
							apis.Condition{
								Type:   apis.ConditionSucceeded,
								Status: corev1.ConditionTrue,
							},
						},
					},
					PipelineRunStatusFields: pipelinev1.PipelineRunStatusFields{
						CompletionTime: &metav1.Time{Time: time.Now()},
					},
				},
			},
			cfg:            cfg,
			reconcileError: fmt.Errorf("reconcile error"),
			want:           controller.NewRequeueAfter(finalizerRequeueInterval),
		},
		{
			name: "successful finalization",
			pr: &pipelinev1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pr",
					Namespace: "test-ns",
					Annotations: map[string]string{
						resultsannotation.Stored: "true",
					},
				},
				Status: pipelinev1.PipelineRunStatus{
					Status: duckv1.Status{
						Conditions: duckv1.Conditions{
							apis.Condition{
								Type:   apis.ConditionSucceeded,
								Status: corev1.ConditionTrue,
							},
						},
					},
					PipelineRunStatusFields: pipelinev1.PipelineRunStatusFields{
						CompletionTime: &metav1.Time{Time: time.Now()},
					},
				},
			},
			cfg:  cfg,
			want: nil,
		},
		{
			name: "required annotations not ready - requeue",
			pr: &pipelinev1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pr",
					Namespace: "test-ns",
					Annotations: map[string]string{
						resultsannotation.Stored: "true",
					},
				},
				Status: pipelinev1.PipelineRunStatus{
					Status: duckv1.Status{
						Conditions: duckv1.Conditions{
							apis.Condition{
								Type:   apis.ConditionSucceeded,
								Status: corev1.ConditionTrue,
							},
						},
					},
					PipelineRunStatusFields: pipelinev1.PipelineRunStatusFields{
						CompletionTime: &metav1.Time{Time: time.Now()},
					},
				},
			},
			cfg: &reconciler.Config{
				StoreDeadline:            &storeDeadline,
				FinalizerRequeueInterval: finalizerRequeueInterval,
				RequiredAnnotations:      map[string]reconciler.AnnotationRequirement{"hub.example.com/scheduled": {ExactMatch: true, Value: "true"}},
			},
			want: controller.NewRequeueAfter(finalizerRequeueInterval),
		},
		{
			name: "required annotations all satisfied - allow finalization",
			pr: &pipelinev1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pr",
					Namespace: "test-ns",
					Annotations: map[string]string{
						resultsannotation.Stored:    "true",
						"hub.example.com/scheduled": "true",
					},
				},
				Status: pipelinev1.PipelineRunStatus{
					Status: duckv1.Status{
						Conditions: duckv1.Conditions{
							apis.Condition{
								Type:   apis.ConditionSucceeded,
								Status: corev1.ConditionTrue,
							},
						},
					},
					PipelineRunStatusFields: pipelinev1.PipelineRunStatusFields{
						CompletionTime: &metav1.Time{Time: time.Now()},
					},
				},
			},
			cfg: &reconciler.Config{
				StoreDeadline:            &storeDeadline,
				FinalizerRequeueInterval: finalizerRequeueInterval,
				RequiredAnnotations:      map[string]reconciler.AnnotationRequirement{"hub.example.com/scheduled": {ExactMatch: true, Value: "true"}},
			},
			want: nil,
		},
		{
			name: "multiple required annotations - one missing - requeue",
			pr: &pipelinev1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pr",
					Namespace: "test-ns",
					Annotations: map[string]string{
						resultsannotation.Stored:    "true",
						"hub.example.com/scheduled": "true",
					},
				},
				Status: pipelinev1.PipelineRunStatus{
					Status: duckv1.Status{
						Conditions: duckv1.Conditions{
							apis.Condition{
								Type:   apis.ConditionSucceeded,
								Status: corev1.ConditionTrue,
							},
						},
					},
					PipelineRunStatusFields: pipelinev1.PipelineRunStatusFields{
						CompletionTime: &metav1.Time{Time: time.Now()},
					},
				},
			},
			cfg: &reconciler.Config{
				StoreDeadline:            &storeDeadline,
				FinalizerRequeueInterval: finalizerRequeueInterval,
				RequiredAnnotations: map[string]reconciler.AnnotationRequirement{
					"hub.example.com/scheduled": {ExactMatch: true, Value: "true"},
					"syncer.example.com/synced": {ExactMatch: true, Value: "true"},
				},
			},
			want: controller.NewRequeueAfter(finalizerRequeueInterval),
		},
		{
			name: "required annotation present but wrong value - requeue",
			pr: &pipelinev1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pr",
					Namespace: "test-ns",
					Annotations: map[string]string{
						resultsannotation.Stored:    "true",
						"hub.example.com/scheduled": "false",
					},
				},
				Status: pipelinev1.PipelineRunStatus{
					Status: duckv1.Status{
						Conditions: duckv1.Conditions{
							apis.Condition{
								Type:   apis.ConditionSucceeded,
								Status: corev1.ConditionTrue,
							},
						},
					},
					PipelineRunStatusFields: pipelinev1.PipelineRunStatusFields{
						CompletionTime: &metav1.Time{Time: time.Now()},
					},
				},
			},
			cfg: &reconciler.Config{
				StoreDeadline:            &storeDeadline,
				FinalizerRequeueInterval: finalizerRequeueInterval,
				RequiredAnnotations:      map[string]reconciler.AnnotationRequirement{"hub.example.com/scheduled": {ExactMatch: true, Value: "true"}},
			},
			want: controller.NewRequeueAfter(finalizerRequeueInterval),
		},
		{
			name: "store deadline passed - required annotations ignored",
			pr: &pipelinev1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pr",
					Namespace: "test-ns",
					Annotations: map[string]string{
						resultsannotation.Stored: "true",
					},
				},
				Status: pipelinev1.PipelineRunStatus{
					Status: duckv1.Status{
						Conditions: duckv1.Conditions{
							apis.Condition{
								Type:   apis.ConditionSucceeded,
								Status: corev1.ConditionTrue,
							},
						},
					},
					PipelineRunStatusFields: pipelinev1.PipelineRunStatusFields{
						CompletionTime: &metav1.Time{Time: time.Now().Add(-2 * time.Hour)},
					},
				},
			},
			cfg: &reconciler.Config{
				StoreDeadline:            &storeDeadline,
				FinalizerRequeueInterval: finalizerRequeueInterval,
				RequiredAnnotations:      map[string]reconciler.AnnotationRequirement{"hub.example.com/scheduled": {ExactMatch: true, Value: "true"}},
			},
			want: nil,
		},
		{
			name: "verify finalizer requeue interval",
			pr: &pipelinev1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pr",
					Namespace: "test-ns",
				},
				Status: pipelinev1.PipelineRunStatus{
					Status: duckv1.Status{
						Conditions: duckv1.Conditions{
							apis.Condition{
								Type:   apis.ConditionSucceeded,
								Status: corev1.ConditionTrue,
							},
						},
					},
					PipelineRunStatusFields: pipelinev1.PipelineRunStatusFields{
						CompletionTime: &metav1.Time{Time: time.Now()},
					},
				},
			},
			cfg: &reconciler.Config{
				FinalizerRequeueInterval: finalizerRequeueInterval,
			},
			want: controller.NewRequeueAfter(finalizerRequeueInterval),
		},
		{
			name: "migration: merge-patch finalizer removed successfully",
			pr: &pipelinev1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-pr",
					Namespace:  "test-ns",
					Finalizers: []string{"results.tekton.dev/pipelinerun"},
					Annotations: map[string]string{
						resultsannotation.Stored: "true",
					},
					ManagedFields: mergePatchFinalizerManagedFields("results.tekton.dev/pipelinerun"),
				},
				Status: pipelinev1.PipelineRunStatus{
					Status: duckv1.Status{
						Conditions: duckv1.Conditions{
							apis.Condition{
								Type:   apis.ConditionSucceeded,
								Status: corev1.ConditionTrue,
							},
						},
					},
					PipelineRunStatusFields: pipelinev1.PipelineRunStatusFields{
						CompletionTime: &metav1.Time{Time: time.Now()},
					},
				},
			},
			cfg:  cfg,
			want: nil,
		},
		{
			name: "migration: merge-patch removal fails - requeue",
			pr: &pipelinev1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-pr",
					Namespace:  "test-ns",
					Finalizers: []string{"results.tekton.dev/pipelinerun"},
					Annotations: map[string]string{
						resultsannotation.Stored: "true",
					},
					ManagedFields: mergePatchFinalizerManagedFields("results.tekton.dev/pipelinerun"),
				},
				Status: pipelinev1.PipelineRunStatus{
					Status: duckv1.Status{
						Conditions: duckv1.Conditions{
							apis.Condition{
								Type:   apis.ConditionSucceeded,
								Status: corev1.ConditionTrue,
							},
						},
					},
					PipelineRunStatusFields: pipelinev1.PipelineRunStatusFields{
						CompletionTime: &metav1.Time{Time: time.Now()},
					},
				},
			},
			cfg:      cfg,
			patchErr: fmt.Errorf("connection refused"),
			want:     controller.NewRequeueAfter(finalizerRequeueInterval),
		},
		{
			name: "no migration: finalizer owned by SSA - no patch needed",
			pr: &pipelinev1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-pr",
					Namespace:  "test-ns",
					Finalizers: []string{"results.tekton.dev/pipelinerun"},
					Annotations: map[string]string{
						resultsannotation.Stored: "true",
					},
					ManagedFields: []metav1.ManagedFieldsEntry{{
						Operation: metav1.ManagedFieldsOperationApply,
						FieldsV1:  &metav1.FieldsV1{Raw: []byte(`{"f:metadata":{"f:finalizers":{".":{},"v:\"results.tekton.dev/pipelinerun\"":{}}}}`)},
					}},
				},
				Status: pipelinev1.PipelineRunStatus{
					Status: duckv1.Status{
						Conditions: duckv1.Conditions{
							apis.Condition{
								Type:   apis.ConditionSucceeded,
								Status: corev1.ConditionTrue,
							},
						},
					},
					PipelineRunStatusFields: pipelinev1.PipelineRunStatusFields{
						CompletionTime: &metav1.Time{Time: time.Now()},
					},
				},
			},
			cfg:  cfg,
			want: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			ctx = logging.WithLogger(ctx, zaptest.NewLogger(t).Sugar())

			r := &Reconciler{
				cfg: tc.cfg,
			}

			if tc.pr.ManagedFields != nil {
				fakeClient := fakeversioned.NewSimpleClientset(tc.pr)
				if tc.patchErr != nil {
					fakeClient.PrependReactor("patch", "pipelineruns", func(_ k8stesting.Action) (bool, runtime.Object, error) {
						return true, nil, tc.patchErr
					})
				}
				r.pipelineClient = fakeClient
			}

			got := r.finalize(ctx, tc.pr, tc.reconcileError)
			if !errors.Is(got, tc.want) {
				t.Errorf("finalize() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestFinalizeKindDisallowedManagedBy(t *testing.T) {
	for _, tc := range []struct {
		name string
		pr   *pipelinev1.PipelineRun
		cfg  *reconciler.Config
		want knativereconciler.Event
	}{
		{
			name: "disallowed managedBy - release finalizer",
			pr: &pipelinev1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-pr",
					Namespace:  "test-ns",
					Finalizers: []string{"results.tekton.dev/pipelinerun"},
				},
				Spec: pipelinev1.PipelineRunSpec{
					ManagedBy: ptr.To("custom-controller"),
				},
			},
			cfg: &reconciler.Config{
				AllowedManagedByValues: reconciler.ParseManagedByValues(""),
			},
			want: nil,
		},
		{
			name: "disallowed managedBy with merge-patch finalizer - release finalizer",
			pr: &pipelinev1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:          "test-pr",
					Namespace:     "test-ns",
					Finalizers:    []string{"results.tekton.dev/pipelinerun"},
					ManagedFields: mergePatchFinalizerManagedFields("results.tekton.dev/pipelinerun"),
				},
				Spec: pipelinev1.PipelineRunSpec{
					ManagedBy: ptr.To("custom-controller"),
				},
			},
			cfg: &reconciler.Config{
				AllowedManagedByValues: reconciler.ParseManagedByValues(""),
			},
			want: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			ctx = logging.WithLogger(ctx, zaptest.NewLogger(t).Sugar())

			fakeClient := fakeversioned.NewSimpleClientset(tc.pr)
			r := &Reconciler{
				cfg:            tc.cfg,
				pipelineClient: fakeClient,
			}
			got := r.FinalizeKind(ctx, tc.pr)
			if got != tc.want {
				t.Errorf("FinalizeKind() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAreAllUnderlyingRunsReadyForDeletion_WithCustomRuns(t *testing.T) {
	tests := []struct {
		name string
		in   *pipelinev1.PipelineRun
		want bool
	}{
		{
			name: "all CustomRuns are ready to be deleted",
			in: &pipelinev1.PipelineRun{
				Status: pipelinev1.PipelineRunStatus{
					PipelineRunStatusFields: pipelinev1.PipelineRunStatusFields{
						ChildReferences: []pipelinev1.ChildStatusReference{{
							TypeMeta: runtime.TypeMeta{
								Kind:       "CustomRun",
								APIVersion: "tekton.dev/v1beta1",
							},
							Name: "custom-foo",
						}},
					},
				},
			},
			want: true,
		},
		{
			name: "one CustomRun is ready, one TaskRun is not",
			in: &pipelinev1.PipelineRun{
				Status: pipelinev1.PipelineRunStatus{
					PipelineRunStatusFields: pipelinev1.PipelineRunStatusFields{
						ChildReferences: []pipelinev1.ChildStatusReference{{
							TypeMeta: runtime.TypeMeta{
								Kind:       "TaskRun",
								APIVersion: "tekton.dev/v1",
							},
							Name: "taskrun-bar",
						}, {
							TypeMeta: runtime.TypeMeta{
								Kind:       "CustomRun",
								APIVersion: "tekton.dev/v1beta1",
							},
							Name: "custom-foo",
						}},
					},
				},
			},
			want: false,
		},
		{
			name: "all mixed children (TaskRun and CustomRun) are ready",
			in: &pipelinev1.PipelineRun{
				Status: pipelinev1.PipelineRunStatus{
					PipelineRunStatusFields: pipelinev1.PipelineRunStatusFields{
						ChildReferences: []pipelinev1.ChildStatusReference{{
							TypeMeta: runtime.TypeMeta{
								Kind:       "TaskRun",
								APIVersion: "tekton.dev/v1",
							},
							Name: "taskrun-foo",
						}, {
							TypeMeta: runtime.TypeMeta{
								Kind:       "CustomRun",
								APIVersion: "tekton.dev/v1beta1",
							},
							Name: "custom-bar",
						}},
					},
				},
			},
			want: true,
		},
		{
			name: "consider that missing CustomRuns can be deleted",
			in: &pipelinev1.PipelineRun{
				Status: pipelinev1.PipelineRunStatus{
					PipelineRunStatusFields: pipelinev1.PipelineRunStatusFields{
						ChildReferences: []pipelinev1.ChildStatusReference{{
							TypeMeta: runtime.TypeMeta{
								Kind:       "CustomRun",
								APIVersion: "tekton.dev/v1beta1",
							},
							Name: "custom-missing",
						}},
					},
				},
			},
			want: true,
		},
	}

	taskRunIndexer := cache.NewIndexer(cache.DeletionHandlingMetaNamespaceKeyFunc, cache.Indexers{})
	customRunIndexer := cache.NewIndexer(cache.DeletionHandlingMetaNamespaceKeyFunc, cache.Indexers{})

	// Put TaskRuns into the indexer
	if err := taskRunIndexer.Add(&pipelinev1.TaskRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "taskrun-foo",
			Namespace: corev1.NamespaceDefault,
			Annotations: map[string]string{
				resultsannotation.ChildReadyForDeletion: "true",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	if err := taskRunIndexer.Add(&pipelinev1.TaskRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "taskrun-bar",
			Namespace: corev1.NamespaceDefault,
			// Missing ChildReadyForDeletion annotation
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Put CustomRuns into the indexer
	if err := customRunIndexer.Add(&pipelinev1beta1.CustomRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "custom-foo",
			Namespace: corev1.NamespaceDefault,
			Annotations: map[string]string{
				resultsannotation.ChildReadyForDeletion: "true",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	if err := customRunIndexer.Add(&pipelinev1beta1.CustomRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "custom-bar",
			Namespace: corev1.NamespaceDefault,
			Annotations: map[string]string{
				resultsannotation.ChildReadyForDeletion: "true",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reconciler := &Reconciler{
				taskRunLister:   pipelinev1listers.NewTaskRunLister(taskRunIndexer),
				customRunLister: pipelinev1beta1listers.NewCustomRunLister(customRunIndexer),
			}

			test.in.Namespace = corev1.NamespaceDefault

			ctx := context.Background()
			ctx = logging.WithLogger(ctx, zaptest.NewLogger(t).Sugar())
			got, err := reconciler.areAllChildRunsReadyForDeletion(ctx, test.in)
			if err != nil {
				t.Fatal(err)
			}

			if test.want != got {
				t.Fatalf("Want %t, but got %t", test.want, got)
			}
		})
	}
}
