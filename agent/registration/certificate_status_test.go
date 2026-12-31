// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package registration_test

import (
	"context"
	"crypto/tls"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/agent/registration"
	infrastructurev1beta1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/test/builder"
	restclient "k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("Certificate Status Reporting", func() {
	var (
		ctx             = context.TODO()
		namespace       = "default"
		hostName        = "cert-status-host"
		registrationID  = "0123456789abcdef"
		registrationID2 = "fedcba9876543210"
	)

	Context("CertificateInfo extraction", func() {
		It("should extract registrationID and NotAfter from a TLS certificate with an ID-suffixed CN", func() {
			notAfter := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Second)
			cn := infrastructurev1beta1.HostUsernameWithRegistrationID(namespace, hostName, registrationID)
			certPEM, keyPEM, err := builder.ClientCertificate(cn, []string{infrastructurev1beta1.HostsGroup}, time.Now().Add(-time.Hour), notAfter)
			Expect(err).NotTo(HaveOccurred())

			tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
			Expect(err).NotTo(HaveOccurred())

			// Also verify Leaf == nil fallback parsing.
			tlsCert.Leaf = nil
			info, err := registration.CertificateInfoFromTLS(&tlsCert, namespace, hostName)
			Expect(err).NotTo(HaveOccurred())
			Expect(info.RegistrationID).To(Equal(registrationID))
			Expect(info.NotAfter).To(BeTemporally("==", notAfter))
		})

		It("should extract empty registrationID and NotAfter from a legacy TLS certificate", func() {
			notAfter := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)
			cn := infrastructurev1beta1.HostUsername(namespace, hostName)
			certPEM, keyPEM, err := builder.ClientCertificate(cn, []string{infrastructurev1beta1.HostsGroup}, time.Now().Add(-time.Hour), notAfter)
			Expect(err).NotTo(HaveOccurred())

			tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
			Expect(err).NotTo(HaveOccurred())

			info, err := registration.CertificateInfoFromTLS(&tlsCert, namespace, hostName)
			Expect(err).NotTo(HaveOccurred())
			Expect(info.RegistrationID).To(BeEmpty())
			Expect(info.NotAfter).To(BeTemporally("==", notAfter))
		})

		It("should reject a TLS certificate for a different host", func() {
			cn := infrastructurev1beta1.HostUsernameWithRegistrationID(namespace, "other-host", registrationID)
			certPEM, keyPEM, err := builder.ClientCertificate(cn, []string{infrastructurev1beta1.HostsGroup}, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
			Expect(err).NotTo(HaveOccurred())

			tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
			Expect(err).NotTo(HaveOccurred())

			_, err = registration.CertificateInfoFromTLS(&tlsCert, namespace, hostName)
			Expect(err).To(HaveOccurred())
		})

		It("should extract CertificateInfo from REST config CertData and CertFile", func() {
			notAfter := time.Now().UTC().Add(72 * time.Hour).Truncate(time.Second)
			cn := infrastructurev1beta1.HostUsernameWithRegistrationID(namespace, hostName, registrationID)
			certPEM, _, err := builder.ClientCertificate(cn, []string{infrastructurev1beta1.HostsGroup}, time.Now().Add(-time.Hour), notAfter)
			Expect(err).NotTo(HaveOccurred())

			info, err := registration.CertificateInfoFromRESTConfig(&restclient.Config{
				TLSClientConfig: restclient.TLSClientConfig{CertData: certPEM},
			}, namespace, hostName)
			Expect(err).NotTo(HaveOccurred())
			Expect(info.RegistrationID).To(Equal(registrationID))
			Expect(info.NotAfter).To(BeTemporally("==", notAfter))

			tmpDir := GinkgoT().TempDir()
			certPath := filepath.Join(tmpDir, "client.crt")
			Expect(os.WriteFile(certPath, certPEM, 0600)).To(Succeed())

			info, err = registration.CertificateInfoFromRESTConfig(&restclient.Config{
				TLSClientConfig: restclient.TLSClientConfig{CertFile: certPath},
			}, namespace, hostName)
			Expect(err).NotTo(HaveOccurred())
			Expect(info.RegistrationID).To(Equal(registrationID))
			Expect(info.NotAfter).To(BeTemporally("==", notAfter))
		})
	})

	Context("Live renewal status updates via NotifyingCertificateStore", func() {
		var (
			byoHost *infrastructurev1beta1.ByoHost
			fileDir string
		)

		BeforeEach(func() {
			fileDir = GinkgoT().TempDir()
			registration.ConfigPath = filepath.Join(fileDir, "config")
			byoHost = builder.ByoHost(namespace, hostName).Build()
			Expect(k8sClient.Create(ctx, byoHost)).To(Succeed())
		})

		AfterEach(func() {
			registration.ConfigPath = ""
			Expect(k8sClient.Delete(ctx, byoHost)).To(Succeed())
		})

		It("should update ByoHost.status.agentInfo when a migrated and then renewed certificate is written to the store", func() {
			// Initial startup registration with a legacy certificate.
			legacyNotAfter := time.Now().UTC().Add(12 * time.Hour).Truncate(time.Second)
			hr := &registration.HostRegistrar{
				K8sClient: k8sClient,
				CertInfo: &registration.CertificateInfo{
					RegistrationID: "",
					NotAfter:       legacyNotAfter,
				},
			}
			Expect(hr.Register(byoHost.Name, byoHost.Namespace)).To(Succeed())

			updated := &infrastructurev1beta1.ByoHost{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(byoHost), updated)).To(Succeed())
			Expect(updated.Status.AgentInfo).NotTo(BeNil())
			Expect(updated.Status.AgentInfo.RegistrationID).To(BeEmpty())
			Expect(updated.Status.AgentInfo.CertificateNotAfter.Time).To(BeTemporally("==", legacyNotAfter))

			// Wire NotifyingCertificateStore + CertificateStatusReporter.
			store, err := registration.NewCertificateStore(logr.Discard())
			Expect(err).NotTo(HaveOccurred())

			reportCtx, cancel := context.WithCancel(ctx)
			DeferCleanup(cancel)

			reporter := registration.NewCertificateStatusReporter(byoHost.Namespace, byoHost.Name, func() (client.Client, func(), error) {
				return k8sClient, nil, nil
			}, logr.Discard())
			reporter.RetryInterval = 50 * time.Millisecond
			reporter.Start(reportCtx)

			notifyingStore := &registration.NotifyingCertificateStore{
				Store:    store,
				OnUpdate: reporter.Notify,
			}

			// Simulate migration renewal: store receives an ID-suffixed certificate.
			migratedNotAfter := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Second)
			migratedCN := infrastructurev1beta1.HostUsernameWithRegistrationID(byoHost.Namespace, byoHost.Name, registrationID)
			migratedCert, migratedKey, err := builder.ClientCertificate(migratedCN, []string{infrastructurev1beta1.HostsGroup}, time.Now().Add(-time.Hour), migratedNotAfter)
			Expect(err).NotTo(HaveOccurred())

			_, err = notifyingStore.Update(migratedCert, migratedKey)
			Expect(err).NotTo(HaveOccurred())

			Eventually(func(g Gomega) {
				current := &infrastructurev1beta1.ByoHost{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(byoHost), current)).To(Succeed())
				g.Expect(current.Status.AgentInfo).NotTo(BeNil())
				g.Expect(current.Status.AgentInfo.RegistrationID).To(Equal(registrationID))
				g.Expect(current.Status.AgentInfo.CertificateNotAfter).NotTo(BeNil())
				g.Expect(current.Status.AgentInfo.CertificateNotAfter.Time).To(BeTemporally("==", migratedNotAfter))
			}, 10*time.Second, 50*time.Millisecond).Should(Succeed())

			// Simulate a subsequent periodic renewal with a new NotAfter.
			renewedNotAfter := time.Now().UTC().Add(96 * time.Hour).Truncate(time.Second)
			renewedCN := infrastructurev1beta1.HostUsernameWithRegistrationID(byoHost.Namespace, byoHost.Name, registrationID2)
			renewedCert, renewedKey, err := builder.ClientCertificate(renewedCN, []string{infrastructurev1beta1.HostsGroup}, time.Now().Add(-time.Hour), renewedNotAfter)
			Expect(err).NotTo(HaveOccurred())

			_, err = notifyingStore.Update(renewedCert, renewedKey)
			Expect(err).NotTo(HaveOccurred())

			Eventually(func(g Gomega) {
				current := &infrastructurev1beta1.ByoHost{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(byoHost), current)).To(Succeed())
				g.Expect(current.Status.AgentInfo).NotTo(BeNil())
				g.Expect(current.Status.AgentInfo.RegistrationID).To(Equal(registrationID2))
				g.Expect(current.Status.AgentInfo.CertificateNotAfter).NotTo(BeNil())
				g.Expect(current.Status.AgentInfo.CertificateNotAfter.Time).To(BeTemporally("==", renewedNotAfter))
			}, 10*time.Second, 50*time.Millisecond).Should(Succeed())
		})

		It("should retry updating ByoHost.status.agentInfo after a transient client failure", func() {
			store, err := registration.NewCertificateStore(logr.Discard())
			Expect(err).NotTo(HaveOccurred())

			reportCtx, cancel := context.WithCancel(ctx)
			DeferCleanup(cancel)

			var attempts atomic.Int32
			reporter := registration.NewCertificateStatusReporter(byoHost.Namespace, byoHost.Name, func() (client.Client, func(), error) {
				if attempts.Add(1) == 1 {
					return nil, nil, errors.New("transient client error")
				}
				return k8sClient, nil, nil
			}, logr.Discard())
			reporter.RetryInterval = 20 * time.Millisecond
			reporter.Start(reportCtx)

			notifyingStore := &registration.NotifyingCertificateStore{
				Store:    store,
				OnUpdate: reporter.Notify,
			}

			notAfter := time.Now().UTC().Add(36 * time.Hour).Truncate(time.Second)
			cn := infrastructurev1beta1.HostUsernameWithRegistrationID(byoHost.Namespace, byoHost.Name, registrationID)
			certPEM, keyPEM, err := builder.ClientCertificate(cn, []string{infrastructurev1beta1.HostsGroup}, time.Now().Add(-time.Hour), notAfter)
			Expect(err).NotTo(HaveOccurred())

			_, err = notifyingStore.Update(certPEM, keyPEM)
			Expect(err).NotTo(HaveOccurred())

			Eventually(func(g Gomega) {
				current := &infrastructurev1beta1.ByoHost{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(byoHost), current)).To(Succeed())
				g.Expect(current.Status.AgentInfo).NotTo(BeNil())
				g.Expect(current.Status.AgentInfo.RegistrationID).To(Equal(registrationID))
				g.Expect(current.Status.AgentInfo.CertificateNotAfter).NotTo(BeNil())
				g.Expect(current.Status.AgentInfo.CertificateNotAfter.Time).To(BeTemporally("==", notAfter))
			}, 10*time.Second, 50*time.Millisecond).Should(Succeed())
			Expect(attempts.Load()).To(BeNumerically(">=", 2))
		})
	})
})
