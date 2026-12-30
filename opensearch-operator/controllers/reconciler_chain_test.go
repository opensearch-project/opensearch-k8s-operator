package controllers

import (
	"errors"
	"slices"
	"testing"

	"github.com/go-logr/logr"
	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconcilers"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
)

func TestRunReconcilerChainOnClusterError(t *testing.T) {
	t.Parallel()

	instance := &opensearchv1.OpenSearchCluster{ObjectMeta: metav1.ObjectMeta{Name: "os", Namespace: "ns"}}
	resizeErr := errors.New("resize pvc ns/data-os-nodes-0: storage class does not allow volume expansion")

	for _, tc := range []struct {
		name       string
		clusterErr error
		wantRan    []string
		wantFailed bool
	}{
		{
			name:       "a PVC that can't be resized does not stop the chain",
			clusterErr: reconcilers.AsTerminal(resizeErr),
			wantRan:    []string{"cluster", "scaler", "upgrade"},
		},
		{
			name:       "any other cluster error still stops it",
			clusterErr: errors.New("update statefulset os-nodes: conflict"),
			wantRan:    []string{"cluster"},
			wantFailed: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var ran []string
			step := func(name string, err error) reconcilers.NamedComponentReconciler {
				return reconcilers.NamedComponentReconciler{Name: name, Func: func() (ctrl.Result, error) {
					ran = append(ran, name)
					return ctrl.Result{}, err
				}}
			}

			result, pass := runReconcilerChain([]reconcilers.NamedComponentReconciler{
				step("cluster", tc.clusterErr),
				step("scaler", nil),
				step("upgrade", nil),
			}, instance, logr.Discard())

			if !slices.Equal(ran, tc.wantRan) {
				t.Fatalf("ran %v, want %v", ran, tc.wantRan)
			}
			if got := pass.Failure != nil; got != tc.wantFailed {
				t.Fatalf("pass.Failure = %v, want failure: %v", pass.Failure, tc.wantFailed)
			}
			if tc.wantFailed {
				return
			}
			if pass.Terminal == nil || pass.Terminal.Reconciler != "cluster" {
				t.Fatalf("pass.Terminal = %v, want the cluster error", pass.Terminal)
			}
			if result.RequeueAfter == 0 {
				t.Fatalf("result = %+v, want a requeue so the resize is retried", result)
			}
		})
	}
}
