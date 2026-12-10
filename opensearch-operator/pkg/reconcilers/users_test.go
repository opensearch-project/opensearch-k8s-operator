package reconcilers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/jarcoal/httpmock"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/mocks/github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconcilers/k8s"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/opensearch-gateway/requests"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/opensearch-gateway/responses"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/opensearch-gateway/services"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/helpers"
	"github.com/stretchr/testify/mock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

var _ = Describe("users reconciler", func() {
	var (
		transport  *httpmock.MockTransport
		reconciler *UserReconciler
		instance   *opensearchv1.OpensearchUser
		recorder   *record.FakeRecorder
		mockClient *k8s.MockK8sClient

		// Objects
		password   *corev1.Secret
		cluster    *opensearchv1.OpenSearchCluster
		clusterUrl string
	)

	BeforeEach(func() {
		mockClient = k8s.NewMockK8sClient(GinkgoT())
		transport = httpmock.NewMockTransport()
		transport.RegisterNoResponder(httpmock.NewNotFoundResponder(failMessage))
		instance = &opensearchv1.OpensearchUser{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-user",
				Namespace: "test-user",
				UID:       types.UID("testuid"),
			},
			Spec: opensearchv1.OpensearchUserSpec{
				OpensearchRef: corev1.LocalObjectReference{
					Name: "test-cluster",
				},
				PasswordFrom: corev1.SecretKeySelector{
					Key: "password",
					LocalObjectReference: corev1.LocalObjectReference{
						Name: "test-password",
					},
				},
			},
		}
		password = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "test-password",
				Namespace:       "test-user",
				ResourceVersion: "123456789",
			},
			Data: map[string][]byte{
				"password": []byte("testpassword"),
			},
		}
		cluster = &opensearchv1.OpenSearchCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "test-user",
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
				Namespace: "test-user",
			},
			Data: map[string][]byte{
				"username": []byte("admin"),
				"password": []byte("admin"),
			},
		}
		mockClient.On("GetSecret", "test-cluster-admin-password", "test-user").Return(func(string, string) corev1.Secret {
			return adminSecret
		}, nil).Maybe()
	})

	JustBeforeEach(func() {
		options := ReconcilerOptions{}
		options.apply(WithOSClientTransport(transport), WithUpdateStatus(false))
		reconciler = &UserReconciler{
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
		It("should wait for the cluster to exist", func() {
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
		It("should wait for the cluster to be running", func() {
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

		When("password secret is incorrect", func() {
			Context("password key does not exist", func() {
				BeforeEach(func() {
					instance.Spec.PasswordFrom.Key = "badkey"
					mockClient.EXPECT().GetSecret(mock.Anything, mock.Anything).Return(*password, nil)
					recorder = record.NewFakeRecorder(1)
				})
				It("should send the appropriate error", func() {
					var createdSecret *corev1.Secret
					mockClient.On("CreateSecret", mock.Anything).
						Return(func(secret *corev1.Secret) (*ctrl.Result, error) {
							createdSecret = secret
							return &ctrl.Result{}, nil
						})
					go func() {
						defer GinkgoRecover()
						defer close(recorder.Events)
						_, err := reconciler.Reconcile()
						Expect(err).To(HaveOccurred())
					}()
					var events []string
					for msg := range recorder.Events {
						events = append(events, msg)
					}
					Expect(createdSecret).ToNot(BeNil())
					Expect(len(events)).To(Equal(1))
					Expect(events[0]).To(Equal(fmt.Sprintf("Warning %s key badkey does not exist in secret", passwordError)))
				})
			})
			Context("secret does not exist", func() {
				BeforeEach(func() {
					instance.Spec.PasswordFrom.Name = "badsecret"
					mockClient.EXPECT().GetSecret(mock.Anything, mock.Anything).Return(corev1.Secret{}, NotFoundError())
					recorder = record.NewFakeRecorder(1)
				})
				It("should send the appropriate error", func() {
					go func() {
						defer GinkgoRecover()
						defer close(recorder.Events)
						_, err := reconciler.Reconcile()
						Expect(err).To(HaveOccurred())
					}()
					var events []string
					for msg := range recorder.Events {
						events = append(events, msg)
					}
					Expect(len(events)).To(Equal(1))
					Expect(events[0]).To(Equal(fmt.Sprintf("Warning %s error fetching password secret", passwordError)))
				})
			})
		})

		When("user exists with UID in opensearch", func() {
			BeforeEach(func() {
				mockClient.EXPECT().GetSecret(mock.Anything, mock.Anything).Return(*password, nil)
				userRequest := requests.User{
					Attributes: map[string]string{
						services.K8sAttributeField:              "testuid",
						services.K8sAttributeSecretVersionField: "123456789",
					},
				}
				transport.RegisterResponder(
					http.MethodGet,
					fmt.Sprintf(
						"%s_plugins/_security/api/internalusers/%s",
						clusterUrl,
						instance.Name,
					),
					httpmock.NewJsonResponderOrPanic(200, responses.GetUserResponse{
						instance.Name: userRequest,
					}).Once(failMessage),
				)
				recorder = record.NewFakeRecorder(1)
			})

			It("should do nothing", func() {
				var createdSecret *corev1.Secret
				mockClient.On("CreateSecret", mock.Anything).
					Return(func(secret *corev1.Secret) (*ctrl.Result, error) {
						createdSecret = secret
						return &ctrl.Result{}, nil
					})
				defer close(recorder.Events)
				_, err := reconciler.Reconcile()
				Expect(err).ToNot(HaveOccurred())
				// Confirm all responders have been called
				Expect(createdSecret).ToNot(BeNil())
				Expect(transport.GetTotalCallCount()).To(Equal(transport.NumResponders() + extraContextCalls))
			})
		})
		When("user exists without UID in opensearch", func() {
			BeforeEach(func() {
				mockClient.EXPECT().GetSecret(mock.Anything, mock.Anything).Return(*password, nil)
				userRequest := requests.User{}
				recorder = record.NewFakeRecorder(1)
				transport.RegisterResponder(
					http.MethodGet,
					fmt.Sprintf(
						"%s_plugins/_security/api/internalusers/%s",
						clusterUrl,
						instance.Name,
					),
					httpmock.NewJsonResponderOrPanic(200, responses.GetUserResponse{
						instance.Name: userRequest,
					}).Once(failMessage),
				)
			})
			It("should error", func() {
				var createdSecret *corev1.Secret
				mockClient.On("CreateSecret", mock.Anything).
					Return(func(secret *corev1.Secret) (*ctrl.Result, error) {
						createdSecret = secret
						return &ctrl.Result{}, nil
					})
				go func() {
					defer GinkgoRecover()
					defer close(recorder.Events)
					_, err := reconciler.Reconcile()
					Expect(err).To(HaveOccurred())
					// Confirm all responders have been called
					Expect(transport.GetTotalCallCount()).To(Equal(transport.NumResponders() + extraContextCalls))
				}()
				var events []string
				for msg := range recorder.Events {
					events = append(events, msg)
				}
				Expect(createdSecret).ToNot(BeNil())
				Expect(len(events)).To(Equal(1))
				Expect(events[0]).To(Equal(fmt.Sprintf("Warning %s failed to get user status from Opensearch API", opensearchAPIError)))
			})
		})
		When("user exists and is different", func() {
			BeforeEach(func() {
				userRequest := requests.User{
					Attributes: map[string]string{
						services.K8sAttributeField:              "testuid",
						services.K8sAttributeSecretVersionField: "123456789",
					},
				}
				recorder = record.NewFakeRecorder(1)
				instance.Spec.BackendRoles = []string{
					"testbackend",
				}
				transport.RegisterResponder(
					http.MethodGet,
					fmt.Sprintf(
						"%s_plugins/_security/api/internalusers/%s",
						clusterUrl,
						instance.Name,
					),
					httpmock.NewJsonResponderOrPanic(200, responses.GetUserResponse{
						instance.Name: userRequest,
					}).Once(failMessage),
				)
				transport.RegisterResponder(
					http.MethodPut,
					fmt.Sprintf(
						"%s_plugins/_security/api/internalusers/%s",
						clusterUrl,
						instance.Name,
					),
					httpmock.NewStringResponder(200, "OK").Once(failMessage),
				)
			})
			It("should update the user", func() {
				mockClient.EXPECT().GetSecret(mock.Anything, mock.Anything).Return(*password, nil)
				var createdSecret *corev1.Secret
				mockClient.On("CreateSecret", mock.Anything).
					Return(func(secret *corev1.Secret) (*ctrl.Result, error) {
						createdSecret = secret
						return &ctrl.Result{}, nil
					})
				go func() {
					defer GinkgoRecover()
					defer close(recorder.Events)
					_, err := reconciler.Reconcile()
					Expect(err).ToNot(HaveOccurred())
					// Confirm all responders have been called
					Expect(transport.GetTotalCallCount()).To(Equal(transport.NumResponders() + extraContextCalls))
				}()
				var events []string
				for msg := range recorder.Events {
					events = append(events, msg)
				}
				Expect(createdSecret).ToNot(BeNil())
				Expect(len(events)).To(Equal(1))
				Expect(events[0]).To(Equal(fmt.Sprintf("Normal %s user updated in opensearch", opensearchAPIUpdated)))
			})
			It("should update the user password", func() {
				instance.Spec.BackendRoles = []string{}
				password.ResourceVersion = "987654321"
				mockClient.EXPECT().GetSecret(mock.Anything, mock.Anything).Return(*password, nil)
				var createdSecret *corev1.Secret
				mockClient.On("CreateSecret", mock.Anything).
					Return(func(secret *corev1.Secret) (*ctrl.Result, error) {
						createdSecret = secret
						return &ctrl.Result{}, nil
					})

				go func() {
					defer GinkgoRecover()
					defer close(recorder.Events)

					_, err := reconciler.Reconcile()
					Expect(err).ToNot(HaveOccurred())
				}()

				var events []string
				for msg := range recorder.Events {
					events = append(events, msg)
				}

				Expect(createdSecret).ToNot(BeNil())
				Expect(len(events)).To(Equal(1))
				Expect(events[0]).To(Equal(fmt.Sprintf("Normal %s user updated in opensearch", opensearchAPIUpdated)))
			})
			It("should update the secret with User and Namespace annotations", func() {
				mockClient.EXPECT().GetSecret(mock.Anything, mock.Anything).Return(*password, nil)
				var createdSecret *corev1.Secret
				mockClient.On("CreateSecret", mock.Anything).
					Return(func(secret *corev1.Secret) (*ctrl.Result, error) {
						createdSecret = secret
						return &ctrl.Result{}, nil
					})
				defer close(recorder.Events)
				_, err := reconciler.Reconcile()
				Expect(err).ToNot(HaveOccurred())

				annotations := createdSecret.GetAnnotations()

				actualName := annotations[helpers.OsUserNameAnnotation]
				actualNamespace := annotations[helpers.OsUserNamespaceAnnotation]

				expectedName := "test-user"
				expectedNamespace := "test-user"
				Expect(actualName).To(Equal(expectedName))
				Expect(actualNamespace).To(Equal(expectedNamespace))
			})
			It("should update the secret only with Namespace annotation", func() {
				instance.Spec.PasswordFrom = corev1.SecretKeySelector{
					Key: instance.Name,
					LocalObjectReference: corev1.LocalObjectReference{
						Name: "multi-user-secret",
					},
				}
				password = &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "multi-user-secret",
						Namespace: "test-user",
					},
					Data: map[string][]byte{
						instance.Name: []byte("user1password"),
						"test-user2":  []byte("user2password"),
					},
				}
				mockClient.EXPECT().GetSecret(mock.Anything, mock.Anything).Return(*password, nil)

				var createdSecret *corev1.Secret
				mockClient.On("CreateSecret", mock.Anything).
					Return(func(secret *corev1.Secret) (*ctrl.Result, error) {
						createdSecret = secret
						secret.Name = "multi-user-secret"
						return &ctrl.Result{}, nil
					})
				defer close(recorder.Events)
				_, err := reconciler.Reconcile()
				Expect(err).ToNot(HaveOccurred())

				annotations := createdSecret.GetAnnotations()

				_, nameOk := annotations[helpers.OsUserNameAnnotation]
				actualNamespace := annotations[helpers.OsUserNamespaceAnnotation]

				expectedNamespace := "test-user"
				Expect(actualNamespace).To(Equal(expectedNamespace))
				Expect(nameOk).To(BeFalse(), "Expected Name annotation to be absent for Secret with multiple user passwords")
				Expect(len(createdSecret.Data)).To(Equal(2), "Expected secret to contain 2 keys")
			})
		})
		When("user exists with the UID of the legacy resource it was migrated from", func() {
			BeforeEach(func() {
				mockClient.EXPECT().GetSecret(mock.Anything, mock.Anything).Return(*password, nil)
				recorder = record.NewFakeRecorder(1)
				transport.RegisterResponder(
					http.MethodGet,
					fmt.Sprintf(
						"%s_plugins/_security/api/internalusers/%s",
						clusterUrl,
						instance.Name,
					),
					httpmock.NewJsonResponderOrPanic(200, responses.GetUserResponse{
						instance.Name: requests.User{
							Attributes: map[string]string{
								services.K8sAttributeField:              "legacyuid",
								services.K8sAttributeSecretVersionField: "123456789",
							},
						},
					}).Once(failMessage),
				)
			})

			Context("and carries the migration annotations", func() {
				var putBody map[string]any

				BeforeEach(func() {
					instance.Annotations = map[string]string{
						helpers.MigratedFromAnnotation: "opensearch.opster.io/v1",
						helpers.SourceUIDAnnotation:    "legacyuid",
					}
					transport.RegisterResponder(
						http.MethodPut,
						fmt.Sprintf(
							"%s_plugins/_security/api/internalusers/%s",
							clusterUrl,
							instance.Name,
						),
						func(req *http.Request) (*http.Response, error) {
							putBody = map[string]any{}
							if err := json.NewDecoder(req.Body).Decode(&putBody); err != nil {
								return nil, err
							}
							return httpmock.NewStringResponse(200, "OK"), nil
						},
					)
				})

				It("should adopt the user and rewrite its k8s-uid", func() {
					mockClient.On("CreateSecret", mock.Anything).Return(&ctrl.Result{}, nil)
					defer close(recorder.Events)
					_, err := reconciler.Reconcile()
					Expect(err).ToNot(HaveOccurred())
					Expect(putBody).To(HaveKeyWithValue("attributes", HaveKeyWithValue(services.K8sAttributeField, "testuid")))
					Expect(<-recorder.Events).To(Equal(fmt.Sprintf("Normal %s user updated in opensearch", opensearchAPIUpdated)))
				})
			})

			Context("but has no migration annotations", func() {
				It("should report a UID conflict", func() {
					mockClient.On("CreateSecret", mock.Anything).Return(&ctrl.Result{}, nil)
					defer close(recorder.Events)
					_, err := reconciler.Reconcile()
					Expect(err).To(MatchError(ContainSubstring("uids don't match")))
					Expect(<-recorder.Events).To(Equal(fmt.Sprintf("Warning %s failed to get user status from Opensearch API", opensearchAPIError)))
				})
			})
		})
		When("user does not exist", func() {
			BeforeEach(func() {
				mockClient.EXPECT().GetSecret(mock.Anything, mock.Anything).Return(*password, nil)
				recorder = record.NewFakeRecorder(1)
				transport.RegisterResponder(
					http.MethodGet,
					fmt.Sprintf(
						"%s_plugins/_security/api/internalusers/%s",
						clusterUrl,
						instance.Name,
					),
					httpmock.NewStringResponder(404, "does not exist").Once(failMessage),
				)
				transport.RegisterResponder(
					http.MethodPut,
					fmt.Sprintf(
						"%s_plugins/_security/api/internalusers/%s",
						clusterUrl,
						instance.Name,
					),
					httpmock.NewStringResponder(200, "OK").Once(failMessage),
				)
			})
			It("should create the user", func() {
				var createdSecret *corev1.Secret
				mockClient.On("CreateSecret", mock.Anything).
					Return(func(secret *corev1.Secret) (*ctrl.Result, error) {
						createdSecret = secret
						return &ctrl.Result{}, nil
					})
				go func() {
					defer GinkgoRecover()
					defer close(recorder.Events)
					_, err := reconciler.Reconcile()
					Expect(err).ToNot(HaveOccurred())
					// Confirm all responders have been called
					Expect(transport.GetTotalCallCount()).To(Equal(transport.NumResponders() + extraContextCalls))
				}()
				var events []string
				for msg := range recorder.Events {
					events = append(events, msg)
				}
				Expect(createdSecret).ToNot(BeNil())
				Expect(len(events)).To(Equal(1))
				Expect(events[0]).To(Equal(fmt.Sprintf("Normal %s user updated in opensearch", opensearchAPIUpdated)))
			})
		})
	})
	Context("deletions", func() {
		extraContextCalls := 1

		BeforeEach(func() {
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

		When("the opensearch cluster does not exist", func() {
			BeforeEach(func() {
				instance.Spec.OpensearchRef.Name = "doesnotexist"
				mockClient.EXPECT().GetOpenSearchCluster(mock.Anything, mock.Anything).Return(opensearchv1.OpenSearchCluster{}, NotFoundError())
			})
			It("should do nothing", func() {
				Expect(reconciler.Delete()).To(Succeed())
			})
		})
		When("the user does not exist", func() {
			BeforeEach(func() {
				mockClient.EXPECT().GetOpenSearchCluster(mock.Anything, mock.Anything).Return(*cluster, nil)
				transport.RegisterResponder(
					http.MethodGet,
					fmt.Sprintf(
						"%s_plugins/_security/api/internalusers/%s",
						clusterUrl,
						instance.Name,
					),
					httpmock.NewStringResponder(404, "does not exist").Once(failMessage),
				)
			})
			It("should do nothing", func() {
				Expect(reconciler.Delete()).To(Succeed())
				// Confirm all responders have been called
				Expect(transport.GetTotalCallCount()).To(Equal(transport.NumResponders() + extraContextCalls))
			})
		})
		When("the user exists without a UID", func() {
			BeforeEach(func() {
				mockClient.EXPECT().GetOpenSearchCluster(mock.Anything, mock.Anything).Return(*cluster, nil)
				userRequest := requests.User{}
				transport.RegisterResponder(
					http.MethodGet,
					fmt.Sprintf(
						"%s_plugins/_security/api/internalusers/%s",
						clusterUrl,
						instance.Name,
					),
					httpmock.NewJsonResponderOrPanic(200, responses.GetUserResponse{
						instance.Name: userRequest,
					}).Times(2, failMessage),
				)
			})
			It("should do nothing", func() {
				Expect(reconciler.Delete()).To(Succeed())
				// Confirm all responders have been called
				Expect(transport.GetTotalCallCount()).To(Equal(transport.NumResponders() + extraContextCalls + 1))
			})
		})
		When("the user exists with correct UID", func() {
			BeforeEach(func() {
				mockClient.EXPECT().GetOpenSearchCluster(mock.Anything, mock.Anything).Return(*cluster, nil)
				userRequest := requests.User{
					Attributes: map[string]string{
						services.K8sAttributeField: "testuid",
					},
				}
				transport.RegisterResponder(
					http.MethodGet,
					fmt.Sprintf(
						"%s_plugins/_security/api/internalusers/%s",
						clusterUrl,
						instance.Name,
					),
					httpmock.NewJsonResponderOrPanic(200, responses.GetUserResponse{
						instance.Name: userRequest,
					}).Times(2, failMessage),
				)
				transport.RegisterResponder(
					http.MethodDelete,
					fmt.Sprintf(
						"%s_plugins/_security/api/internalusers/%s",
						clusterUrl,
						instance.Name,
					),
					httpmock.NewStringResponder(200, "OK").Once(failMessage),
				)
			})
			It("should delete the user", func() {
				Expect(reconciler.Delete()).To(Succeed())
				// Confirm all responders have been called
				Expect(transport.GetTotalCallCount()).To(Equal(transport.NumResponders() + extraContextCalls + 1))
			})
		})
		When("the user exists with the UID of the legacy resource it was migrated from", func() {
			BeforeEach(func() {
				instance.Annotations = map[string]string{
					helpers.MigratedFromAnnotation: "opensearch.opster.io/v1",
					helpers.SourceUIDAnnotation:    "legacyuid",
				}
				mockClient.EXPECT().GetOpenSearchCluster(mock.Anything, mock.Anything).Return(*cluster, nil)
				transport.RegisterResponder(
					http.MethodGet,
					fmt.Sprintf(
						"%s_plugins/_security/api/internalusers/%s",
						clusterUrl,
						instance.Name,
					),
					httpmock.NewJsonResponderOrPanic(200, responses.GetUserResponse{
						instance.Name: requests.User{
							Attributes: map[string]string{
								services.K8sAttributeField: "legacyuid",
							},
						},
					}).Times(2, failMessage),
				)
				transport.RegisterResponder(
					http.MethodDelete,
					fmt.Sprintf(
						"%s_plugins/_security/api/internalusers/%s",
						clusterUrl,
						instance.Name,
					),
					httpmock.NewStringResponder(200, "OK").Once(failMessage),
				)
			})
			It("should delete the user", func() {
				Expect(reconciler.Delete()).To(Succeed())
				Expect(transport.GetTotalCallCount()).To(Equal(transport.NumResponders() + extraContextCalls + 1))
			})
		})
	})
})
