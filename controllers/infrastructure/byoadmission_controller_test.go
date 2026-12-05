// Copyright 2021 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package controllers_test

import (
	"context"
	"crypto/x509/pkix"
	"encoding/asn1"
	"errors"
	"net"
	"net/url"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	infrastructurev1beta1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/test/builder"
	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var _ = Describe("Controllers/ByoadmissionController", func() {
	const (
		hostNamespace = "my-namespace"
		hostName      = "my-host"
		// csrName is a name that the API server generates for the CSR with
		// which an agent registers its host.
		csrName = "byoh-csr-" + hostNamespace + "." + hostName + "-x7k2p"
		// renewalCSRName is a name that the API server generates for the
		// CSR with which an agent renews the certificate of its host.
		renewalCSRName = "csr-b9q4z"
		// bootstrapUser is the user of a bootstrap token of BYOH.
		bootstrapUser = "system:bootstrap:abcdef"
		// tokenSecretName is the Secret of the bootstrap token of
		// bootstrapUser.
		tokenSecretName = "bootstrap-token-abcdef"
		// csrUID is the UID of the CSRs, which the fake clientset does not
		// set.
		csrUID = "csr-uid"
	)
	var (
		hostUser        = "byoh:host:" + hostNamespace + ":" + hostName
		bootstrapGroups = []string{"system:bootstrappers", infrastructurev1beta1.BootstrapTokenExtraGroups, "system:authenticated"}
		hostGroups      = []string{infrastructurev1beta1.HostsGroup, "system:authenticated"}
	)

	// hostCSR returns a builder of the CSR that an agent creates with a
	// bootstrap token to register its host.
	hostCSR := func() *builder.CertificateSigningRequestBuilder {
		return builder.CertificateSigningRequest(csrName, hostUser, infrastructurev1beta1.HostsGroup, 2048).
			WithRequester(bootstrapUser, bootstrapGroups...)
	}

	// reconcileCSR creates the CSR, reconciles it, and returns the result.
	reconcileCSR := func(csrBuilder *builder.CertificateSigningRequestBuilder) *certv1.CertificateSigningRequest {
		csr, err := csrBuilder.Build()
		Expect(err).NotTo(HaveOccurred())
		csr.UID = csrUID
		_, err = clientSetFake.CertificatesV1().CertificateSigningRequests().Create(ctx, csr, v1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			Expect(clientSetFake.CertificatesV1().CertificateSigningRequests().Delete(ctx, csr.Name, v1.DeleteOptions{})).To(Succeed())
		})

		_, err = byoAdmissionReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: csr.Name}})
		Expect(err).NotTo(HaveOccurred())

		updated, err := clientSetFake.CertificatesV1().CertificateSigningRequests().Get(ctx, csr.Name, v1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		return updated
	}

	approved := certv1.CertificateSigningRequestCondition{
		Type:   certv1.CertificateApproved,
		Reason: "Approved by ByoAdmission Controller",
		Status: corev1.ConditionTrue,
	}

	// getToken returns the Secret of the bootstrap token of bootstrapUser.
	getToken := func() (*corev1.Secret, error) {
		return clientSetFake.CoreV1().Secrets("kube-system").Get(ctx, tokenSecretName, v1.GetOptions{})
	}
	// updateToken changes the Secret of the bootstrap token of bootstrapUser.
	updateToken := func(mutate func(*corev1.Secret)) {
		token, err := getToken()
		Expect(err).NotTo(HaveOccurred())
		mutate(token)
		_, err = clientSetFake.CoreV1().Secrets("kube-system").Update(ctx, token, v1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
	}

	BeforeEach(func() {
		ctx = context.Background()

		// The bootstrap token of bootstrapUser, which the BootstrapKubeconfig
		// controller binds to the host of the CSR.
		token := &corev1.Secret{
			ObjectMeta: v1.ObjectMeta{
				Name:      tokenSecretName,
				Namespace: "kube-system",
				Annotations: map[string]string{
					infrastructurev1beta1.BootstrapTokenHostNamespaceAnnotation: hostNamespace,
					infrastructurev1beta1.BootstrapTokenHostNameAnnotation:      hostName,
				},
			},
			Type: "bootstrap.kubernetes.io/token",
			Data: map[string][]byte{
				"token-id":     []byte("abcdef"),
				"token-secret": []byte("0123456789abcdef"),
			},
		}
		_, err := clientSetFake.CoreV1().Secrets("kube-system").Create(ctx, token, v1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			err := clientSetFake.CoreV1().Secrets("kube-system").Delete(ctx, tokenSecretName, v1.DeleteOptions{})
			Expect(client.IgnoreNotFound(err)).To(Succeed())
		})
	})

	It("should return error for non-existent CSR", func() {
		// Call Reconcile method for a non-existing CSR
		objectKey := types.NamespacedName{Name: defaultByoHostName}
		_, err := byoAdmissionReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: objectKey})
		Expect(err).To(BeNil())
	})

	It("should approve the CSR of a host that registers with a bootstrap token", func() {
		csr := reconcileCSR(hostCSR())
		Expect(csr.Status.Conditions).To(ConsistOf(approved))
	})

	It("should approve the CSR with the key usages that the kubelet requests", func() {
		csr := reconcileCSR(hostCSR().WithUsages(certv1.UsageDigitalSignature, certv1.UsageKeyEncipherment, certv1.UsageClientAuth))
		Expect(csr.Status.Conditions).To(ConsistOf(approved))
	})

	It("should approve the CSR of a host whatever its name is, as the requester chooses it", func() {
		csr := reconcileCSR(builder.CertificateSigningRequest("byoh-csr-"+hostNamespace+".another-host-x7k2p", hostUser, infrastructurev1beta1.HostsGroup, 2048).
			WithRequester(bootstrapUser, bootstrapGroups...))
		Expect(csr.Status.Conditions).To(ConsistOf(approved))
	})

	It("should approve the CSR of a host that renews its certificate with the certificate itself", func() {
		csr := reconcileCSR(builder.CertificateSigningRequest(renewalCSRName, hostUser, infrastructurev1beta1.HostsGroup, 2048).
			WithRequester(hostUser, hostGroups...).
			WithUsages(certv1.UsageDigitalSignature, certv1.UsageClientAuth))
		Expect(csr.Status.Conditions).To(ConsistOf(approved))
	})

	DescribeTable("should deny the CSR that is not one of a host",
		func(csrBuilder func() *builder.CertificateSigningRequestBuilder, message string) {
			csr := reconcileCSR(csrBuilder())
			Expect(csr.Status.Conditions).To(HaveLen(1))
			Expect(csr.Status.Conditions[0].Type).To(Equal(certv1.CertificateDenied))
			Expect(csr.Status.Conditions[0].Status).To(Equal(corev1.ConditionTrue))
			Expect(csr.Status.Conditions[0].Reason).To(Equal("ByohCSRInvalid"))
			Expect(csr.Status.Conditions[0].Message).To(ContainSubstring(message))
		},
		Entry("with another usage", func() *builder.CertificateSigningRequestBuilder {
			return hostCSR().WithUsages(certv1.UsageClientAuth, certv1.UsageServerAuth)
		}, "the usages must be one of"),
		Entry("with another organization", func() *builder.CertificateSigningRequestBuilder {
			return hostCSR().WithOrganizations("system:masters")
		}, "the organization must be only"),
		Entry("with an extra organization", func() *builder.CertificateSigningRequestBuilder {
			return hostCSR().WithOrganizations(infrastructurev1beta1.HostsGroup, "system:masters")
		}, "the organization must be only"),
		Entry("with a common name that is not of a host", func() *builder.CertificateSigningRequestBuilder {
			return builder.CertificateSigningRequest(csrName, "kubernetes-admin", infrastructurev1beta1.HostsGroup, 2048).
				WithRequester(bootstrapUser, bootstrapGroups...)
		}, "the common name must be"),
		Entry("with a common name without a namespace", func() *builder.CertificateSigningRequestBuilder {
			return builder.CertificateSigningRequest(csrName, "byoh:host:"+hostName, infrastructurev1beta1.HostsGroup, 2048).
				WithRequester(bootstrapUser, bootstrapGroups...)
		}, "the common name must be byoh:host:<namespace>:<host name>"),
		Entry("with an invalid namespace", func() *builder.CertificateSigningRequestBuilder {
			return builder.CertificateSigningRequest("byoh-csr-my.namespace."+hostName, "byoh:host:my.namespace:"+hostName, infrastructurev1beta1.HostsGroup, 2048).
				WithRequester(bootstrapUser, bootstrapGroups...)
		}, `the namespace "my.namespace" in the common name is invalid`),
		Entry("with an empty namespace", func() *builder.CertificateSigningRequestBuilder {
			return builder.CertificateSigningRequest("byoh-csr-."+hostName, "byoh:host::"+hostName, infrastructurev1beta1.HostsGroup, 2048).
				WithRequester(bootstrapUser, bootstrapGroups...)
		}, "the namespace \"\" in the common name is invalid"),
		Entry("with an invalid host name", func() *builder.CertificateSigningRequestBuilder {
			return builder.CertificateSigningRequest(csrName, "byoh:host:"+hostNamespace+":My_Host", infrastructurev1beta1.HostsGroup, 2048).
				WithRequester(bootstrapUser, bootstrapGroups...)
		}, `the host name "My_Host" in the common name is invalid`),
		Entry("with a host name with a colon", func() *builder.CertificateSigningRequestBuilder {
			return builder.CertificateSigningRequest(csrName, "byoh:host:"+hostNamespace+":my:host", infrastructurev1beta1.HostsGroup, 2048).
				WithRequester(bootstrapUser, bootstrapGroups...)
		}, `the host name "my:host" in the common name is invalid`),
		Entry("with an empty host name", func() *builder.CertificateSigningRequestBuilder {
			return builder.CertificateSigningRequest(csrName, "byoh:host:"+hostNamespace+":", infrastructurev1beta1.HostsGroup, 2048).
				WithRequester(bootstrapUser, bootstrapGroups...)
		}, "in the common name is invalid"),
		Entry("with an organizational unit", func() *builder.CertificateSigningRequestBuilder {
			return hostCSR().WithExtraNames(pkix.AttributeTypeAndValue{Type: asn1.ObjectIdentifier{2, 5, 4, 11}, Value: "system:masters"})
		}, "the subject must have only one organization and one common name"),
		Entry("with a user ID", func() *builder.CertificateSigningRequestBuilder {
			return hostCSR().WithExtraNames(pkix.AttributeTypeAndValue{Type: asn1.ObjectIdentifier{0, 9, 2342, 19200300, 100, 1, 1}, Value: "kubernetes-admin"})
		}, "the subject must have only one organization and one common name"),
		Entry("with a second common name", func() *builder.CertificateSigningRequestBuilder {
			return hostCSR().WithExtraNames(
				pkix.AttributeTypeAndValue{Type: asn1.ObjectIdentifier{2, 5, 4, 3}, Value: "kubernetes-admin"},
				pkix.AttributeTypeAndValue{Type: asn1.ObjectIdentifier{2, 5, 4, 3}, Value: hostUser},
			)
		}, "the subject must have only one organization and one common name"),
		Entry("with a DNS subject alternative name", func() *builder.CertificateSigningRequestBuilder {
			return hostCSR().WithDNSNames("example.com")
		}, "subject alternative names"),
		Entry("with an IP subject alternative name", func() *builder.CertificateSigningRequestBuilder {
			return hostCSR().WithIPAddresses(net.ParseIP("192.0.2.1"))
		}, "subject alternative names"),
		Entry("with an email subject alternative name", func() *builder.CertificateSigningRequestBuilder {
			return hostCSR().WithEmailAddresses("admin@example.com")
		}, "subject alternative names"),
		Entry("with a URI subject alternative name", func() *builder.CertificateSigningRequestBuilder {
			return hostCSR().WithURIs(&url.URL{Scheme: "spiffe", Host: "example.com", Path: "/admin"})
		}, "subject alternative names"),
		Entry("from a bootstrap token that is not of BYOH", func() *builder.CertificateSigningRequestBuilder {
			return hostCSR().WithRequester(bootstrapUser, "system:bootstrappers", "system:bootstrappers:kubeadm:default-node-token", "system:authenticated")
		}, "the requester"),
		Entry("from a user in the group of the bootstrap tokens of BYOH that is not a bootstrap token", func() *builder.CertificateSigningRequestBuilder {
			return hostCSR().WithRequester("kubernetes-admin", infrastructurev1beta1.BootstrapTokenExtraGroups)
		}, "the requester"),
		Entry("from another host", func() *builder.CertificateSigningRequestBuilder {
			return hostCSR().WithRequester("byoh:host:"+hostNamespace+":another-host", hostGroups...)
		}, "the requester"),
		Entry("from the host of the same name in another namespace", func() *builder.CertificateSigningRequestBuilder {
			return hostCSR().WithRequester("byoh:host:another-namespace:"+hostName, hostGroups...)
		}, "the requester"),
		Entry("from a user of the name of the host that is not in the group of the hosts", func() *builder.CertificateSigningRequestBuilder {
			return hostCSR().WithRequester(hostUser, "system:authenticated")
		}, "the requester"),
		Entry("from another user", func() *builder.CertificateSigningRequestBuilder {
			return hostCSR().WithRequester("kubernetes-admin", "kubeadm:cluster-admins", "system:authenticated")
		}, "the requester"),
	)

	It("should truncate the values of the CSR in the message", func() {
		longName := strings.Repeat("x", 1000)
		csr := reconcileCSR(builder.CertificateSigningRequest(csrName, longName, infrastructurev1beta1.HostsGroup, 2048).
			WithRequester(bootstrapUser, bootstrapGroups...))
		Expect(csr.Status.Conditions).To(HaveLen(1))
		Expect(csr.Status.Conditions[0].Type).To(Equal(certv1.CertificateDenied))
		Expect(csr.Status.Conditions[0].Message).To(ContainSubstring(strings.Repeat("x", 64) + "..."))
		Expect(csr.Status.Conditions[0].Message).NotTo(ContainSubstring(strings.Repeat("x", 65)))
	})

	It("should return an error when it fails to update the approval", func() {
		reactionChain := clientSetFake.ReactionChain
		DeferCleanup(func() {
			clientSetFake.ReactionChain = reactionChain
		})
		clientSetFake.PrependReactor("update", "certificatesigningrequests", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if action.GetSubresource() != "approval" {
				return false, nil, nil
			}
			return true, nil, errors.New("failed to update the approval")
		})

		csr, err := hostCSR().Build()
		Expect(err).NotTo(HaveOccurred())
		csr.UID = csrUID
		_, err = clientSetFake.CertificatesV1().CertificateSigningRequests().Create(ctx, csr, v1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			Expect(clientSetFake.CertificatesV1().CertificateSigningRequests().Delete(ctx, csr.Name, v1.DeleteOptions{})).To(Succeed())
		})

		_, err = byoAdmissionReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: csr.Name}})
		Expect(err).To(MatchError("failed to update the approval"))
	})

	It("should leave the CSR for another signer", func() {
		csr := reconcileCSR(hostCSR().WithSignerName("kubernetes.io/kubelet-serving"))
		Expect(csr.Status.Conditions).To(BeEmpty())
	})

	It("should not approve a denied CSR", func() {
		denied := certv1.CertificateSigningRequestCondition{Type: certv1.CertificateDenied}
		csr, err := hostCSR().Build()
		Expect(err).NotTo(HaveOccurred())
		csr.Status.Conditions = append(csr.Status.Conditions, denied)
		_, err = clientSetFake.CertificatesV1().CertificateSigningRequests().Create(ctx, csr, v1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			Expect(clientSetFake.CertificatesV1().CertificateSigningRequests().Delete(ctx, csr.Name, v1.DeleteOptions{})).To(Succeed())
		})

		_, err = byoAdmissionReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: csr.Name}})
		Expect(err).NotTo(HaveOccurred())

		updated, err := clientSetFake.CertificatesV1().CertificateSigningRequests().Get(ctx, csr.Name, v1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(updated.Status.Conditions).To(ConsistOf(denied))
	})

	It("should not approve an already approved CSR again", func() {
		approvedBefore := certv1.CertificateSigningRequestCondition{Type: certv1.CertificateApproved}
		csr, err := hostCSR().Build()
		Expect(err).NotTo(HaveOccurred())
		csr.Status.Conditions = append(csr.Status.Conditions, approvedBefore)
		_, err = clientSetFake.CertificatesV1().CertificateSigningRequests().Create(ctx, csr, v1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			Expect(clientSetFake.CertificatesV1().CertificateSigningRequests().Delete(ctx, csr.Name, v1.DeleteOptions{})).To(Succeed())
		})

		_, err = byoAdmissionReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: csr.Name}})
		Expect(err).NotTo(HaveOccurred())

		updated, err := clientSetFake.CertificatesV1().CertificateSigningRequests().Get(ctx, csr.Name, v1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(updated.Status.Conditions).To(ConsistOf(approvedBefore))
	})

	Context("When it checks the bootstrap token of the requester", func() {
		It("should mark the bootstrap token used for the CSR when it approves the CSR", func() {
			csr := reconcileCSR(hostCSR())
			Expect(csr.Status.Conditions).To(ConsistOf(approved))

			token, err := getToken()
			Expect(err).NotTo(HaveOccurred())
			Expect(token.Annotations).To(HaveKeyWithValue(infrastructurev1beta1.BootstrapTokenCSRUIDAnnotation, csrUID))
		})

		It("should approve the CSR again when the bootstrap token has been marked used for it", func() {
			// The approval failed after the token was marked.
			updateToken(func(token *corev1.Secret) {
				token.Annotations[infrastructurev1beta1.BootstrapTokenCSRUIDAnnotation] = csrUID
			})
			csr := reconcileCSR(hostCSR())
			Expect(csr.Status.Conditions).To(ConsistOf(approved))
		})

		DescribeTable("should deny the CSR when the bootstrap token is not for the host",
			func(mutate func(*corev1.Secret), message string) {
				if mutate == nil {
					Expect(clientSetFake.CoreV1().Secrets("kube-system").Delete(ctx, tokenSecretName, v1.DeleteOptions{})).To(Succeed())
				} else {
					updateToken(mutate)
				}
				before, _ := getToken()

				csr := reconcileCSR(hostCSR())
				Expect(csr.Status.Conditions).To(HaveLen(1))
				Expect(csr.Status.Conditions[0].Type).To(Equal(certv1.CertificateDenied))
				Expect(csr.Status.Conditions[0].Reason).To(Equal("ByohCSRInvalid"))
				Expect(csr.Status.Conditions[0].Message).To(ContainSubstring(message))

				// The token is not marked used for a denied CSR.
				after, _ := getToken()
				Expect(after).To(Equal(before))
			},
			Entry("when the token is not found", nil, "the bootstrap token abcdef of the requester is not found"),
			Entry("when the token is not bound to a host", func(token *corev1.Secret) {
				token.Annotations = nil
			}, "the bootstrap token abcdef is not bound to a host"),
			Entry("when the token is bound to another host", func(token *corev1.Secret) {
				token.Annotations[infrastructurev1beta1.BootstrapTokenHostNameAnnotation] = "another-host"
			}, "the bootstrap token abcdef is for the host my-namespace/another-host, not my-namespace/my-host"),
			Entry("when the token is bound to the host of the name in another namespace", func(token *corev1.Secret) {
				token.Annotations[infrastructurev1beta1.BootstrapTokenHostNamespaceAnnotation] = "another-namespace"
			}, "the bootstrap token abcdef is for the host another-namespace/my-host, not my-namespace/my-host"),
			Entry("when the token has been used for another CSR, such as the CSR of the same name deleted and created again", func(token *corev1.Secret) {
				token.Annotations[infrastructurev1beta1.BootstrapTokenCSRUIDAnnotation] = "another-uid"
			}, "the bootstrap token abcdef has been used for another CSR, whose UID is another-uid"),
			Entry("when the Secret is not of a bootstrap token", func(token *corev1.Secret) {
				token.Type = corev1.SecretTypeOpaque
			}, "the Secret of the bootstrap token abcdef is not a bootstrap token"),
			Entry("when the Secret is of another token", func(token *corev1.Secret) {
				token.Data["token-id"] = []byte("ghijkl")
			}, "the Secret of the bootstrap token abcdef is not a bootstrap token"),
		)

		It("should deny the CSR without a UID", func() {
			csr, err := hostCSR().Build()
			Expect(err).NotTo(HaveOccurred())
			_, err = clientSetFake.CertificatesV1().CertificateSigningRequests().Create(ctx, csr, v1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() {
				Expect(clientSetFake.CertificatesV1().CertificateSigningRequests().Delete(ctx, csr.Name, v1.DeleteOptions{})).To(Succeed())
			})

			_, err = byoAdmissionReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: csr.Name}})
			Expect(err).NotTo(HaveOccurred())

			updated, err := clientSetFake.CertificatesV1().CertificateSigningRequests().Get(ctx, csr.Name, v1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updated.Status.Conditions).To(HaveLen(1))
			Expect(updated.Status.Conditions[0].Type).To(Equal(certv1.CertificateDenied))
			Expect(updated.Status.Conditions[0].Message).To(Equal("the CSR has no UID"))
		})

		It("should deny the CSR of a requester that is not a valid bootstrap token", func() {
			csr := reconcileCSR(hostCSR().WithRequester("system:bootstrap:ABC/../x", bootstrapGroups...))
			Expect(csr.Status.Conditions).To(HaveLen(1))
			Expect(csr.Status.Conditions[0].Type).To(Equal(certv1.CertificateDenied))
			Expect(csr.Status.Conditions[0].Message).To(ContainSubstring("is not a bootstrap token"))
		})

		It("should return an error and not approve the CSR when it fails to mark the bootstrap token", func() {
			reactionChain := clientSetFake.ReactionChain
			DeferCleanup(func() {
				clientSetFake.ReactionChain = reactionChain
			})
			clientSetFake.PrependReactor("update", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, apierrors.NewConflict(corev1.Resource("secrets"), tokenSecretName, errors.New("the object has been modified"))
			})

			csr, err := hostCSR().Build()
			Expect(err).NotTo(HaveOccurred())
			csr.UID = csrUID
			_, err = clientSetFake.CertificatesV1().CertificateSigningRequests().Create(ctx, csr, v1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() {
				Expect(clientSetFake.CertificatesV1().CertificateSigningRequests().Delete(ctx, csr.Name, v1.DeleteOptions{})).To(Succeed())
			})

			_, err = byoAdmissionReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: csr.Name}})
			Expect(err).To(HaveOccurred())

			updated, err := clientSetFake.CertificatesV1().CertificateSigningRequests().Get(ctx, csr.Name, v1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updated.Status.Conditions).To(BeEmpty())
		})
	})

	Context("When the CSR of a host is approved", func() {
		// reconcileApprovedCSR creates the CSR approved, with the certificate
		// when issued is true, and reconciles it.
		reconcileApprovedCSR := func(issued bool) {
			csr, err := hostCSR().Build()
			Expect(err).NotTo(HaveOccurred())
			csr.UID = csrUID
			csr.Status.Conditions = append(csr.Status.Conditions, approved)
			if issued {
				csr.Status.Certificate = []byte("certificate")
			}
			_, err = clientSetFake.CertificatesV1().CertificateSigningRequests().Create(ctx, csr, v1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() {
				Expect(clientSetFake.CertificatesV1().CertificateSigningRequests().Delete(ctx, csr.Name, v1.DeleteOptions{})).To(Succeed())
			})

			_, err = byoAdmissionReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: csr.Name}})
			Expect(err).NotTo(HaveOccurred())
		}
		// createByoHost creates the ByoHost of the host, and waits until the
		// cache of the reconciler has it.
		createByoHost := func() {
			k8sClientUncached, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
			Expect(err).NotTo(HaveOccurred())
			namespace := &corev1.Namespace{ObjectMeta: v1.ObjectMeta{Name: hostNamespace}}
			if err := k8sClientUncached.Create(ctx, namespace); err != nil {
				Expect(apierrors.IsAlreadyExists(err)).To(BeTrue(), "%v", err)
			}
			byoHost := &infrastructurev1beta1.ByoHost{ObjectMeta: v1.ObjectMeta{Name: hostName, Namespace: hostNamespace}}
			Expect(k8sClientUncached.Create(ctx, byoHost)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClientUncached.Delete(ctx, byoHost)).To(Succeed())
			})
			WaitForObjectsToBePopulatedInCache(byoHost)
		}

		BeforeEach(func() {
			updateToken(func(token *corev1.Secret) {
				token.Annotations[infrastructurev1beta1.BootstrapTokenCSRUIDAnnotation] = csrUID
			})
		})

		It("should delete the bootstrap token once the certificate is issued and the ByoHost of the host exists", func() {
			createByoHost()
			reconcileApprovedCSR(true)

			_, err := getToken()
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "%v", err)
		})

		It("should keep the bootstrap token while the ByoHost of the host does not exist", func() {
			reconcileApprovedCSR(true)

			_, err := getToken()
			Expect(err).NotTo(HaveOccurred())
		})

		It("should keep the bootstrap token until the certificate is issued", func() {
			createByoHost()
			reconcileApprovedCSR(false)

			_, err := getToken()
			Expect(err).NotTo(HaveOccurred())
		})

		It("should keep the bootstrap token that has been used for another CSR", func() {
			updateToken(func(token *corev1.Secret) {
				token.Annotations[infrastructurev1beta1.BootstrapTokenCSRUIDAnnotation] = "another-uid"
			})
			createByoHost()
			reconcileApprovedCSR(true)

			_, err := getToken()
			Expect(err).NotTo(HaveOccurred())
		})
	})
})
