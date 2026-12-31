// Copyright 2022 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package controllers_test

import (
	"context"
	"strings"

	b64 "encoding/base64"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	infrav1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/common/bootstraptoken"
	controllers "github.com/superbrothers/cluster-api-provider-bringyourownhost/controllers/infrastructure"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	v1beta1patch "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/patch"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var _ = Describe("Controllers/BoottrapKubeconfigController", func() {
	var (
		k8sClientUncached               client.Client
		bootstrapKubeconfigLookupKey    types.NamespacedName
		bootstrapKubeConfig             *infrav1.BootstrapKubeconfig
		ctx                             = context.Background()
		testServer                      = "123.123.123.123:1234"
		testCAData                      = "test-ca-data"
		existingBootstrapKubeconfigData = "i am already present"
	)

	It("should ignore bootstrapkubeconfig if it is not found", func() {
		_, err := bootstrapKubeconfigReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Name:      "non-existent-bootstrap-kubeconfig",
				Namespace: "non-existent-namespace"}})
		Expect(err).NotTo(HaveOccurred())
	})

	Context("When BootstrapKubeconfig CRD is created", func() {
		BeforeEach(func() {
			var clientErr error
			k8sClientUncached, clientErr = client.New(cfg, client.Options{Scheme: scheme.Scheme})
			Expect(clientErr).NotTo(HaveOccurred())
			bootstrapKubeConfig = &infrav1.BootstrapKubeconfig{
				TypeMeta:   metav1.TypeMeta{Kind: "BootstrapKubeconfig", APIVersion: infrav1.GroupVersion.String()},
				ObjectMeta: metav1.ObjectMeta{GenerateName: "bootstrap-kubeconfig", Namespace: "default"},
				Spec: infrav1.BootstrapKubeconfigSpec{
					APIServer:                testServer,
					InsecureSkipTLSVerify:    false,
					CertificateAuthorityData: b64.StdEncoding.EncodeToString([]byte(testCAData)),
					HostName:                 "test-host",
				},
				Status: infrav1.BootstrapKubeconfigStatus{},
			}
			Expect(k8sClientUncached.Create(ctx, bootstrapKubeConfig)).Should(Succeed())
			WaitForObjectsToBePopulatedInCache(bootstrapKubeConfig)

			bootstrapKubeconfigLookupKey = types.NamespacedName{Name: bootstrapKubeConfig.Name, Namespace: bootstrapKubeConfig.Namespace}
		})

		It("should return empty result if BootstrapKubeconfigData is already present", func() {
			helper, err := v1beta1patch.NewHelper(bootstrapKubeConfig, k8sClientUncached)
			Expect(err).NotTo(HaveOccurred())
			bootstrapKubeConfig.Status.BootstrapKubeconfigData = &existingBootstrapKubeconfigData
			Expect(helper.Patch(ctx, bootstrapKubeConfig)).NotTo(HaveOccurred())

			res, err := bootstrapKubeconfigReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: bootstrapKubeconfigLookupKey})
			Expect(err).NotTo(HaveOccurred())
			Expect(res).To(Equal(ctrl.Result{}))
		})

		It("should generate the bootstrap kubeconfig data", func() {
			_, err := bootstrapKubeconfigReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: bootstrapKubeconfigLookupKey})
			Expect(err).NotTo(HaveOccurred())

			createdBootstrapKubeconfig := &infrav1.BootstrapKubeconfig{}
			err = k8sClientUncached.Get(ctx, bootstrapKubeconfigLookupKey, createdBootstrapKubeconfig)
			Expect(err).ToNot(HaveOccurred())
			Expect(controllerutil.ContainsFinalizer(createdBootstrapKubeconfig, infrav1.BootstrapKubeconfigFinalizer)).To(BeTrue())

			kubeconfigData := createdBootstrapKubeconfig.Status.BootstrapKubeconfigData
			Expect(kubeconfigData).ShouldNot(BeNil())

			bootstrapKubeconfigFileData, err := clientcmd.Load([]byte(*kubeconfigData))
			Expect(err).NotTo(HaveOccurred())

			// assert Server and CertificateAuthorityData are the same as that we have passed
			Expect(bootstrapKubeconfigFileData.Clusters[infrav1.DefaultClusterName].Server).To(Equal(testServer))

			caDataFromStatus := bootstrapKubeconfigFileData.Clusters[infrav1.DefaultClusterName].CertificateAuthorityData
			Expect(string(caDataFromStatus)).To(Equal(testCAData))

			// The bootstrap token is bound to the host of the BootstrapKubeconfig
			// and carries a valid registration ID matching the kubeconfig extension.
			regIDFromKubeconfig, err := bootstraptoken.RegistrationIDFromKubeconfig(bootstrapKubeconfigFileData)
			Expect(err).NotTo(HaveOccurred())
			Expect(infrav1.IsValidRegistrationID(regIDFromKubeconfig)).To(BeTrue())

			tokenID, _, found := strings.Cut(bootstrapKubeconfigFileData.AuthInfos[infrav1.DefaultAuth].Token, ".")
			Expect(found).To(BeTrue())
			token := &corev1.Secret{}
			Expect(k8sClientUncached.Get(ctx, types.NamespacedName{Namespace: "kube-system", Name: "bootstrap-token-" + tokenID}, token)).To(Succeed())
			Expect(token.Annotations).To(Equal(map[string]string{
				infrav1.BootstrapTokenHostNamespaceAnnotation:  "default",
				infrav1.BootstrapTokenHostNameAnnotation:       "test-host",
				infrav1.BootstrapTokenRegistrationIDAnnotation: regIDFromKubeconfig,
			}))
			Expect(string(token.Data["auth-extra-groups"])).To(Equal(infrav1.BootstrapTokenExtraGroups))

			// A second reconcile does not overwrite status or create another token.
			WaitForObjectToBeUpdatedInCache(createdBootstrapKubeconfig, func(object client.Object) bool {
				bk := object.(*infrav1.BootstrapKubeconfig)
				return bk.Status.BootstrapKubeconfigData != nil && controllerutil.ContainsFinalizer(bk, infrav1.BootstrapKubeconfigFinalizer)
			})
			_, err = bootstrapKubeconfigReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: bootstrapKubeconfigLookupKey})
			Expect(err).NotTo(HaveOccurred())
			reconciledAgain := &infrav1.BootstrapKubeconfig{}
			Expect(k8sClientUncached.Get(ctx, bootstrapKubeconfigLookupKey, reconciledAgain)).To(Succeed())
			Expect(*reconciledAgain.Status.BootstrapKubeconfigData).To(Equal(*kubeconfigData))
		})

		It("should delete the bootstrap token Secret and remove the finalizer on deletion", func() {
			_, err := bootstrapKubeconfigReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: bootstrapKubeconfigLookupKey})
			Expect(err).NotTo(HaveOccurred())

			createdBootstrapKubeconfig := &infrav1.BootstrapKubeconfig{}
			Expect(k8sClientUncached.Get(ctx, bootstrapKubeconfigLookupKey, createdBootstrapKubeconfig)).To(Succeed())
			Expect(createdBootstrapKubeconfig.Status.BootstrapKubeconfigData).NotTo(BeNil())

			bootstrapKubeconfigFileData, err := clientcmd.Load([]byte(*createdBootstrapKubeconfig.Status.BootstrapKubeconfigData))
			Expect(err).NotTo(HaveOccurred())
			tokenID, _, found := strings.Cut(bootstrapKubeconfigFileData.AuthInfos[infrav1.DefaultAuth].Token, ".")
			Expect(found).To(BeTrue())
			tokenKey := types.NamespacedName{Namespace: metav1.NamespaceSystem, Name: "bootstrap-token-" + tokenID}
			Expect(k8sClientUncached.Get(ctx, tokenKey, &corev1.Secret{})).To(Succeed())

			Expect(k8sClientUncached.Delete(ctx, createdBootstrapKubeconfig)).To(Succeed())
			WaitForObjectToBeUpdatedInCache(createdBootstrapKubeconfig, func(object client.Object) bool {
				return !object.GetDeletionTimestamp().IsZero()
			})

			_, err = bootstrapKubeconfigReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: bootstrapKubeconfigLookupKey})
			Expect(err).NotTo(HaveOccurred())

			err = k8sClientUncached.Get(ctx, tokenKey, &corev1.Secret{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue())

			err = k8sClientUncached.Get(ctx, bootstrapKubeconfigLookupKey, &infrav1.BootstrapKubeconfig{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		})

		It("should remove the finalizer on deletion even when the bootstrap token Secret was already deleted", func() {
			_, err := bootstrapKubeconfigReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: bootstrapKubeconfigLookupKey})
			Expect(err).NotTo(HaveOccurred())

			createdBootstrapKubeconfig := &infrav1.BootstrapKubeconfig{}
			Expect(k8sClientUncached.Get(ctx, bootstrapKubeconfigLookupKey, createdBootstrapKubeconfig)).To(Succeed())
			Expect(createdBootstrapKubeconfig.Status.BootstrapKubeconfigData).NotTo(BeNil())

			bootstrapKubeconfigFileData, err := clientcmd.Load([]byte(*createdBootstrapKubeconfig.Status.BootstrapKubeconfigData))
			Expect(err).NotTo(HaveOccurred())
			tokenID, _, found := strings.Cut(bootstrapKubeconfigFileData.AuthInfos[infrav1.DefaultAuth].Token, ".")
			Expect(found).To(BeTrue())
			tokenSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: metav1.NamespaceSystem,
					Name:      "bootstrap-token-" + tokenID,
				},
			}
			Expect(k8sClientUncached.Delete(ctx, tokenSecret)).To(Succeed())

			Expect(k8sClientUncached.Delete(ctx, createdBootstrapKubeconfig)).To(Succeed())
			WaitForObjectToBeUpdatedInCache(createdBootstrapKubeconfig, func(object client.Object) bool {
				return !object.GetDeletionTimestamp().IsZero()
			})

			_, err = bootstrapKubeconfigReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: bootstrapKubeconfigLookupKey})
			Expect(err).NotTo(HaveOccurred())

			err = k8sClientUncached.Get(ctx, bootstrapKubeconfigLookupKey, &infrav1.BootstrapKubeconfig{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		})

		It("should remove the finalizer on deletion when BootstrapKubeconfigData is nil", func() {
			helper, err := v1beta1patch.NewHelper(bootstrapKubeConfig, k8sClientUncached)
			Expect(err).NotTo(HaveOccurred())
			controllerutil.AddFinalizer(bootstrapKubeConfig, infrav1.BootstrapKubeconfigFinalizer)
			Expect(helper.Patch(ctx, bootstrapKubeConfig)).To(Succeed())

			Expect(k8sClientUncached.Delete(ctx, bootstrapKubeConfig)).To(Succeed())
			WaitForObjectToBeUpdatedInCache(bootstrapKubeConfig, func(object client.Object) bool {
				return !object.GetDeletionTimestamp().IsZero()
			})

			_, err = bootstrapKubeconfigReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: bootstrapKubeconfigLookupKey})
			Expect(err).NotTo(HaveOccurred())

			err = k8sClientUncached.Get(ctx, bootstrapKubeconfigLookupKey, &infrav1.BootstrapKubeconfig{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		})

		It("should not delete the bootstrap token Secret when host-namespace annotation does not match", func() {
			_, err := bootstrapKubeconfigReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: bootstrapKubeconfigLookupKey})
			Expect(err).NotTo(HaveOccurred())

			createdBootstrapKubeconfig := &infrav1.BootstrapKubeconfig{}
			Expect(k8sClientUncached.Get(ctx, bootstrapKubeconfigLookupKey, createdBootstrapKubeconfig)).To(Succeed())
			Expect(createdBootstrapKubeconfig.Status.BootstrapKubeconfigData).NotTo(BeNil())

			bootstrapKubeconfigFileData, err := clientcmd.Load([]byte(*createdBootstrapKubeconfig.Status.BootstrapKubeconfigData))
			Expect(err).NotTo(HaveOccurred())
			tokenID, _, found := strings.Cut(bootstrapKubeconfigFileData.AuthInfos[infrav1.DefaultAuth].Token, ".")
			Expect(found).To(BeTrue())
			tokenKey := types.NamespacedName{Namespace: metav1.NamespaceSystem, Name: "bootstrap-token-" + tokenID}

			tokenSecret := &corev1.Secret{}
			Expect(k8sClientUncached.Get(ctx, tokenKey, tokenSecret)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClientUncached.Delete(ctx, tokenSecret))).To(Succeed())
			})
			tokenSecret.Annotations[infrav1.BootstrapTokenHostNamespaceAnnotation] = "other-namespace"
			Expect(k8sClientUncached.Update(ctx, tokenSecret)).To(Succeed())
			WaitForObjectToBeUpdatedInCache(tokenSecret, func(object client.Object) bool {
				return object.GetAnnotations()[infrav1.BootstrapTokenHostNamespaceAnnotation] == "other-namespace"
			})

			Expect(k8sClientUncached.Delete(ctx, createdBootstrapKubeconfig)).To(Succeed())
			WaitForObjectToBeUpdatedInCache(createdBootstrapKubeconfig, func(object client.Object) bool {
				return !object.GetDeletionTimestamp().IsZero()
			})

			_, err = bootstrapKubeconfigReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: bootstrapKubeconfigLookupKey})
			Expect(err).NotTo(HaveOccurred())

			// Secret must still exist, while BootstrapKubeconfig is deleted.
			Expect(k8sClientUncached.Get(ctx, tokenKey, &corev1.Secret{})).To(Succeed())
			err = k8sClientUncached.Get(ctx, bootstrapKubeconfigLookupKey, &infrav1.BootstrapKubeconfig{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		})

		It("should not delete the bootstrap token Secret when host-name annotation does not match", func() {
			_, err := bootstrapKubeconfigReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: bootstrapKubeconfigLookupKey})
			Expect(err).NotTo(HaveOccurred())

			createdBootstrapKubeconfig := &infrav1.BootstrapKubeconfig{}
			Expect(k8sClientUncached.Get(ctx, bootstrapKubeconfigLookupKey, createdBootstrapKubeconfig)).To(Succeed())
			Expect(createdBootstrapKubeconfig.Status.BootstrapKubeconfigData).NotTo(BeNil())

			bootstrapKubeconfigFileData, err := clientcmd.Load([]byte(*createdBootstrapKubeconfig.Status.BootstrapKubeconfigData))
			Expect(err).NotTo(HaveOccurred())
			tokenID, _, found := strings.Cut(bootstrapKubeconfigFileData.AuthInfos[infrav1.DefaultAuth].Token, ".")
			Expect(found).To(BeTrue())
			tokenKey := types.NamespacedName{Namespace: metav1.NamespaceSystem, Name: "bootstrap-token-" + tokenID}

			tokenSecret := &corev1.Secret{}
			Expect(k8sClientUncached.Get(ctx, tokenKey, tokenSecret)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClientUncached.Delete(ctx, tokenSecret))).To(Succeed())
			})
			tokenSecret.Annotations[infrav1.BootstrapTokenHostNameAnnotation] = "other-host"
			Expect(k8sClientUncached.Update(ctx, tokenSecret)).To(Succeed())
			WaitForObjectToBeUpdatedInCache(tokenSecret, func(object client.Object) bool {
				return object.GetAnnotations()[infrav1.BootstrapTokenHostNameAnnotation] == "other-host"
			})

			Expect(k8sClientUncached.Delete(ctx, createdBootstrapKubeconfig)).To(Succeed())
			WaitForObjectToBeUpdatedInCache(createdBootstrapKubeconfig, func(object client.Object) bool {
				return !object.GetDeletionTimestamp().IsZero()
			})

			_, err = bootstrapKubeconfigReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: bootstrapKubeconfigLookupKey})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClientUncached.Get(ctx, tokenKey, &corev1.Secret{})).To(Succeed())
			err = k8sClientUncached.Get(ctx, bootstrapKubeconfigLookupKey, &infrav1.BootstrapKubeconfig{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		})

		It("should not delete the bootstrap token Secret when BYOH ownership annotations are absent", func() {
			_, err := bootstrapKubeconfigReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: bootstrapKubeconfigLookupKey})
			Expect(err).NotTo(HaveOccurred())

			createdBootstrapKubeconfig := &infrav1.BootstrapKubeconfig{}
			Expect(k8sClientUncached.Get(ctx, bootstrapKubeconfigLookupKey, createdBootstrapKubeconfig)).To(Succeed())
			Expect(createdBootstrapKubeconfig.Status.BootstrapKubeconfigData).NotTo(BeNil())

			bootstrapKubeconfigFileData, err := clientcmd.Load([]byte(*createdBootstrapKubeconfig.Status.BootstrapKubeconfigData))
			Expect(err).NotTo(HaveOccurred())
			tokenID, _, found := strings.Cut(bootstrapKubeconfigFileData.AuthInfos[infrav1.DefaultAuth].Token, ".")
			Expect(found).To(BeTrue())
			tokenKey := types.NamespacedName{Namespace: metav1.NamespaceSystem, Name: "bootstrap-token-" + tokenID}

			tokenSecret := &corev1.Secret{}
			Expect(k8sClientUncached.Get(ctx, tokenKey, tokenSecret)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClientUncached.Delete(ctx, tokenSecret))).To(Succeed())
			})
			tokenSecret.Annotations = nil
			Expect(k8sClientUncached.Update(ctx, tokenSecret)).To(Succeed())
			WaitForObjectToBeUpdatedInCache(tokenSecret, func(object client.Object) bool {
				return len(object.GetAnnotations()) == 0
			})

			Expect(k8sClientUncached.Delete(ctx, createdBootstrapKubeconfig)).To(Succeed())
			WaitForObjectToBeUpdatedInCache(createdBootstrapKubeconfig, func(object client.Object) bool {
				return !object.GetDeletionTimestamp().IsZero()
			})

			_, err = bootstrapKubeconfigReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: bootstrapKubeconfigLookupKey})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClientUncached.Get(ctx, tokenKey, &corev1.Secret{})).To(Succeed())
			err = k8sClientUncached.Get(ctx, bootstrapKubeconfigLookupKey, &infrav1.BootstrapKubeconfig{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		})

		It("should delete the bootstrap token Secret with a UID precondition", func() {
			_, err := bootstrapKubeconfigReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: bootstrapKubeconfigLookupKey})
			Expect(err).NotTo(HaveOccurred())

			createdBootstrapKubeconfig := &infrav1.BootstrapKubeconfig{}
			Expect(k8sClientUncached.Get(ctx, bootstrapKubeconfigLookupKey, createdBootstrapKubeconfig)).To(Succeed())
			Expect(createdBootstrapKubeconfig.Status.BootstrapKubeconfigData).NotTo(BeNil())

			bootstrapKubeconfigFileData, err := clientcmd.Load([]byte(*createdBootstrapKubeconfig.Status.BootstrapKubeconfigData))
			Expect(err).NotTo(HaveOccurred())
			tokenID, _, found := strings.Cut(bootstrapKubeconfigFileData.AuthInfos[infrav1.DefaultAuth].Token, ".")
			Expect(found).To(BeTrue())
			tokenKey := types.NamespacedName{Namespace: metav1.NamespaceSystem, Name: "bootstrap-token-" + tokenID}

			originalSecret := &corev1.Secret{}
			Expect(k8sClientUncached.Get(ctx, tokenKey, originalSecret)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClientUncached.Delete(ctx, &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Namespace: tokenKey.Namespace, Name: tokenKey.Name},
				}))).To(Succeed())
			})

			Expect(k8sClientUncached.Delete(ctx, createdBootstrapKubeconfig)).To(Succeed())

			var capturedUID *types.UID
			replaced := false
			watchClient, clientErr := client.NewWithWatch(cfg, client.Options{Scheme: scheme.Scheme})
			Expect(clientErr).NotTo(HaveOccurred())
			interceptedClient := interceptor.NewClient(watchClient, interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if secret, ok := obj.(*corev1.Secret); ok && secret.Name == tokenKey.Name && !replaced {
						deleteOpts := &client.DeleteOptions{}
						for _, opt := range opts {
							opt.ApplyToDelete(deleteOpts)
						}
						if deleteOpts.Preconditions != nil {
							capturedUID = deleteOpts.Preconditions.UID
						}
						// Simulate the Secret being replaced with a different UID and owner
						// between Get and Delete.
						Expect(c.Delete(ctx, originalSecret)).To(Succeed())
						replacement := &corev1.Secret{
							ObjectMeta: metav1.ObjectMeta{
								Name:      tokenKey.Name,
								Namespace: tokenKey.Namespace,
								Annotations: map[string]string{
									infrav1.BootstrapTokenHostNamespaceAnnotation: "other-namespace",
									infrav1.BootstrapTokenHostNameAnnotation:      "other-host",
								},
							},
						}
						Expect(c.Create(ctx, replacement)).To(Succeed())
						replaced = true
					}
					return c.Delete(ctx, obj, opts...)
				},
			})

			reconcilerWithInterceptor := &controllers.BootstrapKubeconfigReconciler{
				Client: interceptedClient,
			}
			_, err = reconcilerWithInterceptor.Reconcile(ctx, reconcile.Request{
				NamespacedName: bootstrapKubeconfigLookupKey})
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsConflict(err)).To(BeTrue())
			Expect(capturedUID).NotTo(BeNil())
			Expect(*capturedUID).To(Equal(originalSecret.UID))

			// The replacement Secret must still exist after the precondition failure.
			remainingSecret := &corev1.Secret{}
			Expect(k8sClientUncached.Get(ctx, tokenKey, remainingSecret)).To(Succeed())
			Expect(remainingSecret.UID).NotTo(Equal(originalSecret.UID))

			// A subsequent reconcile observes the replacement's non-matching annotations,
			// leaves it intact, and removes the finalizer.
			_, err = reconcilerWithInterceptor.Reconcile(ctx, reconcile.Request{
				NamespacedName: bootstrapKubeconfigLookupKey})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClientUncached.Get(ctx, tokenKey, &corev1.Secret{})).To(Succeed())
			err = k8sClientUncached.Get(ctx, bootstrapKubeconfigLookupKey, &infrav1.BootstrapKubeconfig{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		})

		AfterEach(func() {
			Expect(client.IgnoreNotFound(k8sClientUncached.Delete(ctx, bootstrapKubeConfig))).ToNot(HaveOccurred())
		})
	})
})
