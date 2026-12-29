package controllers

import (
	"context"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/helpers"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// MarkStsReady simulates the StatefulSet controller by marking the current spec observed and every replica
// updated, ready and available for all StatefulSets in the given namespace, and by creating ready pods for each ordinal.
// Envtest has no StatefulSet controller, and the scaler and rolling-restart reconcilers derive readiness from pods
// (ReadyReplicasForNodePool), not from StatefulSet status alone.
func MarkStsReady(k8sClient client.Client, namespace string) error {
	stsList := &appsv1.StatefulSetList{}
	if err := k8sClient.List(context.Background(), stsList, client.InNamespace(namespace)); err != nil {
		return err
	}
	for i := range stsList.Items {
		sts := &stsList.Items[i]
		if sts.Spec.Replicas == nil {
			continue
		}
		replicas := *sts.Spec.Replicas
		sts.Status.ObservedGeneration = sts.Generation
		sts.Status.Replicas = replicas
		sts.Status.UpdatedReplicas = replicas
		sts.Status.ReadyReplicas = replicas
		sts.Status.AvailableReplicas = replicas
		if err := k8sClient.Status().Update(context.Background(), sts); err != nil {
			return err
		}
		if err := markPodsReadyForStatefulSet(k8sClient, sts); err != nil {
			return err
		}
	}
	return nil
}

// dataVolumeForPod returns the data volume the StatefulSet controller would give the pod: the
// claim from the "data" volume claim template, or the template's "data" volume.
func dataVolumeForPod(sts *appsv1.StatefulSet, podName string) []corev1.Volume {
	for _, claim := range sts.Spec.VolumeClaimTemplates {
		if claim.Name == "data" {
			return []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data-" + podName},
			}}}
		}
	}
	for _, volume := range sts.Spec.Template.Spec.Volumes {
		if volume.Name == "data" {
			return []corev1.Volume{volume}
		}
	}
	return nil
}

// markPodsReadyForStatefulSet creates or updates one Ready pod per ordinal so pod-level readiness matches Spec.Replicas.
// Labels come from the StatefulSet so ListPodsForNodePool finds them.
func markPodsReadyForStatefulSet(k8sClient client.Client, sts *appsv1.StatefulSet) error {
	replicas := int32(0)
	if sts.Spec.Replicas != nil {
		replicas = *sts.Spec.Replicas
	}
	labels := map[string]string{}
	if sts.Spec.Selector != nil {
		for k, v := range sts.Spec.Selector.MatchLabels {
			labels[k] = v
		}
	}
	if cluster, ok := sts.Labels[helpers.ClusterLabel]; ok {
		labels[helpers.ClusterLabel] = cluster
	}
	if pool, ok := sts.Labels[helpers.NodePoolLabel]; ok {
		labels[helpers.NodePoolLabel] = pool
	}

	for ordinal := int32(0); ordinal < replicas; ordinal++ {
		podName := fmt.Sprintf("%s-%d", sts.Name, ordinal)
		pod := &corev1.Pod{}
		err := k8sClient.Get(context.Background(), client.ObjectKey{Namespace: sts.Namespace, Name: podName}, pod)
		if errors.IsNotFound(err) {
			pod = &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      podName,
					Namespace: sts.Namespace,
					Labels:    labels,
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "opensearch",
						Image: "opensearchproject/opensearch:latest",
					}},
					Volumes: dataVolumeForPod(sts, podName),
				},
			}
			if err := k8sClient.Create(context.Background(), pod); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}

		pod.Status.Phase = corev1.PodRunning
		pod.Status.Conditions = []corev1.PodCondition{{
			Type:   corev1.PodReady,
			Status: corev1.ConditionTrue,
		}}
		if err := k8sClient.Status().Update(context.Background(), pod); err != nil {
			return err
		}
	}

	// Drop ordinals the StatefulSet no longer asks for so ReadyReplicasForNodePool
	// matches Spec.Replicas after a scale-down.
	for ordinal := replicas; ; ordinal++ {
		podName := fmt.Sprintf("%s-%d", sts.Name, ordinal)
		pod := &corev1.Pod{}
		err := k8sClient.Get(context.Background(), client.ObjectKey{Namespace: sts.Namespace, Name: podName}, pod)
		if errors.IsNotFound(err) {
			break
		}
		if err != nil {
			return err
		}
		if err := k8sClient.Delete(context.Background(), pod); err != nil && !errors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

func CreateNamespace(k8sClient client.Client, cluster *opensearchv1.OpenSearchCluster) error {
	ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: cluster.Name}}
	return k8sClient.Create(context.Background(), &ns)
}

func IsCreated(ctx context.Context, k8sClient client.Client, obj client.Object) bool {
	if err := k8sClient.Get(ctx, client.ObjectKey{
		Namespace: obj.GetNamespace(),
		Name:      obj.GetName(),
	}, obj); err != nil {
		return false
	}
	return true
}

func IsNsDeleted(k8sClient client.Client, namespace corev1.Namespace) bool {
	ns := corev1.Namespace{}
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Name: namespace.Name}, &ns); err == nil {
		return ns.Status.Phase == "Terminating"
	}
	return true
}

func IsNsCreated(k8sClient client.Client, name string) bool {
	ns := corev1.Namespace{}
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Name: name}, &ns); err == nil {
		return true
	} else {
		return false
	}
}

func IsSTSDeleted(k8sClient client.Client, name string, namespace string) bool {
	sts := appsv1.StatefulSet{}
	err := k8sClient.Get(context.Background(), client.ObjectKey{Name: name, Namespace: namespace}, &sts)
	return err != nil
}

func IsDeploymentDeleted(k8sClient client.Client, name string, namespace string) bool {
	deployment := appsv1.Deployment{}
	err := k8sClient.Get(context.Background(), client.ObjectKey{Name: name, Namespace: namespace}, &deployment)
	return err != nil
}

func IsServiceDeleted(k8sClient client.Client, name string, namespace string) bool {
	service := corev1.Service{}
	err := k8sClient.Get(context.Background(), client.ObjectKey{Name: name, Namespace: namespace}, &service)
	return err != nil
}

func IsSecretDeleted(k8sClient client.Client, name string, namespace string) bool {
	service := corev1.Secret{}
	err := k8sClient.Get(context.Background(), client.ObjectKey{Name: name, Namespace: namespace}, &service)
	return err != nil
}

func IsConfigMapDeleted(k8sClient client.Client, name string, namespace string) bool {
	service := corev1.ConfigMap{}
	err := k8sClient.Get(context.Background(), client.ObjectKey{Name: name, Namespace: namespace}, &service)
	return err != nil
}

func HasOwnerReference(object client.Object, owner *opensearchv1.OpenSearchCluster) bool {
	for _, ownerRef := range object.GetOwnerReferences() {
		if ownerRef.Name == owner.Name {
			return true
		}
	}
	return false
}

func ArrayElementContains(array []string, content string) bool {
	for _, element := range array {
		if strings.Contains(element, content) {
			return true
		}
	}
	return false
}

func ComposeOpensearchCrd(clusterName string, namespace string) opensearchv1.OpenSearchCluster {
	OpensearchCluster := &opensearchv1.OpenSearchCluster{
		TypeMeta: metav1.TypeMeta{
			Kind:       "OpenSearchCluster",
			APIVersion: "opensearch.org/v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      clusterName,
			Namespace: namespace,
		},
		Spec: opensearchv1.ClusterSpec{
			General: opensearchv1.GeneralConfig{
				Monitoring: opensearchv1.MonitoringConfig{
					Enable:         true,
					ScrapeInterval: "35s",
					TLSConfig:      &opensearchv1.MonitoringConfigTLS{InsecureSkipVerify: true, ServerName: "foo.bar"},
					Labels: map[string]string{
						"foo": "bar",
					},
				},
				HttpPort:       9200,
				Vendor:         "opensearch",
				Version:        "2.0.0",
				ServiceName:    "es-svc",
				ServiceAccount: "default",
				PluginsList:    []string{"http://foo-plugin-1.0.0"},
				AdditionalConfig: map[string]string{
					"foo": "bar",
				},
				AdditionalVolumes: []opensearchv1.AdditionalVolume{
					{
						Name: "test-secret",
						Path: "/opt/test-secret",
						Secret: &corev1.SecretVolumeSource{
							SecretName: "test-secret",
						},
						RestartPods: false,
					},
					{
						Name: "test-cm",
						Path: "/opt/test-cm",
						ConfigMap: &corev1.ConfigMapVolumeSource{
							LocalObjectReference: corev1.LocalObjectReference{
								Name: "test-cm",
							},
						},
						RestartPods: true,
					},
					{
						Name:        "test-emptydir",
						Path:        "/tmp/",
						EmptyDir:    &corev1.EmptyDirVolumeSource{},
						RestartPods: false,
					},
					{
						Name: "test-projected-token",
						Path: "/opt/test-projected",
						Projected: &corev1.ProjectedVolumeSource{
							Sources: []corev1.VolumeProjection{{
								ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
									Path: "token",
								},
							}},
						},
						RestartPods: false,
					},
				},
			},
			ConfMgmt: opensearchv1.ConfMgmt{
				AutoScaler:  false,
				VerUpdate:   false,
				SmartScaler: false,
			},
			Bootstrap: opensearchv1.BootstrapConfig{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("125m"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
					},
				},
				Tolerations: []corev1.Toleration{{
					Effect:   "NoSchedule",
					Key:      "foo",
					Operator: "Equal",
					Value:    "bar",
				}},
			},
			Dashboards: opensearchv1.DashboardsConfig{
				Enable:   true,
				Replicas: ptr.To(int32(3)),
				Version:  "2.0.0",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("500m"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
					},
				},
				Tolerations: []corev1.Toleration{{
					Effect:   "NoSchedule",
					Key:      "foo",
					Operator: "Equal",
					Value:    "bar",
				}},
				NodeSelector: map[string]string{
					"foo": "bar",
				},
				Affinity: &corev1.Affinity{},
			},
			NodePools: []opensearchv1.NodePool{{
				Component: "master",
				Pdb: &opensearchv1.PdbConfig{
					Enable: true,
					MinAvailable: &intstr.IntOrString{
						IntVal: 3,
					},
				},
				Replicas: 3,
				DiskSize: resource.MustParse("32Gi"),
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("500m"),
						corev1.ResourceMemory: resource.MustParse("2Gi"),
					},
				},
				Labels: map[string]string{
					"role": "master",
				},
				TopologySpreadConstraints: []corev1.TopologySpreadConstraint{{
					MaxSkew:           1,
					TopologyKey:       "zone",
					WhenUnsatisfiable: "DoNotSchedule",
					LabelSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"role": "master",
						},
					},
				}},
				Roles: []string{
					"master",
					"data",
				},
				Persistence: &opensearchv1.PersistenceConfig{PersistenceSource: opensearchv1.PersistenceSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			}, {
				Component: "nodes",
				Replicas:  3,
				DiskSize:  resource.MustParse("32Gi"),
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("500m"),
						corev1.ResourceMemory: resource.MustParse("2Gi"),
					},
				},
				Roles: []string{
					"data",
				},
				Persistence: &opensearchv1.PersistenceConfig{PersistenceSource: opensearchv1.PersistenceSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			}, {
				Component: "client",
				Replicas:  3,
				DiskSize:  resource.MustParse("32Gi"),
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("500m"),
						corev1.ResourceMemory: resource.MustParse("2Gi"),
					},
				},
				Roles: []string{
					"data",
					"ingest",
				},
				AdditionalConfig: map[string]string{
					"baz": "bat",
				},
				Labels: map[string]string{
					"quux": "quut",
				},
				Env: []corev1.EnvVar{
					{Name: "qux", Value: "qut"},
					{Name: "quuxe", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.labels['quux']"}}},
				},
				Persistence: &opensearchv1.PersistenceConfig{PersistenceSource: opensearchv1.PersistenceSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			}},
		},
		Status: opensearchv1.ClusterStatus{
			ComponentsStatus: []opensearchv1.ComponentStatus{
				{
					Component:   "",
					Status:      "",
					Description: "",
				},
			},
		},
	}
	return *OpensearchCluster
}
