package controllers

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	opsterv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/v1"
)

// With the legacy API disabled the operator has no RBAC on opensearch.opster.io, so a cached
// Get on a still-installed legacy CRD blocks on an informer that never syncs, hanging the worker.
func TestClusterReconcileSkipsLegacyLookupWhenLegacyAPIDisabled(t *testing.T) {
	for _, tc := range []struct {
		name              string
		legacyAPIDisabled bool
		wantLegacyGet     bool
	}{
		{name: "legacy API disabled", legacyAPIDisabled: true, wantLegacyGet: false},
		{name: "legacy API enabled", legacyAPIDisabled: false, wantLegacyGet: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := opensearchv1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			if err := opsterv1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			legacyGet := false
			c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*opsterv1.OpenSearchCluster); ok {
						legacyGet = true
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build()
			r := &OpenSearchClusterReconciler{Client: c, Scheme: scheme, LegacyAPIDisabled: tc.legacyAPIDisabled}

			res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "deleted"}})
			if err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}
			if res != (ctrl.Result{}) {
				t.Errorf("Reconcile() result = %+v, want empty", res)
			}
			if legacyGet != tc.wantLegacyGet {
				t.Errorf("legacy OpenSearchCluster Get called = %v, want %v", legacyGet, tc.wantLegacyGet)
			}
		})
	}
}
