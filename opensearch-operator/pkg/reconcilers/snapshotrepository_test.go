package reconcilers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/jarcoal/httpmock"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/mocks/github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconcilers/k8s"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/opensearch-gateway/responses"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/helpers"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

var _ = Describe("snapshot repositories reconciler", func() {
	var (
		transport  *httpmock.MockTransport
		reconciler *SnapshotRepositoryReconciler
		instance   *opensearchv1.OpenSearchCluster
		recorder   *record.FakeRecorder
		mockClient *k8s.MockK8sClient
		clusterUrl string
	)
	const (
		repoName = "testrepo"
	)

	BeforeEach(func() {
		mockClient = k8s.NewMockK8sClient(GinkgoT())
		transport = httpmock.NewMockTransport()
		transport.RegisterNoResponder(httpmock.NewNotFoundResponder(failMessage))
		instance = &opensearchv1.OpenSearchCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-snapshotrepo",
				Namespace: "test",
			},
			Spec: opensearchv1.ClusterSpec{
				General: opensearchv1.GeneralConfig{
					ServiceName: "test-snapshotrepo",
					HttpPort:    9200,
					SnapshotRepositories: []opensearchv1.SnapshotRepoConfig{
						{
							Name: repoName,
							Type: "fs",
							Settings: map[string]string{
								"foo": "bar",
							},
						},
					},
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
			Status: opensearchv1.ClusterStatus{
				Phase: opensearchv1.PhasePending,
			},
		}
		clusterUrl = fmt.Sprintf("%s/", helpers.ClusterURL(instance))
		// Mock admin credentials secret for all tests (available when CreateClientForCluster is invoked)
		adminSecret := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-snapshotrepo-admin-password",
				Namespace: "test",
			},
			Data: map[string][]byte{
				"username": []byte("admin"),
				"password": []byte("admin"),
			},
		}
		mockClient.On("GetSecret", "test-snapshotrepo-admin-password", "test").Return(func(string, string) corev1.Secret {
			return adminSecret
		}, nil).Maybe()
	})

	JustBeforeEach(func() {
		options := ReconcilerOptions{}
		options.apply(WithOSClientTransport(transport), WithUpdateStatus(false))
		reconciler = &SnapshotRepositoryReconciler{
			client:            mockClient,
			ctx:               context.Background(),
			ReconcilerOptions: options,
			recorder:          recorder,
			instance:          instance,
			logger:            log.FromContext(context.Background()),
		}
	})

	When("cluster is not ready", func() {
		BeforeEach(func() {
			instance.Status.Phase = opensearchv1.PhasePending
			recorder = record.NewFakeRecorder(1)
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
			instance.Status.Phase = opensearchv1.PhaseRunning
			instance.Status.ComponentsStatus = []opensearchv1.ComponentStatus{}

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

		When("snapshot repository exists in opensearch and is the same", func() {
			BeforeEach(func() {
				transport.RegisterResponder(
					http.MethodGet,
					fmt.Sprintf(
						"%s_snapshot/%s",
						clusterUrl,
						repoName,
					),
					httpmock.NewJsonResponderOrPanic(200, responses.SnapshotRepositoryResponse{
						repoName: {
							Type: "fs",
							Settings: map[string]string{
								"foo": "bar",
							},
						},
					}).Once(failMessage),
				)
			})
			It("should do nothing", func() {
				_, err := reconciler.Reconcile()
				Expect(err).ToNot(HaveOccurred())
				Expect(transport.GetTotalCallCount()).To(Equal(transport.NumResponders() + extraContextCalls))
			})
		})
		When("snapshot repository exists in opensearch and is not the same", func() {
			BeforeEach(func() {
				recorder = record.NewFakeRecorder(1)
				transport.RegisterResponder(
					http.MethodGet,
					fmt.Sprintf(
						"%s_snapshot/%s",
						clusterUrl,
						repoName,
					),
					httpmock.NewJsonResponderOrPanic(200, responses.SnapshotRepositoryResponse{
						repoName: {
							Type: "s3",
							Settings: map[string]string{
								"bar": "baz",
							},
						},
					}).Once(failMessage),
				)
				transport.RegisterResponder(
					http.MethodPut,
					fmt.Sprintf(
						"%s_snapshot/%s",
						clusterUrl,
						repoName,
					),
					httpmock.NewStringResponder(200, "OK").Once(failMessage),
				)
			})
			It("should update the repository", func() {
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
				Expect(len(events)).To(Equal(1))
				Expect(events[0]).To(Equal(fmt.Sprintf("Normal %s snapshot repository updated in opensearch", opensearchAPIUpdated)))
			})
		})
		When("snapshot repository doesn't exist in opensearch", func() {
			BeforeEach(func() {
				recorder = record.NewFakeRecorder(1)
				transport.RegisterResponder(
					http.MethodGet,
					fmt.Sprintf(
						"%s_snapshot/%s",
						clusterUrl,
						repoName,
					),
					httpmock.NewStringResponder(404, "does not exist").Once(failMessage),
				)
				transport.RegisterResponder(
					http.MethodPut,
					fmt.Sprintf(
						"%s_snapshot/%s",
						clusterUrl,
						repoName,
					),
					httpmock.NewStringResponder(200, "OK").Once(failMessage),
				)
			})
			It("should create the repository", func() {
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
				Expect(len(events)).To(Equal(1))
				Expect(events[0]).To(Equal(fmt.Sprintf("Normal %s snapshot repository created in opensearch", opensearchAPIUpdated)))
			})
		})
		When("settings come from a secret", func() {
			var (
				secret  corev1.Secret
				ref     corev1.SecretKeySelector
				putBody string
			)
			repoUrl := func() string { return fmt.Sprintf("%s_snapshot/%s", clusterUrl, repoName) }
			registered := func(settings map[string]string) {
				transport.RegisterResponder(http.MethodGet, repoUrl(), httpmock.NewJsonResponderOrPanic(200, responses.SnapshotRepositoryResponse{
					repoName: {Type: "fs", Settings: settings},
				}))
			}
			BeforeEach(func() {
				recorder = record.NewFakeRecorder(5)
				putBody = ""
				secret = corev1.Secret{Data: map[string][]byte{"BucketName": []byte("bucket-1")}}
				ref = corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "bucket-secret"}, Key: "BucketName"}
				transport.RegisterResponder(http.MethodGet, repoUrl(), httpmock.NewStringResponder(404, "does not exist"))
				transport.RegisterResponder(http.MethodPut, repoUrl(), func(req *http.Request) (*http.Response, error) {
					body, err := io.ReadAll(req.Body)
					putBody = string(body)
					return httpmock.NewStringResponse(200, "OK"), err
				})
			})
			reconcile := func(secretErr error) (ctrl.Result, error) {
				instance.Spec.General.SnapshotRepositories[0].SettingsFrom = map[string]opensearchv1.SnapshotRepoSettingSource{
					"bucket": {SecretKeyRef: ref},
				}
				mockClient.EXPECT().GetSecret("bucket-secret", "test").Return(secret, secretErr)
				return reconciler.Reconcile()
			}
			expectWaiting := func(result ctrl.Result, err error) {
				GinkgoHelper()
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{Requeue: true, RequeueAfter: 30 * time.Second}))
				Expect(<-recorder.Events).To(Equal(fmt.Sprintf("Warning %s failed to resolve settings of snapshot repository %s: setting bucket: secret value not found: key %s in secret bucket-secret", opensearchError, repoName, ref.Key)))
			}
			notFound := k8serrors.NewNotFound(corev1.Resource("secrets"), "bucket-secret")

			It("should create the repository with the secret value next to the plain settings", func() {
				Expect(reconcile(nil)).To(Equal(ctrl.Result{}))
				Expect(putBody).To(MatchJSON(`{"type":"fs","settings":{"foo":"bar","bucket":"bucket-1"}}`))
			})
			It("should prefer the secret value and leave the spec untouched", func() {
				instance.Spec.General.SnapshotRepositories[0].Settings["bucket"] = "plain"
				Expect(reconcile(nil)).To(Equal(ctrl.Result{}))
				Expect(putBody).To(MatchJSON(`{"type":"fs","settings":{"foo":"bar","bucket":"bucket-1"}}`))
				Expect(instance.Spec.General.SnapshotRepositories[0].Settings).To(HaveKeyWithValue("bucket", "plain"))
			})
			It("should do nothing when the registered value matches the secret", func() {
				registered(map[string]string{"foo": "bar", "bucket": "bucket-1"})
				Expect(reconcile(nil)).To(Equal(ctrl.Result{}))
				Expect(putBody).To(BeEmpty())
			})
			It("should update the repository when the secret value changed", func() {
				registered(map[string]string{"foo": "bar", "bucket": "bucket-0"})
				Expect(reconcile(nil)).To(Equal(ctrl.Result{}))
				Expect(putBody).To(MatchJSON(`{"type":"fs","settings":{"foo":"bar","bucket":"bucket-1"}}`))
			})
			It("should wait without registering the repository while the secret is missing", func() {
				secret = corev1.Secret{}
				expectWaiting(reconcile(notFound))
				Expect(putBody).To(BeEmpty())
			})
			It("should wait without registering the repository while the key is missing", func() {
				ref.Key = "other"
				expectWaiting(reconcile(nil))
				Expect(putBody).To(BeEmpty())
			})
			It("should still register the other repositories while a secret is missing", func() {
				instance.Spec.General.SnapshotRepositories = append(instance.Spec.General.SnapshotRepositories, opensearchv1.SnapshotRepoConfig{Name: "second", Type: "fs"})
				secondUrl := fmt.Sprintf("%s_snapshot/second", clusterUrl)
				secondPuts := 0
				transport.RegisterResponder(http.MethodGet, secondUrl, httpmock.NewStringResponder(404, "does not exist"))
				transport.RegisterResponder(http.MethodPut, secondUrl, func(*http.Request) (*http.Response, error) {
					secondPuts++
					return httpmock.NewStringResponse(200, "OK"), nil
				})
				secret = corev1.Secret{}
				expectWaiting(reconcile(notFound))
				Expect(putBody).To(BeEmpty())
				Expect(secondPuts).To(Equal(1))
			})
			It("should ignore an optional reference when the secret is missing", func() {
				ref.Optional = ptr.To(true)
				secret = corev1.Secret{}
				Expect(reconcile(notFound)).To(Equal(ctrl.Result{}))
				Expect(putBody).To(MatchJSON(`{"type":"fs","settings":{"foo":"bar"}}`))
			})
			It("should ignore an optional reference when the key is missing", func() {
				ref.Key = "other"
				ref.Optional = ptr.To(true)
				Expect(reconcile(nil)).To(Equal(ctrl.Result{}))
				Expect(putBody).To(MatchJSON(`{"type":"fs","settings":{"foo":"bar"}}`))
			})
			It("should resolve several references without plain settings", func() {
				secret.Data["Region"] = []byte("region-1")
				regionRef := ref
				regionRef.Key = "Region"
				mockClient.EXPECT().GetSecret("bucket-secret", "test").Return(secret, nil)
				instance.Spec.General.SnapshotRepositories[0] = opensearchv1.SnapshotRepoConfig{
					Name: repoName,
					Type: "s3",
					SettingsFrom: map[string]opensearchv1.SnapshotRepoSettingSource{
						"bucket": {SecretKeyRef: ref},
						"region": {SecretKeyRef: regionRef},
					},
				}
				_, err := reconciler.Reconcile()
				Expect(err).NotTo(HaveOccurred())
				Expect(putBody).To(MatchJSON(`{"type":"s3","settings":{"bucket":"bucket-1","region":"region-1"}}`))
			})
			It("should fail when the secret cannot be read, even for an optional reference", func() {
				ref.Optional = ptr.To(true)
				_, err := reconcile(errors.New("forbidden"))
				Expect(err).To(MatchError(ContainSubstring("forbidden")))
				Expect(putBody).To(BeEmpty())
			})
		})
	})
})
