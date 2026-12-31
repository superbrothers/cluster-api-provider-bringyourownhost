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
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	infrastructurev1beta1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"
	controllers "github.com/superbrothers/cluster-api-provider-bringyourownhost/controllers/infrastructure"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/test/builder"
	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/cluster-api/util"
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
		// registrationID is the registration ID bound to the bootstrap token.
		registrationID = "0123456789abcdef"
		// newRegistrationID is a second valid registration ID for rotation and
		// auto-migration tests.
		newRegistrationID = "fedcba9876543210"
		// maxCSRExpirationSeconds is the 90-day cap enforced on host CSRs.
		maxCSRExpirationSeconds int32 = 90 * 24 * 60 * 60
	)
	var (
		legacyHostUser  = infrastructurev1beta1.HostUsername(hostNamespace, hostName)
		hostUser        = infrastructurev1beta1.HostUsernameWithRegistrationID(hostNamespace, hostName, registrationID)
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

		k8sClientUncached, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		ns := &corev1.Namespace{ObjectMeta: v1.ObjectMeta{Name: hostNamespace}}
		if err = k8sClientUncached.Create(ctx, ns); err != nil {
			Expect(apierrors.IsAlreadyExists(err)).To(BeTrue(), "%v", err)
		}
		DeferCleanup(func() {
			rbKey := types.NamespacedName{Namespace: hostNamespace, Name: "byohost-editor-" + hostName}
			deleteErr := k8sClientUncached.Delete(ctx, &rbacv1.RoleBinding{ObjectMeta: v1.ObjectMeta{Name: rbKey.Name, Namespace: rbKey.Namespace}})
			Expect(client.IgnoreNotFound(deleteErr)).To(Succeed())
			Eventually(func() bool {
				return apierrors.IsNotFound(byoAdmissionReconciler.Client.Get(ctx, rbKey, &rbacv1.RoleBinding{}))
			}).Should(BeTrue())

			hostKey := types.NamespacedName{Namespace: hostNamespace, Name: hostName}
			deleteErr = k8sClientUncached.Delete(ctx, &infrastructurev1beta1.ByoHost{ObjectMeta: v1.ObjectMeta{Name: hostKey.Name, Namespace: hostKey.Namespace}})
			Expect(client.IgnoreNotFound(deleteErr)).To(Succeed())
			Eventually(func() bool {
				return apierrors.IsNotFound(byoAdmissionReconciler.Client.Get(ctx, hostKey, &infrastructurev1beta1.ByoHost{}))
			}).Should(BeTrue())
		})

		// The bootstrap token of bootstrapUser, which the BootstrapKubeconfig
		// controller binds to the host of the CSR.
		token := &corev1.Secret{
			ObjectMeta: v1.ObjectMeta{
				Name:      tokenSecretName,
				Namespace: "kube-system",
				Annotations: map[string]string{
					infrastructurev1beta1.BootstrapTokenHostNamespaceAnnotation:  hostNamespace,
					infrastructurev1beta1.BootstrapTokenHostNameAnnotation:       hostName,
					infrastructurev1beta1.BootstrapTokenRegistrationIDAnnotation: registrationID,
				},
			},
			Type: "bootstrap.kubernetes.io/token",
			Data: map[string][]byte{
				"token-id":     []byte("abcdef"),
				"token-secret": []byte("0123456789abcdef"),
			},
		}
		_, err = clientSetFake.CoreV1().Secrets("kube-system").Create(ctx, token, v1.CreateOptions{})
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

	It("should approve the CSR of a host that registers with a bootstrap token and create its ByoHost with registrationID", func() {
		csr := reconcileCSR(hostCSR())
		Expect(csr.Status.Conditions).To(ConsistOf(approved))

		k8sClientUncached, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		byoHost := &infrastructurev1beta1.ByoHost{}
		Expect(k8sClientUncached.Get(ctx, types.NamespacedName{Namespace: hostNamespace, Name: hostName}, byoHost)).To(Succeed())
		Expect(byoHost.Spec).To(Equal(infrastructurev1beta1.ByoHostSpec{
			RegistrationID: registrationID,
		}))
	})

	It("should approve the bootstrap CSR when the ByoHost already exists, update only registrationID, and update its RoleBinding", func() {
		k8sClientUncached, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		existing := &infrastructurev1beta1.ByoHost{
			ObjectMeta: v1.ObjectMeta{
				Name:      hostName,
				Namespace: hostNamespace,
				Labels:    map[string]string{"role": "worker"},
			},
			Spec: infrastructurev1beta1.ByoHostSpec{
				ByoMachineRef:      &infrastructurev1beta1.ByoMachineReference{Name: "machine-1", UID: types.UID("machine-uid-1")},
				BootstrapSecret:    &infrastructurev1beta1.SecretReference{Name: "bootstrap-secret-1"},
				InstallationSecret: &infrastructurev1beta1.SecretReference{Name: "install-secret-1"},
				ResetRequested:     false,
				RegistrationID:     newRegistrationID,
			},
		}
		Expect(k8sClientUncached.Create(ctx, existing)).To(Succeed())
		existing.Status.HostInfo.Architecture = "amd64"
		Expect(k8sClientUncached.Status().Update(ctx, existing)).To(Succeed())
		WaitForObjectToBeUpdatedInCache(existing, func(object client.Object) bool {
			return object.(*infrastructurev1beta1.ByoHost).Status.HostInfo.Architecture == "amd64"
		})
		DeferCleanup(func() {
			current := &infrastructurev1beta1.ByoHost{}
			if getErr := k8sClientUncached.Get(ctx, types.NamespacedName{Namespace: hostNamespace, Name: hostName}, current); getErr == nil {
				current.Spec.ByoMachineRef = nil
				Expect(k8sClientUncached.Update(ctx, current)).To(Succeed())
			}
		})

		oldRB := &rbacv1.RoleBinding{
			ObjectMeta: v1.ObjectMeta{
				Name:      "byohost-editor-" + hostName,
				Namespace: hostNamespace,
			},
			RoleRef: rbacv1.RoleRef{
				APIGroup: rbacv1.GroupName,
				Kind:     "ClusterRole",
				Name:     "byoh-byohost-editor-role",
			},
			Subjects: []rbacv1.Subject{{
				APIGroup: rbacv1.GroupName,
				Kind:     rbacv1.UserKind,
				Name:     infrastructurev1beta1.HostUsernameWithRegistrationID(hostNamespace, hostName, newRegistrationID),
			}},
		}
		Expect(k8sClientUncached.Create(ctx, oldRB)).To(Succeed())
		WaitForObjectsToBePopulatedInCache(oldRB)

		csr := reconcileCSR(hostCSR())
		Expect(csr.Status.Conditions).To(ConsistOf(approved))

		updated := &infrastructurev1beta1.ByoHost{}
		Expect(k8sClientUncached.Get(ctx, types.NamespacedName{Namespace: hostNamespace, Name: hostName}, updated)).To(Succeed())
		Expect(updated.UID).To(Equal(existing.UID))
		Expect(updated.Labels).To(Equal(map[string]string{"role": "worker"}))
		Expect(updated.Spec.RegistrationID).To(Equal(registrationID))
		Expect(updated.Spec.ByoMachineRef).To(Equal(existing.Spec.ByoMachineRef))
		Expect(updated.Spec.BootstrapSecret).To(Equal(existing.Spec.BootstrapSecret))
		Expect(updated.Spec.InstallationSecret).To(Equal(existing.Spec.InstallationSecret))
		Expect(updated.Spec.ResetRequested).To(BeFalse())
		Expect(updated.Status.HostInfo.Architecture).To(Equal("amd64"))

		updatedRB := &rbacv1.RoleBinding{}
		Expect(k8sClientUncached.Get(ctx, types.NamespacedName{Namespace: hostNamespace, Name: "byohost-editor-" + hostName}, updatedRB)).To(Succeed())
		Expect(updatedRB.Subjects).To(ConsistOf(rbacv1.Subject{
			APIGroup: rbacv1.GroupName,
			Kind:     rbacv1.UserKind,
			Name:     hostUser,
		}))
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

	It("should approve the renewal CSR of a migrated host when requester and CN match spec.registrationID", func() {
		k8sClientUncached, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		byoHost := &infrastructurev1beta1.ByoHost{
			ObjectMeta: v1.ObjectMeta{Name: hostName, Namespace: hostNamespace},
			Spec:       infrastructurev1beta1.ByoHostSpec{RegistrationID: registrationID},
		}
		Expect(k8sClientUncached.Create(ctx, byoHost)).To(Succeed())
		WaitForObjectsToBePopulatedInCache(byoHost)

		csr := reconcileCSR(builder.CertificateSigningRequest(renewalCSRName, hostUser, infrastructurev1beta1.HostsGroup, 2048).
			WithRequester(hostUser, hostGroups...).
			WithUsages(certv1.UsageDigitalSignature, certv1.UsageClientAuth))
		Expect(csr.Status.Conditions).To(ConsistOf(approved))
	})

	It("should deny the renewal CSR of a migrated host when requester is legacy or has a mismatched registrationID", func() {
		k8sClientUncached, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		byoHost := &infrastructurev1beta1.ByoHost{
			ObjectMeta: v1.ObjectMeta{Name: hostName, Namespace: hostNamespace},
			Spec:       infrastructurev1beta1.ByoHostSpec{RegistrationID: registrationID},
		}
		Expect(k8sClientUncached.Create(ctx, byoHost)).To(Succeed())
		WaitForObjectsToBePopulatedInCache(byoHost)

		By("denying a legacy requester renewing with legacy CN")
		csr := reconcileCSR(builder.CertificateSigningRequest(renewalCSRName, legacyHostUser, infrastructurev1beta1.HostsGroup, 2048).
			WithRequester(legacyHostUser, hostGroups...).
			WithUsages(certv1.UsageDigitalSignature, certv1.UsageClientAuth))
		Expect(csr.Status.Conditions).To(HaveLen(1))
		Expect(csr.Status.Conditions[0].Type).To(Equal(certv1.CertificateDenied))
		Expect(csr.Status.Conditions[0].Message).To(ContainSubstring("current registration ID"))

		By("denying a legacy requester renewing with current registrationID CN")
		csr = reconcileCSR(builder.CertificateSigningRequest(renewalCSRName+"-2", hostUser, infrastructurev1beta1.HostsGroup, 2048).
			WithRequester(legacyHostUser, hostGroups...).
			WithUsages(certv1.UsageDigitalSignature, certv1.UsageClientAuth))
		Expect(csr.Status.Conditions).To(HaveLen(1))
		Expect(csr.Status.Conditions[0].Type).To(Equal(certv1.CertificateDenied))
		Expect(csr.Status.Conditions[0].Message).To(ContainSubstring("current registration ID"))

		By("denying a mismatched registrationID requester")
		otherHostUser := infrastructurev1beta1.HostUsernameWithRegistrationID(hostNamespace, hostName, newRegistrationID)
		csr = reconcileCSR(builder.CertificateSigningRequest(renewalCSRName+"-3", otherHostUser, infrastructurev1beta1.HostsGroup, 2048).
			WithRequester(otherHostUser, hostGroups...).
			WithUsages(certv1.UsageDigitalSignature, certv1.UsageClientAuth))
		Expect(csr.Status.Conditions).To(HaveLen(1))
		Expect(csr.Status.Conditions[0].Type).To(Equal(certv1.CertificateDenied))
		Expect(csr.Status.Conditions[0].Message).To(ContainSubstring("current registration ID"))

		By("denying a matching requester requesting a different registrationID in CN")
		csr = reconcileCSR(builder.CertificateSigningRequest(renewalCSRName+"-4", otherHostUser, infrastructurev1beta1.HostsGroup, 2048).
			WithRequester(hostUser, hostGroups...).
			WithUsages(certv1.UsageDigitalSignature, certv1.UsageClientAuth))
		Expect(csr.Status.Conditions).To(HaveLen(1))
		Expect(csr.Status.Conditions[0].Type).To(Equal(certv1.CertificateDenied))
		Expect(csr.Status.Conditions[0].Message).To(ContainSubstring("the requester"))
	})

	It("should auto-migrate an unmigrated ByoHost when its legacy agent renews with a valid registrationID in CN", func() {
		k8sClientUncached, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		byoHost := &infrastructurev1beta1.ByoHost{
			ObjectMeta: v1.ObjectMeta{
				Name:      hostName,
				Namespace: hostNamespace,
				Labels:    map[string]string{"env": "prod"},
			},
		}
		Expect(k8sClientUncached.Create(ctx, byoHost)).To(Succeed())
		WaitForObjectsToBePopulatedInCache(byoHost)

		legacyRB := &rbacv1.RoleBinding{
			ObjectMeta: v1.ObjectMeta{
				Name:      "byohost-editor-" + hostName,
				Namespace: hostNamespace,
			},
			RoleRef: rbacv1.RoleRef{
				APIGroup: rbacv1.GroupName,
				Kind:     "ClusterRole",
				Name:     "byoh-byohost-editor-role",
			},
			Subjects: []rbacv1.Subject{{
				APIGroup: rbacv1.GroupName,
				Kind:     rbacv1.UserKind,
				Name:     legacyHostUser,
			}},
		}
		Expect(k8sClientUncached.Create(ctx, legacyRB)).To(Succeed())
		WaitForObjectsToBePopulatedInCache(legacyRB)

		migratedHostUser := infrastructurev1beta1.HostUsernameWithRegistrationID(hostNamespace, hostName, newRegistrationID)
		csr := reconcileCSR(builder.CertificateSigningRequest(renewalCSRName, migratedHostUser, infrastructurev1beta1.HostsGroup, 2048).
			WithRequester(legacyHostUser, hostGroups...).
			WithUsages(certv1.UsageDigitalSignature, certv1.UsageClientAuth))
		Expect(csr.Status.Conditions).To(ConsistOf(approved))

		updatedHost := &infrastructurev1beta1.ByoHost{}
		Expect(k8sClientUncached.Get(ctx, types.NamespacedName{Namespace: hostNamespace, Name: hostName}, updatedHost)).To(Succeed())
		Expect(updatedHost.Spec.RegistrationID).To(Equal(newRegistrationID))
		Expect(updatedHost.Labels).To(Equal(map[string]string{"env": "prod"}))

		updatedRB := &rbacv1.RoleBinding{}
		Expect(k8sClientUncached.Get(ctx, types.NamespacedName{Namespace: hostNamespace, Name: "byohost-editor-" + hostName}, updatedRB)).To(Succeed())
		Expect(updatedRB.Subjects).To(ConsistOf(rbacv1.Subject{
			APIGroup: rbacv1.GroupName,
			Kind:     rbacv1.UserKind,
			Name:     migratedHostUser,
		}))
	})

	It("should approve a legacy renewal CSR for an unmigrated ByoHost for skew compatibility", func() {
		k8sClientUncached, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		byoHost := &infrastructurev1beta1.ByoHost{ObjectMeta: v1.ObjectMeta{Name: hostName, Namespace: hostNamespace}}
		Expect(k8sClientUncached.Create(ctx, byoHost)).To(Succeed())
		WaitForObjectsToBePopulatedInCache(byoHost)

		csr := reconcileCSR(builder.CertificateSigningRequest(renewalCSRName, legacyHostUser, infrastructurev1beta1.HostsGroup, 2048).
			WithRequester(legacyHostUser, hostGroups...).
			WithUsages(certv1.UsageDigitalSignature, certv1.UsageClientAuth))
		Expect(csr.Status.Conditions).To(ConsistOf(approved))

		updatedHost := &infrastructurev1beta1.ByoHost{}
		Expect(k8sClientUncached.Get(ctx, types.NamespacedName{Namespace: hostNamespace, Name: hostName}, updatedHost)).To(Succeed())
		Expect(updatedHost.Spec.RegistrationID).To(BeEmpty())
	})

	It("should deny a renewal CSR with a registrationID requester when the ByoHost is unmigrated", func() {
		k8sClientUncached, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		byoHost := &infrastructurev1beta1.ByoHost{ObjectMeta: v1.ObjectMeta{Name: hostName, Namespace: hostNamespace}}
		Expect(k8sClientUncached.Create(ctx, byoHost)).To(Succeed())
		WaitForObjectsToBePopulatedInCache(byoHost)

		csr := reconcileCSR(builder.CertificateSigningRequest(renewalCSRName, hostUser, infrastructurev1beta1.HostsGroup, 2048).
			WithRequester(hostUser, hostGroups...).
			WithUsages(certv1.UsageDigitalSignature, certv1.UsageClientAuth))
		Expect(csr.Status.Conditions).To(HaveLen(1))
		Expect(csr.Status.Conditions[0].Type).To(Equal(certv1.CertificateDenied))
		Expect(csr.Status.Conditions[0].Message).To(ContainSubstring("unmigrated ByoHost"))
	})

	It("should deny the renewal CSR of a host when its ByoHost does not exist", func() {
		csr := reconcileCSR(builder.CertificateSigningRequest(renewalCSRName, hostUser, infrastructurev1beta1.HostsGroup, 2048).
			WithRequester(hostUser, hostGroups...).
			WithUsages(certv1.UsageDigitalSignature, certv1.UsageClientAuth))
		Expect(csr.Status.Conditions).To(HaveLen(1))
		Expect(csr.Status.Conditions[0].Type).To(Equal(certv1.CertificateDenied))
		Expect(csr.Status.Conditions[0].Status).To(Equal(corev1.ConditionTrue))
		Expect(csr.Status.Conditions[0].Reason).To(Equal("ByohCSRInvalid"))
		Expect(csr.Status.Conditions[0].Message).To(ContainSubstring("ByoHost " + hostNamespace + "/" + hostName + " not found"))

		k8sClientUncached, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(k8sClientUncached.Get(ctx, types.NamespacedName{Namespace: hostNamespace, Name: hostName}, &infrastructurev1beta1.ByoHost{}))).To(BeTrue())
		Expect(apierrors.IsNotFound(k8sClientUncached.Get(ctx, types.NamespacedName{Namespace: hostNamespace, Name: "byohost-editor-" + hostName}, &rbacv1.RoleBinding{}))).To(BeTrue())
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
		}, `the registration ID "host" in the common name is invalid`),
		Entry("with too many colons in the common name", func() *builder.CertificateSigningRequestBuilder {
			return builder.CertificateSigningRequest(csrName, "byoh:host:"+hostNamespace+":my:host:extra", infrastructurev1beta1.HostsGroup, 2048).
				WithRequester(bootstrapUser, bootstrapGroups...)
		}, "the common name must be byoh:host:<namespace>:<host name>[:<registration ID>]"),
		Entry("with an empty host name", func() *builder.CertificateSigningRequestBuilder {
			return builder.CertificateSigningRequest(csrName, "byoh:host:"+hostNamespace+":", infrastructurev1beta1.HostsGroup, 2048).
				WithRequester(bootstrapUser, bootstrapGroups...)
		}, "in the common name is invalid"),
		Entry("for a bootstrap CSR without a registration ID", func() *builder.CertificateSigningRequestBuilder {
			return builder.CertificateSigningRequest(csrName, legacyHostUser, infrastructurev1beta1.HostsGroup, 2048).
				WithRequester(bootstrapUser, bootstrapGroups...)
		}, "the common name of a bootstrap CSR must include a registration ID"),
		Entry("with an invalid registration ID in the common name", func() *builder.CertificateSigningRequestBuilder {
			return builder.CertificateSigningRequest(csrName, "byoh:host:"+hostNamespace+":"+hostName+":INVALID_ID", infrastructurev1beta1.HostsGroup, 2048).
				WithRequester(bootstrapUser, bootstrapGroups...)
		}, `the registration ID "INVALID_ID" in the common name is invalid`),
		Entry("with nil expirationSeconds", func() *builder.CertificateSigningRequestBuilder {
			return hostCSR().WithExpirationSeconds(nil)
		}, "expirationSeconds must be set and between 1 and 7776000 seconds"),
		Entry("with zero expirationSeconds", func() *builder.CertificateSigningRequestBuilder {
			return hostCSR().WithExpirationSeconds(ptr.To[int32](0))
		}, "expirationSeconds must be set and between 1 and 7776000 seconds"),
		Entry("with negative expirationSeconds", func() *builder.CertificateSigningRequestBuilder {
			return hostCSR().WithExpirationSeconds(ptr.To[int32](-1))
		}, "expirationSeconds must be set and between 1 and 7776000 seconds"),
		Entry("with expirationSeconds exceeding 90 days", func() *builder.CertificateSigningRequestBuilder {
			return hostCSR().WithExpirationSeconds(ptr.To[int32](maxCSRExpirationSeconds + 1))
		}, "expirationSeconds must be set and between 1 and 7776000 seconds"),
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

	Context("When MaxCSRExpiration is customized", func() {
		It("should enforce a custom shorter MaxCSRExpiration limit (30 days)", func() {
			const thirtyDaysSeconds int32 = 30 * 24 * 60 * 60
			customReconciler := &controllers.ByoAdmissionReconciler{
				ClientSet:        clientSetFake,
				Client:           byoAdmissionReconciler.Client,
				MaxCSRExpiration: 30 * 24 * time.Hour,
			}

			By("denying a CSR exceeding 30 days")
			deniedCSR, err := hostCSR().WithExpirationSeconds(ptr.To[int32](thirtyDaysSeconds + 1)).Build()
			Expect(err).NotTo(HaveOccurred())
			deniedCSR.Name = csrName + "-over30d"
			deniedCSR.UID = csrUID
			_, err = clientSetFake.CertificatesV1().CertificateSigningRequests().Create(ctx, deniedCSR, v1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() {
				Expect(clientSetFake.CertificatesV1().CertificateSigningRequests().Delete(ctx, deniedCSR.Name, v1.DeleteOptions{})).To(Succeed())
			})

			_, err = customReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: deniedCSR.Name}})
			Expect(err).NotTo(HaveOccurred())
			updatedDenied, err := clientSetFake.CertificatesV1().CertificateSigningRequests().Get(ctx, deniedCSR.Name, v1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedDenied.Status.Conditions).To(HaveLen(1))
			Expect(updatedDenied.Status.Conditions[0].Type).To(Equal(certv1.CertificateDenied))
			Expect(updatedDenied.Status.Conditions[0].Message).To(ContainSubstring("expirationSeconds must be set and between 1 and 2592000 seconds"))

			By("approving a CSR at exactly 30 days")
			allowedCSR, err := hostCSR().WithExpirationSeconds(ptr.To[int32](thirtyDaysSeconds)).Build()
			Expect(err).NotTo(HaveOccurred())
			allowedCSR.Name = csrName + "-30d"
			allowedCSR.UID = csrUID
			_, err = clientSetFake.CertificatesV1().CertificateSigningRequests().Create(ctx, allowedCSR, v1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() {
				Expect(clientSetFake.CertificatesV1().CertificateSigningRequests().Delete(ctx, allowedCSR.Name, v1.DeleteOptions{})).To(Succeed())
			})

			_, err = customReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: allowedCSR.Name}})
			Expect(err).NotTo(HaveOccurred())
			updatedAllowed, err := clientSetFake.CertificatesV1().CertificateSigningRequests().Get(ctx, allowedCSR.Name, v1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedAllowed.Status.Conditions).To(ConsistOf(approved))
		})

		It("should allow a custom longer MaxCSRExpiration limit (180 days)", func() {
			const oneHundredTwentyDaysSeconds int32 = 120 * 24 * 60 * 60
			customReconciler := &controllers.ByoAdmissionReconciler{
				ClientSet:        clientSetFake,
				Client:           byoAdmissionReconciler.Client,
				MaxCSRExpiration: 180 * 24 * time.Hour,
			}

			allowedCSR, err := hostCSR().WithExpirationSeconds(ptr.To[int32](oneHundredTwentyDaysSeconds)).Build()
			Expect(err).NotTo(HaveOccurred())
			allowedCSR.Name = csrName + "-120d"
			allowedCSR.UID = csrUID
			_, err = clientSetFake.CertificatesV1().CertificateSigningRequests().Create(ctx, allowedCSR, v1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() {
				Expect(clientSetFake.CertificatesV1().CertificateSigningRequests().Delete(ctx, allowedCSR.Name, v1.DeleteOptions{})).To(Succeed())
			})

			_, err = customReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: allowedCSR.Name}})
			Expect(err).NotTo(HaveOccurred())
			updatedAllowed, err := clientSetFake.CertificatesV1().CertificateSigningRequests().Get(ctx, allowedCSR.Name, v1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedAllowed.Status.Conditions).To(ConsistOf(approved))
		})
	})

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
			Entry("when the token has no registration ID", func(token *corev1.Secret) {
				delete(token.Annotations, infrastructurev1beta1.BootstrapTokenRegistrationIDAnnotation)
			}, "the bootstrap token abcdef has no valid registration ID"),
			Entry("when the token has an invalid registration ID", func(token *corev1.Secret) {
				token.Annotations[infrastructurev1beta1.BootstrapTokenRegistrationIDAnnotation] = "BAD"
			}, "the bootstrap token abcdef has no valid registration ID"),
			Entry("when the token is bound to another registration ID", func(token *corev1.Secret) {
				token.Annotations[infrastructurev1beta1.BootstrapTokenRegistrationIDAnnotation] = newRegistrationID
			}, "the bootstrap token abcdef is for registration ID "+newRegistrationID+", not "+registrationID),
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

	Context("When managing the per-host editor RoleBinding", func() {
		var (
			k8sClientUncached client.Client
			rbKey             types.NamespacedName
		)

		BeforeEach(func() {
			var err error
			k8sClientUncached, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
			Expect(err).NotTo(HaveOccurred())
			rbKey = types.NamespacedName{Namespace: hostNamespace, Name: "byohost-editor-" + hostName}
		})

		It("should create a RoleBinding in the host's namespace when approving a CSR and grant access only to that namespace", func() {
			// Install config/rbac/byohost_editor_role.yaml with the kustomize
			// namePrefix ("byoh-"), as config/default does.
			roleYAML, err := os.ReadFile(filepath.Join("..", "..", "config", "rbac", "byohost_editor_role.yaml"))
			Expect(err).NotTo(HaveOccurred())
			obj, _, err := scheme.Codecs.UniversalDeserializer().Decode(roleYAML, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			clusterRole, ok := obj.(*rbacv1.ClusterRole)
			Expect(ok).To(BeTrue())
			clusterRole.Name = "byoh-byohost-editor-role"
			if err = k8sClientUncached.Create(ctx, clusterRole); err != nil {
				Expect(apierrors.IsAlreadyExists(err)).To(BeTrue(), "%v", err)
			} else {
				DeferCleanup(func() {
					Expect(client.IgnoreNotFound(k8sClientUncached.Delete(ctx, clusterRole))).To(Succeed())
				})
			}

			otherNamespace := &corev1.Namespace{ObjectMeta: v1.ObjectMeta{Name: "other-ns-" + util.RandomString(6)}}
			Expect(k8sClientUncached.Create(ctx, otherNamespace)).To(Succeed())
			otherByoHost := &infrastructurev1beta1.ByoHost{ObjectMeta: v1.ObjectMeta{Name: "other-host", Namespace: otherNamespace.Name}}
			Expect(k8sClientUncached.Create(ctx, otherByoHost)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClientUncached.Delete(ctx, otherByoHost))).To(Succeed())
			})

			csr := reconcileCSR(hostCSR())
			Expect(csr.Status.Conditions).To(ConsistOf(approved))

			rb := &rbacv1.RoleBinding{}
			Expect(k8sClientUncached.Get(ctx, rbKey, rb)).To(Succeed())
			Expect(rb.RoleRef).To(Equal(rbacv1.RoleRef{
				APIGroup: rbacv1.GroupName,
				Kind:     "ClusterRole",
				Name:     "byoh-byohost-editor-role",
			}))
			Expect(rb.Subjects).To(ConsistOf(rbacv1.Subject{
				APIGroup: rbacv1.GroupName,
				Kind:     rbacv1.UserKind,
				Name:     hostUser,
			}))

			// Impersonate the host and verify it can access ByoHosts and Events
			// in its own namespace, but is forbidden in another namespace.
			hostCfg := rest.CopyConfig(cfg)
			hostCfg.Impersonate = rest.ImpersonationConfig{
				UserName: hostUser,
				Groups:   hostGroups,
			}
			hostClient, err := client.New(hostCfg, client.Options{Scheme: scheme.Scheme})
			Expect(err).NotTo(HaveOccurred())

			// ByoAdmission created the ByoHost during bootstrap CSR approval.
			// The host must not be allowed to create ByoHosts, even in its own
			// namespace, and can read and update status on its ByoHost.
			Expect(apierrors.IsForbidden(hostClient.Create(ctx, &infrastructurev1beta1.ByoHost{
				ObjectMeta: v1.ObjectMeta{Name: "another-host", Namespace: hostNamespace},
			}))).To(BeTrue())

			ownByoHost := &infrastructurev1beta1.ByoHost{}
			Expect(hostClient.Get(ctx, types.NamespacedName{Namespace: hostNamespace, Name: hostName}, ownByoHost)).To(Succeed())
			Expect(hostClient.List(ctx, &infrastructurev1beta1.ByoHostList{}, client.InNamespace(hostNamespace))).To(Succeed())
			ownByoHost.Status.HostInfo.Architecture = "amd64"
			Expect(hostClient.Status().Update(ctx, ownByoHost)).To(Succeed())

			ownEvent := &eventsv1.Event{
				ObjectMeta:          v1.ObjectMeta{Name: "host-event-" + util.RandomString(6), Namespace: hostNamespace},
				EventTime:           v1.MicroTime{Time: time.Now()},
				ReportingController: "byoh-host-agent",
				ReportingInstance:   hostName,
				Action:              "Register",
				Reason:              "HostRegistered",
				Type:                corev1.EventTypeNormal,
				Regarding:           corev1.ObjectReference{Kind: "ByoHost", Namespace: hostNamespace, Name: hostName},
			}
			Expect(hostClient.Create(ctx, ownEvent)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClientUncached.Delete(ctx, ownEvent))).To(Succeed())
			})

			// Access to another namespace must be forbidden.
			Expect(apierrors.IsForbidden(hostClient.Get(ctx, client.ObjectKeyFromObject(otherByoHost), &infrastructurev1beta1.ByoHost{}))).To(BeTrue())
			Expect(apierrors.IsForbidden(hostClient.List(ctx, &infrastructurev1beta1.ByoHostList{}, client.InNamespace(otherNamespace.Name)))).To(BeTrue())
			Expect(apierrors.IsForbidden(hostClient.Create(ctx, &infrastructurev1beta1.ByoHost{
				ObjectMeta: v1.ObjectMeta{Name: hostName, Namespace: otherNamespace.Name},
			}))).To(BeTrue())
			Expect(apierrors.IsForbidden(hostClient.Create(ctx, &eventsv1.Event{
				ObjectMeta:          v1.ObjectMeta{Name: "other-event-" + util.RandomString(6), Namespace: otherNamespace.Name},
				EventTime:           v1.MicroTime{Time: time.Now()},
				ReportingController: "byoh-host-agent",
				ReportingInstance:   hostName,
				Action:              "Register",
				Reason:              "HostRegistered",
				Type:                corev1.EventTypeNormal,
				Regarding:           corev1.ObjectReference{Kind: "ByoHost", Namespace: otherNamespace.Name, Name: "other-host"},
			}))).To(BeTrue())
		})

		It("should not create a RoleBinding or ByoHost when denying a CSR", func() {
			csr := reconcileCSR(hostCSR().WithRequester("system:bootstrap:ABC/../x", bootstrapGroups...))
			Expect(csr.Status.Conditions).To(HaveLen(1))
			Expect(csr.Status.Conditions[0].Type).To(Equal(certv1.CertificateDenied))

			Expect(apierrors.IsNotFound(k8sClientUncached.Get(ctx, rbKey, &rbacv1.RoleBinding{}))).To(BeTrue())
			Expect(apierrors.IsNotFound(k8sClientUncached.Get(ctx, types.NamespacedName{Namespace: hostNamespace, Name: hostName}, &infrastructurev1beta1.ByoHost{}))).To(BeTrue())
		})

		It("should keep an existing matching RoleBinding owned by the host's ByoHost without modifying it", func() {
			byoHost := &infrastructurev1beta1.ByoHost{
				ObjectMeta: v1.ObjectMeta{Name: hostName, Namespace: hostNamespace},
				Spec:       infrastructurev1beta1.ByoHostSpec{RegistrationID: registrationID},
			}
			Expect(k8sClientUncached.Create(ctx, byoHost)).To(Succeed())
			WaitForObjectsToBePopulatedInCache(byoHost)

			existing := &rbacv1.RoleBinding{
				ObjectMeta: v1.ObjectMeta{
					Name:      rbKey.Name,
					Namespace: rbKey.Namespace,
					OwnerReferences: []v1.OwnerReference{{
						APIVersion: infrastructurev1beta1.GroupVersion.String(),
						Kind:       "ByoHost",
						Name:       hostName,
						UID:        types.UID("byohost-uid"),
						Controller: ptr.To(true),
					}},
				},
				RoleRef: rbacv1.RoleRef{
					APIGroup: rbacv1.GroupName,
					Kind:     "ClusterRole",
					Name:     "byoh-byohost-editor-role",
				},
				Subjects: []rbacv1.Subject{{
					APIGroup: rbacv1.GroupName,
					Kind:     rbacv1.UserKind,
					Name:     hostUser,
				}},
			}
			Expect(k8sClientUncached.Create(ctx, existing)).To(Succeed())
			WaitForObjectsToBePopulatedInCache(existing)

			csr := reconcileCSR(builder.CertificateSigningRequest(renewalCSRName, hostUser, infrastructurev1beta1.HostsGroup, 2048).
				WithRequester(hostUser, hostGroups...))
			Expect(csr.Status.Conditions).To(ConsistOf(approved))

			updated := &rbacv1.RoleBinding{}
			Expect(k8sClientUncached.Get(ctx, rbKey, updated)).To(Succeed())
			Expect(updated.ResourceVersion).To(Equal(existing.ResourceVersion))
			Expect(updated.OwnerReferences).To(Equal(existing.OwnerReferences))
		})

		It("should update drifted subjects on an existing matching RoleBinding", func() {
			existing := &rbacv1.RoleBinding{
				ObjectMeta: v1.ObjectMeta{
					Name:      rbKey.Name,
					Namespace: rbKey.Namespace,
				},
				RoleRef: rbacv1.RoleRef{
					APIGroup: rbacv1.GroupName,
					Kind:     "ClusterRole",
					Name:     "byoh-byohost-editor-role",
				},
				Subjects: []rbacv1.Subject{{
					APIGroup: rbacv1.GroupName,
					Kind:     rbacv1.UserKind,
					Name:     "someone-else",
				}},
			}
			Expect(k8sClientUncached.Create(ctx, existing)).To(Succeed())
			WaitForObjectsToBePopulatedInCache(existing)

			csr := reconcileCSR(hostCSR())
			Expect(csr.Status.Conditions).To(ConsistOf(approved))

			updated := &rbacv1.RoleBinding{}
			Expect(k8sClientUncached.Get(ctx, rbKey, updated)).To(Succeed())
			Expect(updated.Subjects).To(ConsistOf(rbacv1.Subject{
				APIGroup: rbacv1.GroupName,
				Kind:     rbacv1.UserKind,
				Name:     hostUser,
			}))
		})

		It("should refuse to overwrite a RoleBinding controlled by another resource and not approve the CSR", func() {
			existing := &rbacv1.RoleBinding{
				ObjectMeta: v1.ObjectMeta{
					Name:      rbKey.Name,
					Namespace: rbKey.Namespace,
					OwnerReferences: []v1.OwnerReference{{
						APIVersion: infrastructurev1beta1.GroupVersion.String(),
						Kind:       "ByoMachine",
						Name:       "other-machine",
						UID:        types.UID("other-uid"),
						Controller: ptr.To(true),
					}},
				},
				RoleRef: rbacv1.RoleRef{
					APIGroup: rbacv1.GroupName,
					Kind:     "ClusterRole",
					Name:     "byoh-byohost-editor-role",
				},
				Subjects: []rbacv1.Subject{{
					APIGroup: rbacv1.GroupName,
					Kind:     rbacv1.UserKind,
					Name:     "other-user",
				}},
			}
			Expect(k8sClientUncached.Create(ctx, existing)).To(Succeed())
			WaitForObjectsToBePopulatedInCache(existing)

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
			Expect(err.Error()).To(ContainSubstring("is controlled by ByoMachine/other-machine"))

			updatedCSR, err := clientSetFake.CertificatesV1().CertificateSigningRequests().Get(ctx, csr.Name, v1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedCSR.Status.Conditions).To(BeEmpty())

			unchanged := &rbacv1.RoleBinding{}
			Expect(k8sClientUncached.Get(ctx, rbKey, unchanged)).To(Succeed())
			Expect(unchanged.Subjects).To(Equal(existing.Subjects))
		})

		It("should refuse to overwrite a RoleBinding with an unexpected roleRef and not approve the CSR", func() {
			existing := &rbacv1.RoleBinding{
				ObjectMeta: v1.ObjectMeta{
					Name:      rbKey.Name,
					Namespace: rbKey.Namespace,
				},
				RoleRef: rbacv1.RoleRef{
					APIGroup: rbacv1.GroupName,
					Kind:     "ClusterRole",
					Name:     "some-other-role",
				},
				Subjects: []rbacv1.Subject{{
					APIGroup: rbacv1.GroupName,
					Kind:     rbacv1.UserKind,
					Name:     hostUser,
				}},
			}
			Expect(k8sClientUncached.Create(ctx, existing)).To(Succeed())
			WaitForObjectsToBePopulatedInCache(existing)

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
			Expect(err.Error()).To(ContainSubstring("has unexpected roleRef"))

			updatedCSR, err := clientSetFake.CertificatesV1().CertificateSigningRequests().Get(ctx, csr.Name, v1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedCSR.Status.Conditions).To(BeEmpty())
		})

		It("should revoke old certificate access with 403 Forbidden after re-registration and after migration from legacy identity", func() {
			roleYAML, err := os.ReadFile(filepath.Join("..", "..", "config", "rbac", "byohost_editor_role.yaml"))
			Expect(err).NotTo(HaveOccurred())
			obj, _, err := scheme.Codecs.UniversalDeserializer().Decode(roleYAML, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			clusterRole, ok := obj.(*rbacv1.ClusterRole)
			Expect(ok).To(BeTrue())
			clusterRole.Name = "byoh-byohost-editor-role"
			if err = k8sClientUncached.Create(ctx, clusterRole); err != nil {
				Expect(apierrors.IsAlreadyExists(err)).To(BeTrue(), "%v", err)
			} else {
				DeferCleanup(func() {
					Expect(client.IgnoreNotFound(k8sClientUncached.Delete(ctx, clusterRole))).To(Succeed())
				})
			}

			impersonateHost := func(userName string) client.Client {
				c := rest.CopyConfig(cfg)
				c.Impersonate = rest.ImpersonationConfig{
					UserName: userName,
					Groups:   hostGroups,
				}
				cli, cliErr := client.New(c, client.Options{Scheme: scheme.Scheme})
				Expect(cliErr).NotTo(HaveOccurred())
				return cli
			}

			hostKey := types.NamespacedName{Namespace: hostNamespace, Name: hostName}

			// 1. Start with an unmigrated host and legacy RoleBinding.
			legacyHost := &infrastructurev1beta1.ByoHost{ObjectMeta: v1.ObjectMeta{Name: hostName, Namespace: hostNamespace}}
			Expect(k8sClientUncached.Create(ctx, legacyHost)).To(Succeed())
			legacyRB := &rbacv1.RoleBinding{
				ObjectMeta: v1.ObjectMeta{Name: rbKey.Name, Namespace: rbKey.Namespace},
				RoleRef: rbacv1.RoleRef{
					APIGroup: rbacv1.GroupName,
					Kind:     "ClusterRole",
					Name:     "byoh-byohost-editor-role",
				},
				Subjects: []rbacv1.Subject{{
					APIGroup: rbacv1.GroupName,
					Kind:     rbacv1.UserKind,
					Name:     legacyHostUser,
				}},
			}
			Expect(k8sClientUncached.Create(ctx, legacyRB)).To(Succeed())
			WaitForObjectsToBePopulatedInCache(legacyHost, legacyRB)

			legacyClient := impersonateHost(legacyHostUser)
			Expect(legacyClient.Get(ctx, hostKey, &infrastructurev1beta1.ByoHost{})).To(Succeed())

			// 2. Auto-migrate via renewal CSR to newRegistrationID; legacy username gets 403 Forbidden.
			migratedUser := infrastructurev1beta1.HostUsernameWithRegistrationID(hostNamespace, hostName, newRegistrationID)
			csr := reconcileCSR(builder.CertificateSigningRequest(renewalCSRName, migratedUser, infrastructurev1beta1.HostsGroup, 2048).
				WithRequester(legacyHostUser, hostGroups...).
				WithUsages(certv1.UsageDigitalSignature, certv1.UsageClientAuth))
			Expect(csr.Status.Conditions).To(ConsistOf(approved))

			migratedClient := impersonateHost(migratedUser)
			Expect(apierrors.IsForbidden(legacyClient.Get(ctx, hostKey, &infrastructurev1beta1.ByoHost{}))).To(BeTrue())
			Expect(migratedClient.Get(ctx, hostKey, &infrastructurev1beta1.ByoHost{})).To(Succeed())

			// 3. Re-register with a new bootstrap token (registrationID); previous migrated username gets 403 Forbidden.
			WaitForObjectToBeUpdatedInCache(legacyHost, func(object client.Object) bool {
				return object.(*infrastructurev1beta1.ByoHost).Spec.RegistrationID == newRegistrationID
			})
			reRegCSR := reconcileCSR(hostCSR())
			Expect(reRegCSR.Status.Conditions).To(ConsistOf(approved))

			reRegClient := impersonateHost(hostUser)
			Expect(apierrors.IsForbidden(migratedClient.Get(ctx, hostKey, &infrastructurev1beta1.ByoHost{}))).To(BeTrue())
			Expect(reRegClient.Get(ctx, hostKey, &infrastructurev1beta1.ByoHost{})).To(Succeed())
		})
	})

	Context("When enforcing the CSR creation ValidatingAdmissionPolicy", func() {
		var (
			k8sClientUncached client.Client
			hostClient        client.Client
			bootstrapClient   client.Client
		)

		loadRBACManifest := func(filename string) client.Object {
			data, err := os.ReadFile(filepath.Join("..", "..", "config", "rbac", filename))
			Expect(err).NotTo(HaveOccurred())
			obj, _, err := scheme.Codecs.UniversalDeserializer().Decode(data, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			clientObj, ok := obj.(client.Object)
			Expect(ok).To(BeTrue())
			return clientObj
		}

		newCSR := func(signerName string, usages []certv1.KeyUsage) *certv1.CertificateSigningRequest {
			csr, err := builder.CertificateSigningRequest(
				"test-csr-"+util.RandomString(6),
				hostUser,
				infrastructurev1beta1.HostsGroup,
				2048,
			).WithSignerName(signerName).WithUsages(usages...).Build()
			Expect(err).NotTo(HaveOccurred())
			return csr
		}

		BeforeEach(func() {
			var err error
			k8sClientUncached, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
			Expect(err).NotTo(HaveOccurred())

			manifests := []string{
				"byoh_csr_creator_clusterrole.yaml",
				"byoh_csr_creator_clusterrolebinding.yaml",
				"csr_creation_policy.yaml",
				"csr_creation_policy_binding.yaml",
			}
			for _, name := range manifests {
				obj := loadRBACManifest(name)
				Expect(k8sClientUncached.Create(ctx, obj)).To(Succeed())
				DeferCleanup(func() {
					Expect(client.IgnoreNotFound(k8sClientUncached.Delete(ctx, obj))).To(Succeed())
				})
			}

			hostCfg := rest.CopyConfig(cfg)
			hostCfg.Impersonate = rest.ImpersonationConfig{
				UserName: hostUser,
				Groups:   hostGroups,
			}
			hostClient, err = client.New(hostCfg, client.Options{Scheme: scheme.Scheme})
			Expect(err).NotTo(HaveOccurred())

			bootstrapCfg := rest.CopyConfig(cfg)
			bootstrapCfg.Impersonate = rest.ImpersonationConfig{
				UserName: bootstrapUser,
				Groups:   bootstrapGroups,
			}
			bootstrapClient, err = client.New(bootstrapCfg, client.Options{Scheme: scheme.Scheme})
			Expect(err).NotTo(HaveOccurred())

			// Wait until kube-apiserver activates the ValidatingAdmissionPolicyBinding.
			Eventually(func() string {
				probe := newCSR(certv1.KubeletServingSignerName, []certv1.KeyUsage{
					certv1.UsageDigitalSignature,
					certv1.UsageKeyEncipherment,
					certv1.UsageServerAuth,
				})
				err := hostClient.Create(ctx, probe, client.DryRunAll)
				if err == nil {
					return ""
				}
				return err.Error()
			}, 10*time.Second, 100*time.Millisecond).Should(ContainSubstring("kubernetes.io/kube-apiserver-client"))
		})

		It("should allow byoh:hosts and system:bootstrappers:byoh to create valid kube-apiserver-client CSRs", func() {
			for _, tc := range []struct {
				name   string
				cli    client.Client
				usages []certv1.KeyUsage
			}{
				{
					name:   "host with client auth",
					cli:    hostClient,
					usages: []certv1.KeyUsage{certv1.UsageClientAuth},
				},
				{
					name:   "host with digital signature, key encipherment and client auth",
					cli:    hostClient,
					usages: []certv1.KeyUsage{certv1.UsageDigitalSignature, certv1.UsageKeyEncipherment, certv1.UsageClientAuth},
				},
				{
					name:   "bootstrap token with client auth",
					cli:    bootstrapClient,
					usages: []certv1.KeyUsage{certv1.UsageClientAuth},
				},
			} {
				By(tc.name)
				csr := newCSR(certv1.KubeAPIServerClientSignerName, tc.usages)
				Expect(tc.cli.Create(ctx, csr)).To(Succeed())
				DeferCleanup(func() {
					Expect(client.IgnoreNotFound(k8sClientUncached.Delete(ctx, csr))).To(Succeed())
				})
			}

			By("host with positive expirationSeconds longer than 90 days (max enforced by ByoAdmission)")
			longCSR := newCSR(certv1.KubeAPIServerClientSignerName, []certv1.KeyUsage{certv1.UsageClientAuth})
			longCSR.Spec.ExpirationSeconds = ptr.To[int32](365 * 24 * 60 * 60)
			Expect(hostClient.Create(ctx, longCSR)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClientUncached.Delete(ctx, longCSR))).To(Succeed())
			})
		})

		It("should reject CSRs with disallowed signer, usages, or expirationSeconds from byoh:hosts and system:bootstrappers:byoh", func() {
			for _, tc := range []struct {
				name              string
				cli               client.Client
				signerName        string
				usages            []certv1.KeyUsage
				expirationSeconds *int32
				setExpiration     bool
				expectedMessage   string
			}{
				{
					name:            "host with kubelet-serving signer",
					cli:             hostClient,
					signerName:      certv1.KubeletServingSignerName,
					usages:          []certv1.KeyUsage{certv1.UsageDigitalSignature, certv1.UsageKeyEncipherment, certv1.UsageServerAuth},
					expectedMessage: "BYOH requesters may only create CSRs for signer kubernetes.io/kube-apiserver-client",
				},
				{
					name:            "bootstrap token with kubelet-serving signer",
					cli:             bootstrapClient,
					signerName:      certv1.KubeletServingSignerName,
					usages:          []certv1.KeyUsage{certv1.UsageDigitalSignature, certv1.UsageKeyEncipherment, certv1.UsageServerAuth},
					expectedMessage: "BYOH requesters may only create CSRs for signer kubernetes.io/kube-apiserver-client",
				},
				{
					name:            "host with server auth usage",
					cli:             hostClient,
					signerName:      certv1.KubeAPIServerClientSignerName,
					usages:          []certv1.KeyUsage{certv1.UsageClientAuth, certv1.UsageServerAuth},
					expectedMessage: "BYOH requesters may only create CSRs with client auth usages",
				},
				{
					name:            "bootstrap token with server auth usage",
					cli:             bootstrapClient,
					signerName:      certv1.KubeAPIServerClientSignerName,
					usages:          []certv1.KeyUsage{certv1.UsageServerAuth},
					expectedMessage: "BYOH requesters may only create CSRs with client auth usages",
				},
				{
					name:            "host without client auth usage",
					cli:             hostClient,
					signerName:      certv1.KubeAPIServerClientSignerName,
					usages:          []certv1.KeyUsage{certv1.UsageDigitalSignature},
					expectedMessage: "BYOH requesters may only create CSRs with client auth usages",
				},
				{
					name:              "host without expirationSeconds",
					cli:               hostClient,
					signerName:        certv1.KubeAPIServerClientSignerName,
					usages:            []certv1.KeyUsage{certv1.UsageClientAuth},
					expirationSeconds: nil,
					setExpiration:     true,
					expectedMessage:   "BYOH requesters may only create CSRs with a positive expirationSeconds",
				},
				{
					name:              "bootstrap token without expirationSeconds",
					cli:               bootstrapClient,
					signerName:        certv1.KubeAPIServerClientSignerName,
					usages:            []certv1.KeyUsage{certv1.UsageClientAuth},
					expirationSeconds: nil,
					setExpiration:     true,
					expectedMessage:   "BYOH requesters may only create CSRs with a positive expirationSeconds",
				},
			} {
				By(tc.name)
				csr := newCSR(tc.signerName, tc.usages)
				if tc.setExpiration {
					csr.Spec.ExpirationSeconds = tc.expirationSeconds
				}
				err := tc.cli.Create(ctx, csr)
				Expect(apierrors.IsForbidden(err)).To(BeTrue(), "expected Forbidden for %s, got %v", tc.name, err)
				Expect(err.Error()).To(ContainSubstring(tc.expectedMessage))
			}
		})

		It("should not affect CSRs created by an administrator outside BYOH groups", func() {
			csr := newCSR(certv1.KubeletServingSignerName, []certv1.KeyUsage{
				certv1.UsageDigitalSignature,
				certv1.UsageKeyEncipherment,
				certv1.UsageServerAuth,
			})
			Expect(k8sClientUncached.Create(ctx, csr)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClientUncached.Delete(ctx, csr))).To(Succeed())
			})
		})
	})
})
