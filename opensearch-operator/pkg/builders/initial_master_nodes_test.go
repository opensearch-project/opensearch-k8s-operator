package builders

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var _ = Describe("initial master nodes", func() {
	cluster := func(initialized bool, pools ...opensearchv1.NodePool) *opensearchv1.OpenSearchCluster {
		return &opensearchv1.OpenSearchCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "ns"},
			Spec: opensearchv1.ClusterSpec{
				General:   opensearchv1.GeneralConfig{Version: "2.7.0"},
				NodePools: pools,
			},
			Status: opensearchv1.ClusterStatus{Initialized: initialized},
		}
	}
	masters := opensearchv1.NodePool{Component: "masters", Replicas: 3, Roles: []string{"cluster_manager"}}
	idle := opensearchv1.NodePool{Component: "idle", Replicas: 0, Roles: []string{"cluster_manager"}}
	data := opensearchv1.NodePool{Component: "data", Replicas: 2, Roles: []string{"data"}}

	initialMastersEnv := func(sts *appsv1.StatefulSet) corev1.EnvVar {
		for _, e := range sts.Spec.Template.Spec.Containers[0].Env {
			if e.Name == "cluster.initial_master_nodes" {
				return e
			}
		}
		Fail("cluster.initial_master_nodes not set")
		return corev1.EnvVar{}
	}
	withBootstrapName := func(cr *opensearchv1.OpenSearchCluster, pool opensearchv1.NodePool) *appsv1.StatefulSet {
		sts := NewSTSForNodePool("admin", cr, pool, "hash", nil, nil)
		ApplyInitialMasterNodesEnv(sts, corev1.EnvVar{Name: "cluster.initial_master_nodes", Value: "demo-bootstrap-0"})
		return sts
	}

	It("lists pod-0 of each master pool that has replicas and skips the rest", func() {
		cm := NewInitialMasterNodesConfigMap(cluster(false, masters, idle, data))
		Expect(cm.Name).To(Equal("demo-initial-master-nodes"))
		Expect(cm.Data).To(HaveKeyWithValue("initial_master_nodes", "demo-masters-0"))
	})

	It("reads the setting from an optional ConfigMap key on every pool", func() {
		cr := cluster(false, masters, data)
		for _, pool := range []opensearchv1.NodePool{masters, data} {
			ref := initialMastersEnv(NewSTSForNodePool("admin", cr, pool, "hash", nil, nil)).ValueFrom.ConfigMapKeyRef
			Expect(ref.Name).To(Equal("demo-initial-master-nodes"))
			Expect(ref.Key).To(Equal("initial_master_nodes"))
			Expect(*ref.Optional).To(BeTrue())
		}
	})

	It("uses the bootstrap pod name while that pod exists and the cluster is not initialized", func() {
		cr := cluster(false, masters)
		env := ResolveInitialMasterNodesEnv(cr, nil, true)
		Expect(env.ValueFrom).To(BeNil())
		Expect(env.Value).To(Equal("demo-bootstrap-0"))
	})

	It("keeps the bootstrap pod name an older operator set on an initialized StatefulSet", func() {
		cr := cluster(true, masters)
		env := ResolveInitialMasterNodesEnv(cr, withBootstrapName(cr, masters), false)
		Expect(env.ValueFrom).To(BeNil())
		Expect(env.Value).To(Equal("demo-bootstrap-0"))
	})

	It("uses the ConfigMap once the bootstrap pod is gone", func() {
		cr := cluster(false, masters)
		env := ResolveInitialMasterNodesEnv(cr, withBootstrapName(cr, masters), false)
		Expect(env.ValueFrom.ConfigMapKeyRef).NotTo(BeNil())
	})

	It("does not keep a literal pod-0 name on an initialized StatefulSet", func() {
		cr := cluster(true, masters)
		existing := NewSTSForNodePool("admin", cr, masters, "hash", nil, nil)
		ApplyInitialMasterNodesEnv(existing, corev1.EnvVar{Name: "cluster.initial_master_nodes", Value: "demo-masters-0"})
		env := ResolveInitialMasterNodesEnv(cr, existing, false)
		Expect(env.ValueFrom.ConfigMapKeyRef).NotTo(BeNil())
	})

	It("keeps the old curl startup probe on an existing StatefulSet", func() {
		cr := cluster(true, masters)
		existing := NewSTSForNodePool("admin", cr, masters, "hash", nil, nil)
		existing.Spec.Template.Spec.Containers[0].StartupProbe.ProbeHandler = corev1.ProbeHandler{
			Exec: &corev1.ExecAction{Command: defaultCurlProbeCommand(cr)},
		}
		desired := NewSTSForNodePool("admin", cr, masters, "hash", nil, nil)
		delay := desired.Spec.Template.Spec.Containers[0].StartupProbe.InitialDelaySeconds
		KeepLegacyStartupProbeHandler(desired, existing, cr)
		probe := desired.Spec.Template.Spec.Containers[0].StartupProbe
		Expect(probe.TCPSocket).To(BeNil())
		Expect(probe.Exec.Command).To(Equal(defaultCurlProbeCommand(cr)))
		Expect(probe.InitialDelaySeconds).To(Equal(delay))
	})

	It("leaves the TCP startup probe when the existing command is not the old curl default", func() {
		cr := cluster(true, masters)
		existing := NewSTSForNodePool("admin", cr, masters, "hash", nil, nil)
		existing.Spec.Template.Spec.Containers[0].StartupProbe.ProbeHandler = corev1.ProbeHandler{
			Exec: &corev1.ExecAction{Command: []string{"/bin/true"}},
		}
		desired := NewSTSForNodePool("admin", cr, masters, "hash", nil, nil)
		KeepLegacyStartupProbeHandler(desired, existing, cr)
		Expect(desired.Spec.Template.Spec.Containers[0].StartupProbe.TCPSocket).NotTo(BeNil())
		Expect(desired.Spec.Template.Spec.Containers[0].StartupProbe.Exec).To(BeNil())
	})
})
