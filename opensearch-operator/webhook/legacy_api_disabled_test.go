package webhook

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	opsterv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

type createValidator interface {
	ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error)
}

// Without legacy RBAC, a cached Get on opensearch.opster.io blocks until the admission call times out.
var _ = Describe("Validators with the legacy API disabled", func() {
	meta := metav1.ObjectMeta{Name: "obj", Namespace: "default"}
	ref := corev1.LocalObjectReference{Name: "missing-cluster"}

	DescribeTable("reject a missing cluster without looking up the legacy API group",
		func(newValidator func(client.Client, bool) createValidator, obj runtime.Object) {
			for _, disabled := range []bool{true, false} {
				scheme := runtime.NewScheme()
				Expect(opensearchv1.AddToScheme(scheme)).To(Succeed())
				Expect(opsterv1.AddToScheme(scheme)).To(Succeed())
				legacyGet := false
				c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*opsterv1.OpenSearchCluster); ok {
							legacyGet = true
						}
						return c.Get(ctx, key, obj, opts...)
					},
				}).Build()

				_, err := newValidator(c, disabled).ValidateCreate(context.Background(), obj)
				Expect(err).To(MatchError(ContainSubstring("not found")), "legacy API disabled=%v", disabled)
				Expect(legacyGet).To(Equal(!disabled), "legacy API disabled=%v", disabled)
			}
		},
		Entry("user", func(c client.Client, d bool) createValidator {
			return &OpenSearchUserValidator{Client: c, LegacyAPIDisabled: d}
		}, &opensearchv1.OpensearchUser{ObjectMeta: meta, Spec: opensearchv1.OpensearchUserSpec{OpensearchRef: ref}}),
		Entry("role", func(c client.Client, d bool) createValidator {
			return &OpenSearchRoleValidator{Client: c, LegacyAPIDisabled: d}
		}, &opensearchv1.OpensearchRole{ObjectMeta: meta, Spec: opensearchv1.OpensearchRoleSpec{OpensearchRef: ref}}),
		Entry("tenant", func(c client.Client, d bool) createValidator {
			return &OpenSearchTenantValidator{Client: c, LegacyAPIDisabled: d}
		}, &opensearchv1.OpensearchTenant{ObjectMeta: meta, Spec: opensearchv1.OpensearchTenantSpec{OpensearchRef: ref}}),
		Entry("user role binding", func(c client.Client, d bool) createValidator {
			return &OpenSearchUserRoleBindingValidator{Client: c, LegacyAPIDisabled: d}
		}, &opensearchv1.OpensearchUserRoleBinding{ObjectMeta: meta, Spec: opensearchv1.OpensearchUserRoleBindingSpec{OpensearchRef: ref}}),
		Entry("action group", func(c client.Client, d bool) createValidator {
			return &OpenSearchActionGroupValidator{Client: c, LegacyAPIDisabled: d}
		}, &opensearchv1.OpensearchActionGroup{ObjectMeta: meta, Spec: opensearchv1.OpensearchActionGroupSpec{OpensearchRef: ref}}),
		Entry("ISM policy", func(c client.Client, d bool) createValidator {
			return &OpenSearchISMPolicyValidator{Client: c, LegacyAPIDisabled: d}
		}, &opensearchv1.OpenSearchISMPolicy{ObjectMeta: meta, Spec: opensearchv1.OpenSearchISMPolicySpec{OpensearchRef: ref}}),
		Entry("index template", func(c client.Client, d bool) createValidator {
			return &OpenSearchIndexTemplateValidator{Client: c, LegacyAPIDisabled: d}
		}, &opensearchv1.OpensearchIndexTemplate{ObjectMeta: meta, Spec: opensearchv1.OpensearchIndexTemplateSpec{OpensearchRef: ref}}),
		Entry("component template", func(c client.Client, d bool) createValidator {
			return &OpenSearchComponentTemplateValidator{Client: c, LegacyAPIDisabled: d}
		}, &opensearchv1.OpensearchComponentTemplate{ObjectMeta: meta, Spec: opensearchv1.OpensearchComponentTemplateSpec{OpensearchRef: ref}}),
		Entry("snapshot policy", func(c client.Client, d bool) createValidator {
			return &OpenSearchSnapshotPolicyValidator{Client: c, LegacyAPIDisabled: d}
		}, &opensearchv1.OpensearchSnapshotPolicy{ObjectMeta: meta, Spec: opensearchv1.OpensearchSnapshotPolicySpec{OpensearchRef: ref}}),
	)
})
