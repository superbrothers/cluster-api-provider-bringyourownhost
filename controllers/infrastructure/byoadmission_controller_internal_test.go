// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	infrav1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/test/builder"
	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var _ = Describe("requestedByAgent", func() {
	csr := func(name, username string, groups ...string) *certv1.CertificateSigningRequest {
		return &certv1.CertificateSigningRequest{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       certv1.CertificateSigningRequestSpec{Username: username, Groups: groups},
		}
	}

	DescribeTable("should select the CSRs by the requester, not by the name",
		func(obj client.Object, expected bool) {
			Expect(requestedByAgent(obj)).To(Equal(expected))
		},
		Entry("a CSR of a bootstrap token of BYOH",
			csr("byoh-csr-default.host-x7k2p", "system:bootstrap:abcdef", "system:bootstrappers", infrav1.BootstrapTokenExtraGroups, "system:authenticated"), true),
		Entry("a CSR of a host, which renews its certificate",
			csr("csr-b9q4z", "byoh:host:default:host", infrav1.HostsGroup, "system:authenticated"), true),
		Entry("a CSR of another bootstrap token with the name of a host",
			csr("byoh-csr-default.host-x7k2p", "system:bootstrap:abcdef", "system:bootstrappers", "system:bootstrappers:kubeadm:default-node-token", "system:authenticated"), false),
		Entry("a CSR of an administrator with the name of a host",
			csr("byoh-csr-default.host-x7k2p", "kubernetes-admin", "kubeadm:cluster-admins", "system:authenticated"), false),
		Entry("an object that is not a CSR", &corev1.Secret{}, false),
	)
})

var _ = Describe("csrsForByoHost", func() {
	It("should return only the approved bootstrap CSRs of the ByoHost", func() {
		const (
			hostNamespace = "my-namespace"
			hostName      = "my-host"
			bootstrapUser = "system:bootstrap:abcdef"
		)
		bootstrapGroups := []string{"system:bootstrappers", infrav1.BootstrapTokenExtraGroups, "system:authenticated"}
		hostUser := infrav1.HostUsername(hostNamespace, hostName)
		approved := certv1.CertificateSigningRequestCondition{
			Type:   certv1.CertificateApproved,
			Status: corev1.ConditionTrue,
		}

		buildCSR := func(name, commonName, requester string, groups []string, conds ...certv1.CertificateSigningRequestCondition) *certv1.CertificateSigningRequest {
			csr, err := builder.CertificateSigningRequest(name, commonName, infrav1.HostsGroup, 2048).
				WithRequester(requester, groups...).
				Build()
			Expect(err).NotTo(HaveOccurred())
			csr.Status.Conditions = conds
			return csr
		}

		matching := buildCSR("byoh-csr-my-namespace.my-host-a1b2c", hostUser, bootstrapUser, bootstrapGroups, approved)
		pending := buildCSR("byoh-csr-my-namespace.my-host-d3e4f", hostUser, bootstrapUser, bootstrapGroups)
		renewal := buildCSR("csr-g5h6i", hostUser, hostUser, []string{infrav1.HostsGroup, "system:authenticated"}, approved)
		otherHost := buildCSR("byoh-csr-my-namespace.other-host-j7k8l", infrav1.HostUsername(hostNamespace, "other-host"), bootstrapUser, bootstrapGroups, approved)
		otherNS := buildCSR("byoh-csr-other-namespace.my-host-m9n0p", infrav1.HostUsername("other-namespace", hostName), bootstrapUser, bootstrapGroups, approved)
		invalidReq := &certv1.CertificateSigningRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "byoh-csr-invalid-q1r2s"},
			Spec: certv1.CertificateSigningRequestSpec{
				Username: bootstrapUser,
				Groups:   bootstrapGroups,
				Request:  []byte("not a pem"),
			},
			Status: certv1.CertificateSigningRequestStatus{
				Conditions: []certv1.CertificateSigningRequestCondition{approved},
			},
		}

		scheme := runtime.NewScheme()
		Expect(certv1.AddToScheme(scheme)).To(Succeed())
		fakeClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(matching, pending, renewal, otherHost, otherNS, invalidReq).
			Build()

		reconciler := &ByoAdmissionReconciler{Client: fakeClient}
		byoHost := &infrav1.ByoHost{
			ObjectMeta: metav1.ObjectMeta{Namespace: hostNamespace, Name: hostName},
		}
		Expect(reconciler.csrsForByoHost(context.Background(), byoHost)).To(ConsistOf(
			reconcile.Request{NamespacedName: types.NamespacedName{Name: matching.Name}},
		))
	})
})
