// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	infrav1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"
	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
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
