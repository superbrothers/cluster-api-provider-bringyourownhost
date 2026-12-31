// Copyright 2021 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package registration_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/agent/registration"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/agent/version"
	infrastructurev1beta1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/test/builder"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

var _ = Describe("Host Registrar Tests", func() {
	var (
		hr               registration.HostRegistrar
		byoHost          *infrastructurev1beta1.ByoHost
		defaultNamespace = "default"
		ctx              = context.TODO()
	)

	BeforeEach(func() {
		hr = registration.HostRegistrar{K8sClient: k8sClient}
		byoHost = builder.ByoHost(defaultNamespace, "host").Build()
		Expect(k8sClient.Create(ctx, byoHost)).Should(Succeed())
	})

	AfterEach(func() {
		Expect(k8sClient.Delete(ctx, byoHost)).ToNot(HaveOccurred())
	})

	Context("When a ByoHost exists and registration is done", func() {
		It("Should register the existing byohost and update its status", func() {
			Expect(hr.Register(byoHost.Name, byoHost.Namespace)).To(Succeed())

			updated := &infrastructurev1beta1.ByoHost{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(byoHost), updated)).To(Succeed())
			Expect(updated.Status.AgentInfo).NotTo(BeNil())
			Expect(updated.Status.HostInfo.Architecture).To(Equal(runtime.GOARCH))
		})

		It("Should return NotFound when the byohost does not exist", func() {
			err := hr.Register("non-existent-host", defaultNamespace)
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "expected NotFound, got %v", err)
		})

		It("Should update the host details on the byohost successfully", func() {
			Expect(hr.UpdateHost(ctx, byoHost)).ToNot(HaveOccurred())
		})

		It("Should report the version of the agent in the agent info", func() {
			gitVersion := version.GitVersion
			DeferCleanup(func() { version.GitVersion = gitVersion })
			version.GitVersion = "v0.6.0-rc.0"

			Expect(hr.UpdateHost(ctx, byoHost)).To(Succeed())

			// Read it back, so that the CRD schema keeps the field.
			updated := &infrastructurev1beta1.ByoHost{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(byoHost), updated)).To(Succeed())
			Expect(updated.Status.AgentInfo).NotTo(BeNil())
			Expect(updated.Status.AgentInfo.Version).To(Equal("v0.6.0-rc.0"))
			Expect(updated.Status.HostInfo.Architecture).To(Equal(runtime.GOARCH))
			Expect(updated.Status.HostInfo.OSID).NotTo(BeEmpty())
		})

		It("Should report a version without a release tag for an agent built without a version", func() {
			gitVersion := version.GitVersion
			DeferCleanup(func() { version.GitVersion = gitVersion })
			version.GitVersion = ""

			Expect(hr.UpdateHost(ctx, byoHost)).To(Succeed())

			updated := &infrastructurev1beta1.ByoHost{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(byoHost), updated)).To(Succeed())
			Expect(updated.Status.AgentInfo).NotTo(BeNil())
			// The version comes from the commit in the build information of the
			// binary, which a test binary may not have.
			Expect(updated.Status.AgentInfo.Version).To(MatchRegexp(`^v0\.0\.0-([0-9a-f]{14}(-dirty)?|unknown)$`))
		})

		It("Should report registrationID and certificateNotAfter for an ID-suffixed certificate", func() {
			notAfter := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)
			hr.CertInfo = &registration.CertificateInfo{
				RegistrationID: "0123456789abcdef",
				NotAfter:       notAfter,
			}

			Expect(hr.Register(byoHost.Name, byoHost.Namespace)).To(Succeed())

			updated := &infrastructurev1beta1.ByoHost{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(byoHost), updated)).To(Succeed())
			Expect(updated.Status.AgentInfo).NotTo(BeNil())
			Expect(updated.Status.AgentInfo.RegistrationID).To(Equal("0123456789abcdef"))
			Expect(updated.Status.AgentInfo.CertificateNotAfter).NotTo(BeNil())
			Expect(updated.Status.AgentInfo.CertificateNotAfter.Time).To(BeTemporally("==", notAfter))
		})

		It("Should report empty registrationID and certificateNotAfter for a legacy certificate", func() {
			notAfter := time.Now().UTC().Add(12 * time.Hour).Truncate(time.Second)
			hr.CertInfo = &registration.CertificateInfo{
				RegistrationID: "",
				NotAfter:       notAfter,
			}

			Expect(hr.Register(byoHost.Name, byoHost.Namespace)).To(Succeed())

			updated := &infrastructurev1beta1.ByoHost{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(byoHost), updated)).To(Succeed())
			Expect(updated.Status.AgentInfo).NotTo(BeNil())
			Expect(updated.Status.AgentInfo.RegistrationID).To(BeEmpty())
			Expect(updated.Status.AgentInfo.CertificateNotAfter).NotTo(BeNil())
			Expect(updated.Status.AgentInfo.CertificateNotAfter.Time).To(BeTemporally("==", notAfter))
		})
	})

	Context("When inspecting ByoHost CRD printcolumns", func() {
		It("Should expose RegistrationID and CertNotAfter as wide columns", func() {
			data, err := os.ReadFile(filepath.Join("..", "..", "config", "crd", "bases", "infrastructure.cluster.x-k8s.io_byohosts.yaml"))
			Expect(err).NotTo(HaveOccurred())

			crd := &apiextensionsv1.CustomResourceDefinition{}
			Expect(yaml.Unmarshal(data, crd)).To(Succeed())
			Expect(crd.Spec.Versions).NotTo(BeEmpty())

			columns := map[string]apiextensionsv1.CustomResourceColumnDefinition{}
			for _, col := range crd.Spec.Versions[0].AdditionalPrinterColumns {
				columns[col.Name] = col
			}

			Expect(columns).To(HaveKey("RegistrationID"))
			Expect(columns["RegistrationID"].JSONPath).To(Equal(".spec.registrationID"))
			Expect(columns["RegistrationID"].Type).To(Equal("string"))
			Expect(columns["RegistrationID"].Priority).To(Equal(int32(1)))

			Expect(columns).To(HaveKey("CertNotAfter"))
			Expect(columns["CertNotAfter"].JSONPath).To(Equal(".status.agentInfo.certificateNotAfter"))
			Expect(columns["CertNotAfter"].Type).To(Equal("string"))
			Expect(columns["CertNotAfter"].Priority).To(Equal(int32(1)))
		})
	})

	Context("When the agent info has no version", func() {
		It("Should reject an empty version", func() {
			byoHost.Status.AgentInfo = &infrastructurev1beta1.AgentInfo{Version: ""}
			err := k8sClient.Status().Update(ctx, byoHost)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected an invalid error, got %v", err)
			Expect(err.Error()).To(ContainSubstring("status.agentInfo.version"))
		})

		It("Should reject the agent info without a version", func() {
			// The typed client always sends the version, so send the object
			// without it.
			patch := []byte(`{"status":{"agentInfo":{}}}`)
			err := k8sClient.Status().Patch(ctx, byoHost, client.RawPatch(types.MergePatchType, patch))
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected an invalid error, got %v", err)
			Expect(err.Error()).To(ContainSubstring("status.agentInfo.version"))
		})
	})
})
