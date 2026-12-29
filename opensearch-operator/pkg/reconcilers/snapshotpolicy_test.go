package reconcilers

import (
	"context"
	"fmt"
	"net/http"

	"k8s.io/utils/ptr"

	"github.com/jarcoal/httpmock"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/mocks/github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconcilers/k8s"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/opensearch-gateway/requests"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/opensearch-gateway/responses"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/helpers"
	"github.com/stretchr/testify/mock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

var _ = Describe("snapshot policy reconciler", func() {
	var (
		transport  *httpmock.MockTransport
		reconciler *SnapshotPolicyReconciler
		instance   *opensearchv1.OpensearchSnapshotPolicy
		recorder   *record.FakeRecorder
		mockClient *k8s.MockK8sClient

		// Objects
		cluster    *opensearchv1.OpenSearchCluster
		clusterUrl string
	)

	BeforeEach(func() {
		mockClient = k8s.NewMockK8sClient(GinkgoT())
		transport = httpmock.NewMockTransport()
		transport.RegisterNoResponder(httpmock.NewNotFoundResponder(failMessage))
		instance = &opensearchv1.OpensearchSnapshotPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-policy",
				Namespace: "test-policy",
				UID:       types.UID("testuid"),
			},
			Spec: opensearchv1.OpensearchSnapshotPolicySpec{
				PolicyName: "test-policy",
				OpensearchRef: corev1.LocalObjectReference{
					Name: "test-cluster",
				},
			},
			Status: opensearchv1.OpensearchSnapshotPolicyStatus{
				SnapshotPolicyName: "test-policy",
			},
		}

		cluster = &opensearchv1.OpenSearchCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "test-policy",
			},
			Spec: opensearchv1.ClusterSpec{
				General: opensearchv1.GeneralConfig{
					ServiceName: "test-cluster",
					HttpPort:    9200,
				},
				NodePools: []opensearchv1.NodePool{
					{
						Component: "node",
						Roles: []string{
							"master",
							"data",
						},
					},
				},
			},
		}
		clusterUrl = fmt.Sprintf("%s/", helpers.ClusterURL(cluster))
		// Mock admin credentials secret for all tests (available when CreateClientForCluster is invoked)
		adminSecret := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster-admin-password",
				Namespace: "test-policy",
			},
			Data: map[string][]byte{
				"username": []byte("admin"),
				"password": []byte("admin"),
			},
		}
		mockClient.On("GetSecret", "test-cluster-admin-password", "test-policy").Return(func(string, string) corev1.Secret {
			return adminSecret
		}, nil).Maybe()
	})

	JustBeforeEach(func() {
		options := ReconcilerOptions{}
		options.apply(WithOSClientTransport(transport), WithUpdateStatus(false))
		reconciler = &SnapshotPolicyReconciler{
			client:            mockClient,
			ctx:               context.Background(),
			ReconcilerOptions: options,
			recorder:          recorder,
			instance:          instance,
			logger:            log.FromContext(context.Background()),
		}
	})

	When("cluster doesn't exist", func() {
		BeforeEach(func() {
			instance.Spec.OpensearchRef.Name = "doesnotexist"
			mockClient.EXPECT().GetOpenSearchCluster(mock.Anything, mock.Anything).Return(opensearchv1.OpenSearchCluster{}, NotFoundError())
			recorder = record.NewFakeRecorder(1)
		})
		It("should wait he cluster to exist", func() {
			go func() {
				defer GinkgoRecover()
				defer close(recorder.Events)
				result, err := reconciler.Reconcile()
				Expect(err).NotTo(HaveOccurred())
				Expect(result.Requeue).To(BeTrue())
			}()
			var events []string
			for msg := range recorder.Events {
				events = append(events, msg)
			}
			Expect(len(events)).To(Equal(1))
			Expect(events[0]).To(Equal(fmt.Sprintf("Normal %s waiting for opensearch cluster to exist", opensearchPending)))
		})
	})

	When("cluster is not ready", func() {
		BeforeEach(func() {
			recorder = record.NewFakeRecorder(1)
			mockClient.EXPECT().GetOpenSearchCluster(mock.Anything, mock.Anything).Return(*cluster, nil)
		})
		It("should emit a unit test event and requeue", func() {
			go func() {
				defer GinkgoRecover()
				defer close(recorder.Events)
				result, err := reconciler.Reconcile()
				Expect(err).NotTo(HaveOccurred())
				Expect(result.Requeue).To(BeTrue())
			}()
			var events []string
			for msg := range recorder.Events {
				events = append(events, msg)
			}
			Expect(len(events)).To(Equal(1))
			Expect(events[0]).To(Equal(fmt.Sprintf("Normal %s waiting for opensearch cluster status to be running", opensearchPending)))
		})
	})

	When("cluster is stopped", func() {
		BeforeEach(func() {
			recorder = record.NewFakeRecorder(1)
			// A stopped cluster keeps the phase it had while running.
			cluster.Status.Phase = opensearchv1.PhaseRunning
			cluster.Status.ComponentsStatus = []opensearchv1.ComponentStatus{{Component: helpers.StopComponent, Status: helpers.StopStatusStopped}}
			mockClient.EXPECT().GetOpenSearchCluster(mock.Anything, mock.Anything).Return(*cluster, nil)
		})
		It("should emit a unit test event and requeue", func() {
			go func() {
				defer GinkgoRecover()
				defer close(recorder.Events)
				result, err := reconciler.Reconcile()
				Expect(err).NotTo(HaveOccurred())
				Expect(result.Requeue).To(BeTrue())
			}()
			var events []string
			for msg := range recorder.Events {
				events = append(events, msg)
			}
			Expect(len(events)).To(Equal(1))
			Expect(events[0]).To(Equal(fmt.Sprintf("Normal %s waiting for opensearch cluster status to be running", opensearchPending)))
		})
	})

	Context("cluster is ready", func() {
		extraContextCalls := 1
		BeforeEach(func() {
			cluster.Status.Phase = opensearchv1.PhaseRunning
			cluster.Status.ComponentsStatus = []opensearchv1.ComponentStatus{}
			mockClient.EXPECT().GetOpenSearchCluster(mock.Anything, mock.Anything).Return(*cluster, nil)
			recorder = record.NewFakeRecorder(1)

			transport.RegisterResponder(
				http.MethodGet,
				clusterUrl,
				httpmock.NewStringResponder(200, "OK").Times(2, failMessage),
			)

			transport.RegisterResponder(
				http.MethodHead,
				clusterUrl,
				httpmock.NewStringResponder(200, "OK").Once(failMessage),
			)
		})

		When("cluster reference mismatch", func() {
			BeforeEach(func() {
				managedCluster := types.UID("different-uid")
				instance.Status.ManagedCluster = &managedCluster
			})

			It("should emit a unit test event and not requeue", func() {
				go func() {
					defer GinkgoRecover()
					defer close(recorder.Events)
					result, err := reconciler.Reconcile()
					Expect(err).To(HaveOccurred())
					Expect(result.Requeue).To(BeFalse())
				}()
				var events []string
				for msg := range recorder.Events {
					events = append(events, msg)
				}
				Expect(len(events)).To(Equal(1))
				Expect(events[0]).To(Equal(fmt.Sprintf("Warning %s cannot change the cluster a resource refers to", opensearchRefMismatch)))
			})
		})

		When("policy does not exist in opensearch", func() {
			BeforeEach(func() {
				mockClient.EXPECT().UdateObjectStatus(mock.Anything, mock.Anything).Return(nil)

				transport.RegisterResponder(
					http.MethodGet,
					fmt.Sprintf(
						"%s_plugins/_sm/policies/%s",
						clusterUrl,
						instance.Name,
					),
					httpmock.NewStringResponder(404, "Not Found").Once(),
				)
				transport.RegisterResponder(
					http.MethodPost,
					fmt.Sprintf(
						"%s_plugins/_sm/policies/%s",
						clusterUrl,
						instance.Name,
					),
					httpmock.NewStringResponder(200, "OK").Once(),
				)
			})
			It("should create the policy, emit a unit test event, and requeue", func() {
				go func() {
					defer GinkgoRecover()
					defer close(recorder.Events)
					result, err := reconciler.Reconcile()
					Expect(err).ToNot(HaveOccurred())
					Expect(result.Requeue).To(BeTrue())
				}()
				var events []string
				for msg := range recorder.Events {
					events = append(events, msg)
				}
				Expect(len(events)).To(Equal(1))
				Expect(events[0]).To(Equal(fmt.Sprintf("Normal %s policy successfully created in OpenSearch Cluster", opensearchAPIUpdated)))
			})
		})

		When("failed to get policy from opensearch api", func() {
			BeforeEach(func() {
				transport.RegisterResponder(
					http.MethodGet,
					fmt.Sprintf(
						"%s_plugins/_sm/policies/%s",
						clusterUrl,
						instance.Name,
					),
					httpmock.NewErrorResponder(fmt.Errorf("failed to get policy")).Once(),
				)
			})
			It("should emit a unit test event, requeue, and return an error", func() {
				go func() {
					defer GinkgoRecover()
					defer close(recorder.Events)
					result, err := reconciler.Reconcile()
					Expect(err).To(HaveOccurred())
					Expect(result.Requeue).To(BeTrue())
				}()
				var events []string
				for msg := range recorder.Events {
					events = append(events, msg)
				}
				Expect(len(events)).To(Equal(1))
				Expect(events[0]).To(Equal(fmt.Sprintf("Warning %s failed to get the snapshot policy from Opensearch API", opensearchAPIError)))
			})
		})

		Context("policy exists in opensearch", func() {
			BeforeEach(func() {
				instance.Spec.PolicyName = "test-policy-name"
				instance.Status.SnapshotPolicyName = "test-policy-name"

				transport.RegisterResponder(
					http.MethodGet,
					fmt.Sprintf(
						"%s_plugins/_sm/policies/%s",
						clusterUrl,
						instance.Spec.PolicyName,
					),
					httpmock.NewJsonResponderOrPanic(200, responses.GetSnapshotPolicyResponse{
						PolicyId: "test-policy-name-sm-policy",
						Policy: requests.SnapshotPolicySpec{
							PolicyName:  "test-policy-name",
							Description: ptr.To("test-policy-name sample description"),
						},
					}).Once(),
				)
			})

			When("existing status is nil", func() {
				BeforeEach(func() {
					mockClient.EXPECT().UdateObjectStatus(mock.Anything, mock.Anything).Return(nil)
					instance.Status.ExistingSnapshotPolicy = nil
				})

				It("should emit a unit test event and requeue", func() {
					go func() {
						defer GinkgoRecover()
						defer close(recorder.Events)
						result, err := reconciler.Reconcile()
						Expect(err).ToNot(HaveOccurred())
						Expect(result.Requeue).To(BeTrue())
						// Confirm all responders have been called
						Expect(transport.GetTotalCallCount()).To(Equal(transport.NumResponders() + extraContextCalls))
					}()
					var events []string
					for msg := range recorder.Events {
						events = append(events, msg)
					}
					Expect(len(events)).To(Equal(1))
					Expect(events[0]).To(Equal(fmt.Sprintf("Warning %s the Snapshot policy already exists in the OpenSearch cluster", opensearchSnapshotPolicyExists)))
				})
			})

			When("existing status is nil but a concurrent status write already set it", func() {
				JustBeforeEach(func() {
					reconciler.updateStatus = ptr.To(true)
				})

				BeforeEach(func() {
					instance.Spec.Description = ptr.To("test-policy-name sample description")
					instance.Status.ExistingSnapshotPolicy = nil
					mockClient.EXPECT().UdateObjectStatus(mock.Anything, mock.Anything).RunAndReturn(
						func(obj client.Object, f func(client.Object)) error {
							f(obj)
							return nil
						},
					).Once()
					mockClient.EXPECT().UdateObjectStatus(mock.Anything, mock.Anything).RunAndReturn(
						func(obj client.Object, f func(client.Object)) error {
							obj.(*opensearchv1.OpensearchSnapshotPolicy).Status.ExistingSnapshotPolicy = ptr.To(false)
							f(obj)
							return nil
						},
					).Once()
					mockClient.EXPECT().UdateObjectStatus(mock.Anything, mock.Anything).RunAndReturn(
						func(obj client.Object, f func(client.Object)) error {
							f(obj)
							return nil
						},
					)
				})

				It("takes the managed path instead of returning ignored", func() {
					go func() {
						defer GinkgoRecover()
						defer close(recorder.Events)
						_, err := reconciler.Reconcile()
						Expect(err).ToNot(HaveOccurred())
						Expect(instance.Status.ExistingSnapshotPolicy).ToNot(BeNil())
						Expect(*instance.Status.ExistingSnapshotPolicy).To(BeFalse())
						Expect(instance.Status.State).ToNot(Equal(opensearchv1.OpensearchSnapshotPolicyIgnored))
					}()
					var events []string
					for msg := range recorder.Events {
						events = append(events, msg)
					}
					Expect(events).To(ContainElement(fmt.Sprintf("Normal %s policy is in sync", opensearchAPIUnchanged)))
					Expect(events).ToNot(ContainElement(fmt.Sprintf("Warning %s the Snapshot policy already exists in the OpenSearch cluster", opensearchSnapshotPolicyExists)))
				})
			})

			When("existing status is true", func() {
				BeforeEach(func() {
					mockClient.EXPECT().UdateObjectStatus(mock.Anything, mock.Anything).Return(nil)
					instance.Status.ExistingSnapshotPolicy = ptr.To(true)
				})

				It("should emit a unit test event and requeue", func() {
					go func() {
						defer GinkgoRecover()
						defer close(recorder.Events)
						result, err := reconciler.Reconcile()
						Expect(err).ToNot(HaveOccurred())
						Expect(result.Requeue).To(BeTrue())
						// Confirm all responders have been called
						Expect(transport.GetTotalCallCount()).To(Equal(transport.NumResponders() + extraContextCalls))
					}()
					var events []string
					for msg := range recorder.Events {
						events = append(events, msg)
					}
					Expect(len(events)).To(Equal(1))
					Expect(events[0]).To(Equal(fmt.Sprintf("Warning %s the Snapshot policy already exists in the OpenSearch cluster", opensearchSnapshotPolicyExists)))
				})
			})

			Context("existing status is false", func() {
				BeforeEach(func() {
					instance.Status.ExistingSnapshotPolicy = ptr.To(false)
				})

				When("policy is the same", func() {
					BeforeEach(func() {
						instance.Spec.PolicyName = "test-policy-name"
						instance.Spec.Description = ptr.To("test-policy-name sample description")
					})
					It("should emit a unit test event and requeue", func() {
						go func() {
							defer GinkgoRecover()
							defer close(recorder.Events)
							result, err := reconciler.Reconcile()
							Expect(err).ToNot(HaveOccurred())
							Expect(result.Requeue).To(BeTrue())
							// Confirm all responders have been called
							Expect(transport.GetTotalCallCount()).To(Equal(transport.NumResponders() + extraContextCalls))
						}()
						var events []string
						for msg := range recorder.Events {
							events = append(events, msg)
						}
						Expect(len(events)).To(Equal(1))
						Expect(events[0]).To(Equal(fmt.Sprintf("Normal %s policy is in sync", opensearchAPIUnchanged)))
					})
				})

				When("policy is not the same", func() {
					BeforeEach(func() {
						instance.Spec.PolicyName = "test-policy-name-2"
						instance.Spec.Description = ptr.To("test-policy-name sample description 2")

						transport.RegisterResponder(
							http.MethodGet,
							fmt.Sprintf(
								"%s_plugins/_sm/policies/%s",
								clusterUrl,
								instance.Spec.PolicyName,
							),
							httpmock.NewJsonResponderOrPanic(200, map[string]interface{}{
								"policy": map[string]interface{}{
									"name":        instance.Spec.PolicyName,
									"description": "changed description",
								},
							}).Once(),
						)

						transport.RegisterResponder(
							http.MethodPut,
							fmt.Sprintf(
								"%s_plugins/_sm/policies/?if_seq_no=0&if_primary_term=0",
								clusterUrl,
							),
							httpmock.NewStringResponder(200, "OK").Once(),
						)

					})
					It("should update snapshot policy, emit a unit test event, and requeue", func() {
						go func() {
							defer GinkgoRecover()
							defer close(recorder.Events)
							result, err := reconciler.Reconcile()
							Expect(err).ToNot(HaveOccurred())
							Expect(result.Requeue).To(BeTrue())
							// Confirm all responders have been called
							Expect(transport.GetTotalCallCount()).To(Equal(transport.NumResponders()))
						}()
						var events []string
						for msg := range recorder.Events {
							events = append(events, msg)
						}
						Expect(len(events)).To(Equal(1))
						Expect(events[0]).To(Equal(fmt.Sprintf("Normal %s policy updated in opensearch", opensearchAPIUpdated)))
					})
				})
			})
		})
	})

	Context("deletions", func() {
		When("existing status is nil", func() {
			It("should do nothing and exit", func() {
				Expect(reconciler.Delete()).To(Succeed())
			})
		})

		When("existing status is true", func() {
			BeforeEach(func() {
				instance.Status.ExistingSnapshotPolicy = ptr.To(true)
			})
			It("should do nothing and exit", func() {
				Expect(reconciler.Delete()).To(Succeed())
			})
		})

		Context("existing status is false", func() {
			BeforeEach(func() {
				instance.Status.ExistingSnapshotPolicy = ptr.To(false)
			})

			When("cluster does not exist", func() {
				BeforeEach(func() {
					instance.Spec.OpensearchRef.Name = "doesnotexist"
					mockClient.EXPECT().GetOpenSearchCluster(mock.Anything, mock.Anything).Return(opensearchv1.OpenSearchCluster{}, NotFoundError())
				})
				It("should do nothing and exit", func() {
					Expect(reconciler.Delete()).To(Succeed())
				})
			})

			Context("cluster is ready", func() {
				// extraContextCalls := 1
				BeforeEach(func() {
					cluster.Status.Phase = opensearchv1.PhaseRunning
					cluster.Status.ComponentsStatus = []opensearchv1.ComponentStatus{}
					mockClient.EXPECT().GetOpenSearchCluster(mock.Anything, mock.Anything).Return(*cluster, nil)
					recorder = record.NewFakeRecorder(1)

					transport.RegisterResponder(
						http.MethodGet,
						clusterUrl,
						httpmock.NewStringResponder(200, "OK").Times(2, failMessage),
					)

					transport.RegisterResponder(
						http.MethodHead,
						clusterUrl,
						httpmock.NewStringResponder(200, "OK").Once(failMessage),
					)
				})

				When("policy does not exist", func() {
					BeforeEach(func() {
						transport.RegisterResponder(
							http.MethodDelete,
							fmt.Sprintf(
								"%s_plugins/_sm/policies/%s",
								clusterUrl,
								instance.Name,
							),
							httpmock.NewStringResponder(404, "does not exist").Once(failMessage),
						)
					})
					It("should do nothing and exit", func() {
						Expect(reconciler.Delete()).NotTo(Succeed())
					})
				})

				When("policy does exist", func() {
					BeforeEach(func() {
						transport.RegisterResponder(
							http.MethodDelete,
							fmt.Sprintf(
								"%s_plugins/_sm/policies/%s",
								clusterUrl,
								instance.Name,
							),
							httpmock.NewStringResponder(200, "OK").Once(failMessage),
						)
					})
					It("should delete the policy", func() {
						Expect(reconciler.Delete()).To(Succeed())
					})
				})
			})
		})
	})

	Context("CreateSnapshotPolicy", func() {
		When("snapshotConfig booleans are explicitly false", func() {
			BeforeEach(func() {
				instance.Spec.SnapshotConfig.Repository = "my-repo"
				instance.Spec.SnapshotConfig.IgnoreUnavailable = ptr.To(false)
				instance.Spec.SnapshotConfig.IncludeGlobalState = ptr.To(false)
				instance.Spec.SnapshotConfig.Partial = ptr.To(false)
				instance.Spec.Creation = opensearchv1.SnapshotCreation{
					Schedule: opensearchv1.CronSchedule{
						Cron: opensearchv1.CronExpression{
							Expression: "0 0 * * *",
							Timezone:   "UTC",
						},
					},
				}
			})

			It("maps false values to the OpenSearch request snapshot_config", func() {
				policy, err := reconciler.CreateSnapshotPolicy()
				Expect(err).NotTo(HaveOccurred())
				Expect(policy).NotTo(BeNil())
				Expect(policy.SnapshotConfig.IgnoreUnavailable).NotTo(BeNil())
				Expect(*policy.SnapshotConfig.IgnoreUnavailable).To(BeFalse())
				Expect(policy.SnapshotConfig.IncludeGlobalState).NotTo(BeNil())
				Expect(*policy.SnapshotConfig.IncludeGlobalState).To(BeFalse())
				Expect(policy.SnapshotConfig.Partial).NotTo(BeNil())
				Expect(*policy.SnapshotConfig.Partial).To(BeFalse())
			})
		})

		When("snapshotConfig booleans are unset", func() {
			BeforeEach(func() {
				instance.Spec.SnapshotConfig.Repository = "my-repo"
				instance.Spec.Creation = opensearchv1.SnapshotCreation{
					Schedule: opensearchv1.CronSchedule{
						Cron: opensearchv1.CronExpression{
							Expression: "0 0 * * *",
							Timezone:   "UTC",
						},
					},
				}
			})

			It("leaves OpenSearch request snapshot_config booleans nil", func() {
				policy, err := reconciler.CreateSnapshotPolicy()
				Expect(err).NotTo(HaveOccurred())
				Expect(policy).NotTo(BeNil())
				Expect(policy.SnapshotConfig.IgnoreUnavailable).To(BeNil())
				Expect(policy.SnapshotConfig.IncludeGlobalState).To(BeNil())
				Expect(policy.SnapshotConfig.Partial).To(BeNil())
			})
		})

		When("deletion schedule is different from creation schedule", func() {
			BeforeEach(func() {
				instance.Spec.Creation = opensearchv1.SnapshotCreation{
					Schedule: opensearchv1.CronSchedule{
						Cron: opensearchv1.CronExpression{
							Expression: "0 6 * * *", // 6:00 AM
							Timezone:   "UTC",
						},
					},
					TimeLimit: ptr.To("2h"),
				}
				instance.Spec.Deletion = &opensearchv1.SnapshotDeletion{
					Schedule: &opensearchv1.CronSchedule{
						Cron: opensearchv1.CronExpression{
							Expression: "0 8 * * *", // 8:00 AM
							Timezone:   "UTC",
						},
					},
					TimeLimit: ptr.To("2h"),
					DeleteCondition: &opensearchv1.SnapshotDeleteCondition{
						MaxAge:   ptr.To("180d"),
						MinCount: ptr.To(1),
					},
				}
			})

			It("should use deletion schedule, not creation schedule", func() {
				policy, err := reconciler.CreateSnapshotPolicy()
				Expect(err).NotTo(HaveOccurred())
				Expect(policy).NotTo(BeNil())
				Expect(policy.Deletion).NotTo(BeNil())
				Expect(policy.Deletion.Schedule).NotTo(BeNil())
				Expect(policy.Deletion.Schedule.Cron.Expression).To(Equal("0 8 * * *"))
				Expect(policy.Deletion.Schedule.Cron.Timezone).To(Equal("UTC"))
			})
		})

		When("deletion schedule is nil", func() {
			BeforeEach(func() {
				instance.Spec.Creation = opensearchv1.SnapshotCreation{
					Schedule: opensearchv1.CronSchedule{
						Cron: opensearchv1.CronExpression{
							Expression: "0 6 * * *",
							Timezone:   "UTC",
						},
					},
					TimeLimit: ptr.To("2h"),
				}
				instance.Spec.Deletion = &opensearchv1.SnapshotDeletion{
					Schedule:  nil, // No schedule
					TimeLimit: ptr.To("2h"),
					DeleteCondition: &opensearchv1.SnapshotDeleteCondition{
						MaxAge:   ptr.To("180d"),
						MinCount: ptr.To(1),
					},
				}
			})

			It("should not set deletion schedule", func() {
				policy, err := reconciler.CreateSnapshotPolicy()
				Expect(err).NotTo(HaveOccurred())
				Expect(policy).NotTo(BeNil())
				Expect(policy.Deletion).NotTo(BeNil())
				Expect(policy.Deletion.Schedule).To(BeNil())
			})
		})
	})
})
