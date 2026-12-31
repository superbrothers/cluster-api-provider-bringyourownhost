// Copyright 2022 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package registration_test

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/agent/registration"
	infrastructurev1beta1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/test/builder"
	authenticationv1 "k8s.io/api/authentication/v1"
	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/transport"
	klog "k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
)

var _ = Describe("CSR Registration", func() {
	var (
		ctx                = context.TODO()
		hostName           = "test-host"
		namespace          = "test-namespace"
		registrationID     = "0123456789abcdef"
		newRegistrationID  = "fedcba9876543210"
		fileDir            string
		certExpiryDuration = int64((time.Hour * 24).Seconds())
	)
	It("should default ExpirationSeconds to 90 days", func() {
		Expect(registration.ExpirationSeconds).To(Equal(86400 * 90))
	})

	Context("When validating existing host certificate common names", func() {
		It("should accept both legacy and ID-suffixed CNs and reject invalid ones", func() {
			regID, err := registration.ParseHostCertificateCommonName(
				infrastructurev1beta1.HostUsername(namespace, hostName),
				namespace,
				hostName,
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(regID).To(BeEmpty())

			regID, err = registration.ParseHostCertificateCommonName(
				infrastructurev1beta1.HostUsernameWithRegistrationID(namespace, hostName, registrationID),
				namespace,
				hostName,
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(regID).To(Equal(registrationID))

			_, err = registration.ParseHostCertificateCommonName(
				infrastructurev1beta1.HostUsername("other-ns", hostName),
				namespace,
				hostName,
			)
			Expect(err).To(HaveOccurred())

			_, err = registration.ParseHostCertificateCommonName(
				infrastructurev1beta1.HostUsername(namespace, "other-host"),
				namespace,
				hostName,
			)
			Expect(err).To(HaveOccurred())

			_, err = registration.ParseHostCertificateCommonName(
				infrastructurev1beta1.HostUsername(namespace, hostName)+":BAD!",
				namespace,
				hostName,
			)
			Expect(err).To(HaveOccurred())
		})
	})

	Context("When bootstrap kubeconfig is provided", func() {
		testDatabootstrapValid := []byte(`
apiVersion: v1
kind: Config
clusters:
- cluster:
    certificate-authority-data: VGVzdA==
    server: https://cluster-a.com
  name: cluster-a
contexts:
- context:
    cluster: cluster-a
    extensions:
    - extension:
        registrationID: 0123456789abcdef
      name: byoh.infrastructure.cluster.x-k8s.io/registration
    namespace: ns-a
    user: user-a
  name: context-a
current-context: context-a
users:
- name: user-a
  user:
    token: mytoken-a
`)
		testDatabootstrapMissingRegID := []byte(`
apiVersion: v1
kind: Config
clusters:
- cluster:
    certificate-authority-data: VGVzdA==
    server: https://cluster-a.com
  name: cluster-a
contexts:
- context:
    cluster: cluster-a
    namespace: ns-a
    user: user-a
  name: context-a
current-context: context-a
users:
- name: user-a
  user:
    token: mytoken-a
`)
		testDatabootstrapInvalid := []byte(`
apiVersion: v1
kind: Config
clusters:
- cluster:
    certificate-authority: ca.crt
    server: https://cluster-a.com
  name: cluster-a
contexts:
- context:
    cluster: cluster-a
    namespace: ns-a
    user: user-a
  name: context-a
current-context: context-a
users:
- name: user-a
  user:
    token: mytoken-a
`)
		// csrOfHost returns the CSR that the agent created for the host.
		csrOfHost := func() (*certv1.CertificateSigningRequest, error) {
			csrList, err := k8sClientSet.CertificatesV1().CertificateSigningRequests().List(ctx, metav1.ListOptions{})
			if err != nil {
				return nil, err
			}
			for i := range csrList.Items {
				if strings.HasPrefix(csrList.Items[i].Name, infrastructurev1beta1.HostCSRGenerateName(namespace, hostName)) {
					return &csrList.Items[i], nil
				}
			}
			return nil, os.ErrNotExist
		}
		// issueCertificate simulates ByoAdmission and kube-controller-manager:
		// it approves the CSR of the host, and issues a certificate for it.
		issueCertificate := func() {
			defer GinkgoRecover()
			for {
				time.Sleep(time.Millisecond * 100)
				byohCSR, err := csrOfHost()
				if err != nil {
					continue
				}
				byohCSR.Status.Conditions = append(byohCSR.Status.Conditions, certv1.CertificateSigningRequestCondition{
					Type:    certv1.CertificateApproved,
					Reason:  "approved",
					Message: "approved",
					Status:  corev1.ConditionTrue,
				})
				byohCSR, err = k8sClientSet.CertificatesV1().CertificateSigningRequests().UpdateApproval(ctx, byohCSR.Name, byohCSR, metav1.UpdateOptions{})
				Expect(err).ShouldNot(HaveOccurred())
				byohCSR.Status.Certificate, err = builder.IssueCertificate(byohCSR.Spec.Request, time.Now(), time.Now().Add(time.Hour))
				Expect(err).ShouldNot(HaveOccurred())
				_, err = k8sClientSet.CertificatesV1().CertificateSigningRequests().UpdateStatus(ctx, byohCSR, metav1.UpdateOptions{})
				Expect(err).ShouldNot(HaveOccurred())
				return
			}
		}
		BeforeEach(func() {
			csrList, err := k8sClientSet.CertificatesV1().CertificateSigningRequests().List(ctx, metav1.ListOptions{})
			Expect(err).ShouldNot(HaveOccurred())
			for _, csr := range csrList.Items {
				err = k8sClientSet.CertificatesV1().CertificateSigningRequests().Delete(ctx, csr.Name, metav1.DeleteOptions{})
				Expect(err).ShouldNot(HaveOccurred())
			}
			fileDir, err = os.MkdirTemp("", "bootstrap")
			Expect(err).ShouldNot(HaveOccurred())
			registration.ConfigPath = filepath.Join(fileDir, "config")
		})

		AfterEach(func() {
			registration.ConfigPath = ""
			err := os.RemoveAll(fileDir)
			Expect(err).ToNot(HaveOccurred())
		})

		It("should return error if registration ID is invalid", func() {
			_, err := registration.NewByohCSR(cfg, logr.Discard(), certExpiryDuration, "")
			Expect(err).To(HaveOccurred())
			_, err = registration.NewByohCSR(cfg, logr.Discard(), certExpiryDuration, "INVALID!")
			Expect(err).To(HaveOccurred())
		})
		It("should return error if hostname is invalid", func() {
			CSRRegistrar, err := registration.NewByohCSR(cfg, logr.Discard(), certExpiryDuration, registrationID)
			Expect(err).ShouldNot(HaveOccurred())
			_, _, err = CSRRegistrar.RequestBYOHClientCert(namespace, "")
			Expect(err).To(MatchError("hostname is not valid"))
		})
		It("should return error if namespace is invalid", func() {
			CSRRegistrar, err := registration.NewByohCSR(cfg, logr.Discard(), certExpiryDuration, registrationID)
			Expect(err).ShouldNot(HaveOccurred())
			_, _, err = CSRRegistrar.RequestBYOHClientCert("", hostName)
			Expect(err).To(MatchError("namespace is not valid"))
		})
		It("should return client config and registration ID if bootstrap kubeconfig is valid", func() {
			fileboot, err := os.CreateTemp(fileDir, "bootstrapkubeconfig")
			Expect(err).ShouldNot(HaveOccurred())
			err = os.WriteFile(fileboot.Name(), testDatabootstrapValid, os.FileMode(0755))
			Expect(err).ShouldNot(HaveOccurred())
			restConfig, regID, err := registration.LoadBootstrapConfig(fileboot.Name())
			Expect(err).ShouldNot(HaveOccurred())
			Expect(restConfig).ToNot(BeNil())
			Expect(restConfig.Host).To(Equal("https://cluster-a.com"))
			Expect(regID).To(Equal(registrationID))
		})
		It("should fail closed if bootstrap kubeconfig is missing registration ID", func() {
			fileboot, err := os.CreateTemp(fileDir, "bootstrapkubeconfig")
			Expect(err).ShouldNot(HaveOccurred())
			err = os.WriteFile(fileboot.Name(), testDatabootstrapMissingRegID, os.FileMode(0755))
			Expect(err).ShouldNot(HaveOccurred())
			restConfig, regID, err := registration.LoadBootstrapConfig(fileboot.Name())
			Expect(err).Should(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("missing a valid registration ID"))
			Expect(restConfig).To(BeNil())
			Expect(regID).To(BeEmpty())
		})
		It("should return error if bootstrap kubeconfig is invalid", func() {
			fileboot, err := os.CreateTemp(fileDir, "bootstrapkubeconfig")
			Expect(err).ShouldNot(HaveOccurred())
			err = os.WriteFile(fileboot.Name(), testDatabootstrapInvalid, os.FileMode(0755))
			Expect(err).ShouldNot(HaveOccurred())
			restConfig, err := registration.LoadRESTClientConfig(fileboot.Name())
			Expect(err).Should(HaveOccurred())
			Expect(restConfig).To(BeNil())
		})
		It("should create csr with registration ID if bootstrap kubeconfig is valid", func() {
			CSRRegistrar, err := registration.NewByohCSR(cfg, logr.Discard(), certExpiryDuration, registrationID)
			Expect(err).ShouldNot(HaveOccurred())
			name, _, err := CSRRegistrar.RequestBYOHClientCert(namespace, hostName)
			Expect(err).NotTo(HaveOccurred())
			Expect(name).To(HavePrefix(infrastructurev1beta1.HostCSRGenerateName(namespace, hostName)))
			ByohCSR, err := k8sClientSet.CertificatesV1().CertificateSigningRequests().Get(ctx, name, metav1.GetOptions{})
			Expect(err).ShouldNot(HaveOccurred())
			// Validate k8s CSR resource
			Expect(ByohCSR.Spec.SignerName).Should(Equal(certv1.KubeAPIServerClientSignerName))
			Expect(ByohCSR.Spec.Usages).Should(Equal([]certv1.KeyUsage{certv1.UsageClientAuth}))
			Expect(*ByohCSR.Spec.ExpirationSeconds).Should(Equal(int32((time.Hour * 24).Seconds())))
			// Validate Certificate Request
			pemData, _ := pem.Decode(ByohCSR.Spec.Request)
			Expect(pemData).ToNot(Equal(nil))
			csr, err := x509.ParseCertificateRequest(pemData.Bytes)
			Expect(err).ToNot(HaveOccurred())
			Expect(csr.Subject.CommonName).To(Equal(infrastructurev1beta1.HostUsernameWithRegistrationID(namespace, hostName, registrationID)))
			Expect(csr.Subject.Organization[0]).To(Equal("byoh:hosts"))
		})
		It("should create a CSR of a new name with a new private key for each request", func() {
			CSRRegistrar, err := registration.NewByohCSR(cfg, logr.Discard(), certExpiryDuration, registrationID)
			Expect(err).ShouldNot(HaveOccurred())
			firstName, _, err := CSRRegistrar.RequestBYOHClientCert(namespace, hostName)
			Expect(err).NotTo(HaveOccurred())
			firstKey := CSRRegistrar.PrivateKey
			secondName, _, err := CSRRegistrar.RequestBYOHClientCert(namespace, hostName)
			Expect(err).NotTo(HaveOccurred())
			Expect(secondName).NotTo(Equal(firstName))
			Expect(CSRRegistrar.PrivateKey).NotTo(Equal(firstKey))
		})
		It("should timeout if the CSR is not approved", func() {
			registration.CSRApprovalTimeout = time.Second * 5
			CSRRegistrar, err := registration.NewByohCSR(cfg, klog.Background(), certExpiryDuration, registrationID)
			Expect(err).ShouldNot(HaveOccurred())
			err = CSRRegistrar.BootstrapKubeconfig(namespace, hostName)
			Expect(err).Should(HaveOccurred())
			Expect(err).To(MatchError("timed out waiting for the condition"))
		})
		It("should return error if not able to write kubeconfig", func() {
			go issueCertificate()
			registration.ConfigPath = "/non-existent-mount/config"
			CSRRegistrar, err := registration.NewByohCSR(cfg, klog.Background(), certExpiryDuration, registrationID)
			Expect(err).ShouldNot(HaveOccurred())
			err = CSRRegistrar.BootstrapKubeconfig(namespace, hostName)
			Expect(err).Should(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("mkdir /non-existent-mount: permission denied"))
		})
		It("should keep the certificate in the store and write the kubeconfig that refers to it if csr is approved", func() {
			go issueCertificate()
			CSRRegistrar, err := registration.NewByohCSR(cfg, klog.Background(), certExpiryDuration, registrationID)
			Expect(err).ShouldNot(HaveOccurred())
			err = CSRRegistrar.BootstrapKubeconfig(namespace, hostName)
			Expect(err).ShouldNot(HaveOccurred())
			Expect(registration.ConfigPath).To(BeARegularFile())

			store, err := registration.NewCertificateStore(logr.Discard())
			Expect(err).ShouldNot(HaveOccurred())
			Expect(store.CurrentPath()).To(Equal(filepath.Join(fileDir, "pki", "byoh-client-current.pem")))
			current, err := store.Current()
			Expect(err).ShouldNot(HaveOccurred())
			Expect(current.Leaf.Subject.CommonName).To(Equal(infrastructurev1beta1.HostUsernameWithRegistrationID(namespace, hostName, registrationID)))
			info, err := os.Stat(store.CurrentPath())
			Expect(err).ShouldNot(HaveOccurred())
			Expect(info.Mode().Perm()).To(Equal(os.FileMode(0600)))

			restConfig, err := registration.LoadRESTClientConfig(registration.ConfigPath)
			Expect(err).ShouldNot(HaveOccurred())
			Expect(restConfig.Host).To(Equal(cfg.Host))
			Expect(restConfig.CertFile).To(Equal(store.CurrentPath()))
			Expect(restConfig.KeyFile).To(Equal(store.CurrentPath()))
			Expect(restConfig.CertData).To(BeEmpty())
			Expect(registration.UsesCertificateStore(restConfig, store)).To(BeTrue())
		})
		It("should use the renewed certificate in the store without a restart", func() {
			go issueCertificate()
			CSRRegistrar, err := registration.NewByohCSR(cfg, klog.Background(), certExpiryDuration, registrationID)
			Expect(err).ShouldNot(HaveOccurred())
			Expect(CSRRegistrar.BootstrapKubeconfig(namespace, hostName)).To(Succeed())
			store, err := registration.NewCertificateStore(logr.Discard())
			Expect(err).ShouldNot(HaveOccurred())

			// The API server of the tests trusts only the certificates of
			// its users, so put them in the store as the renewal does.
			users := map[string]*envtest.AuthenticatedUser{}
			for _, name := range []string{"first-user", "second-user"} {
				users[name], err = testEnv.AddUser(envtest.User{Name: name}, cfg)
				Expect(err).ShouldNot(HaveOccurred())
			}
			_, err = store.Update(users["first-user"].Config().CertData, users["first-user"].Config().KeyData)
			Expect(err).ShouldNot(HaveOccurred())

			// client-go reloads the certificate files every 5 minutes, and
			// then closes the connections that use the old certificate.
			refreshDuration := transport.CertCallbackRefreshDuration
			transport.CertCallbackRefreshDuration = 100 * time.Millisecond
			DeferCleanup(func() { transport.CertCallbackRefreshDuration = refreshDuration })

			restConfig, err := registration.LoadRESTClientConfig(registration.ConfigPath)
			Expect(err).ShouldNot(HaveOccurred())
			hostClientSet, err := clientset.NewForConfig(restConfig)
			Expect(err).ShouldNot(HaveOccurred())
			username := func() (string, error) {
				review, reviewErr := hostClientSet.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
				if reviewErr != nil {
					return "", reviewErr
				}
				return review.Status.UserInfo.Username, nil
			}
			Expect(username()).To(Equal("first-user"))

			_, err = store.Update(users["second-user"].Config().CertData, users["second-user"].Config().KeyData)
			Expect(err).ShouldNot(HaveOccurred())
			Eventually(username, 10*time.Second, 100*time.Millisecond).Should(Equal("second-user"))
		})
	})
	Context("When the certificate of the host is due for renewal", func() {
		BeforeEach(func() {
			var err error
			fileDir, err = os.MkdirTemp("", "renewal")
			Expect(err).ShouldNot(HaveOccurred())
			registration.ConfigPath = filepath.Join(fileDir, "config")
		})

		AfterEach(func() {
			registration.ConfigPath = ""
			Expect(os.RemoveAll(fileDir)).To(Succeed())
		})

		// readRBAC reads the RBAC object of the provider in the file.
		readRBAC := func(obj any, name string) {
			data, err := os.ReadFile(filepath.Join("..", "..", "config", "rbac", name))
			Expect(err).ShouldNot(HaveOccurred())
			Expect(yaml.Unmarshal(data, obj)).To(Succeed())
		}

		It("should request a certificate of the host with the certificate of the host, and keep the issued one", func() {
			// The hosts create CSRs with the RBAC of the provider.
			clusterRole := &rbacv1.ClusterRole{}
			readRBAC(clusterRole, "byoh_csr_creator_clusterrole.yaml")
			_, err := k8sClientSet.RbacV1().ClusterRoles().Create(ctx, clusterRole, metav1.CreateOptions{})
			Expect(err).ShouldNot(HaveOccurred())
			DeferCleanup(func() {
				Expect(k8sClientSet.RbacV1().ClusterRoles().Delete(ctx, clusterRole.Name, metav1.DeleteOptions{})).To(Succeed())
			})
			clusterRoleBinding := &rbacv1.ClusterRoleBinding{}
			readRBAC(clusterRoleBinding, "byoh_csr_creator_clusterrolebinding.yaml")
			_, err = k8sClientSet.RbacV1().ClusterRoleBindings().Create(ctx, clusterRoleBinding, metav1.CreateOptions{})
			Expect(err).ShouldNot(HaveOccurred())
			DeferCleanup(func() {
				Expect(k8sClientSet.RbacV1().ClusterRoleBindings().Delete(ctx, clusterRoleBinding.Name, metav1.DeleteOptions{})).To(Succeed())
			})

			hostUser := infrastructurev1beta1.HostUsernameWithRegistrationID(namespace, hostName, registrationID)
			host, err := testEnv.AddUser(envtest.User{Name: hostUser, Groups: []string{infrastructurev1beta1.HostsGroup}}, cfg)
			Expect(err).ShouldNot(HaveOccurred())

			// A certificate of the host that has passed 90% of its validity.
			// The manager authenticates with the certificate of the host
			// from the API server of the tests instead, which it trusts.
			certPEM, keyPEM, err := builder.ClientCertificate(hostUser, []string{infrastructurev1beta1.HostsGroup}, time.Now().Add(-time.Hour), time.Now().Add(time.Minute))
			Expect(err).ShouldNot(HaveOccurred())
			store, err := registration.NewCertificateStore(logr.Discard())
			Expect(err).ShouldNot(HaveOccurred())
			_, err = store.Update(certPEM, keyPEM)
			Expect(err).ShouldNot(HaveOccurred())

			managerCtx, cancel := context.WithCancel(ctx)
			DeferCleanup(cancel)
			manager, err := registration.NewCertificateManager(managerCtx, host.Config(), store, namespace, hostName, registrationID, certExpiryDuration)
			Expect(err).ShouldNot(HaveOccurred())
			manager.Start()

			var renewal *certv1.CertificateSigningRequest
			Eventually(func() (*certv1.CertificateSigningRequest, error) {
				csrList, listErr := k8sClientSet.CertificatesV1().CertificateSigningRequests().List(ctx, metav1.ListOptions{})
				if listErr != nil {
					return nil, listErr
				}
				for i := range csrList.Items {
					if csrList.Items[i].Spec.Username == hostUser {
						renewal = &csrList.Items[i]
					}
				}
				return renewal, nil
			}, 10*time.Second).ShouldNot(BeNil())
			DeferCleanup(func() {
				Expect(k8sClientSet.CertificatesV1().CertificateSigningRequests().Delete(ctx, renewal.Name, metav1.DeleteOptions{})).To(Succeed())
			})
			Expect(renewal.Spec.Groups).To(ContainElement(infrastructurev1beta1.HostsGroup))
			Expect(renewal.Spec.SignerName).To(Equal(certv1.KubeAPIServerClientSignerName))
			Expect(renewal.Spec.Usages).To(Equal([]certv1.KeyUsage{certv1.UsageClientAuth}))
			Expect(*renewal.Spec.ExpirationSeconds).To(Equal(int32(certExpiryDuration)))
			pemData, _ := pem.Decode(renewal.Spec.Request)
			Expect(pemData).NotTo(BeNil())
			request, err := x509.ParseCertificateRequest(pemData.Bytes)
			Expect(err).ShouldNot(HaveOccurred())
			Expect(request.Subject.CommonName).To(Equal(hostUser))
			Expect(request.Subject.Organization).To(Equal([]string{infrastructurev1beta1.HostsGroup}))

			// Approve the CSR and issue the certificate, as ByoAdmission and
			// kube-controller-manager do.
			renewal.Status.Conditions = append(renewal.Status.Conditions, certv1.CertificateSigningRequestCondition{
				Type:   certv1.CertificateApproved,
				Reason: "approved",
				Status: corev1.ConditionTrue,
			})
			renewal, err = k8sClientSet.CertificatesV1().CertificateSigningRequests().UpdateApproval(ctx, renewal.Name, renewal, metav1.UpdateOptions{})
			Expect(err).ShouldNot(HaveOccurred())
			renewal.Status.Certificate, err = builder.IssueCertificate(renewal.Spec.Request, time.Now(), time.Now().Add(24*time.Hour))
			Expect(err).ShouldNot(HaveOccurred())
			_, err = k8sClientSet.CertificatesV1().CertificateSigningRequests().UpdateStatus(ctx, renewal, metav1.UpdateOptions{})
			Expect(err).ShouldNot(HaveOccurred())
			issued, _ := pem.Decode(renewal.Status.Certificate)
			Expect(issued).NotTo(BeNil())

			Eventually(func() ([]byte, error) {
				current, err := store.Current()
				if err != nil {
					return nil, err
				}
				return current.Leaf.Raw, nil
			}, 10*time.Second).Should(Equal(issued.Bytes))
			Expect(store.CurrentPath()).To(Equal(filepath.Join(fileDir, "pki", "byoh-client-current.pem")))
		})

		It("should immediately trigger a migration renewal CSR when the existing certificate has a legacy CN", func() {
			clusterRole := &rbacv1.ClusterRole{}
			readRBAC(clusterRole, "byoh_csr_creator_clusterrole.yaml")
			_, err := k8sClientSet.RbacV1().ClusterRoles().Create(ctx, clusterRole, metav1.CreateOptions{})
			Expect(err).ShouldNot(HaveOccurred())
			DeferCleanup(func() {
				Expect(k8sClientSet.RbacV1().ClusterRoles().Delete(ctx, clusterRole.Name, metav1.DeleteOptions{})).To(Succeed())
			})
			clusterRoleBinding := &rbacv1.ClusterRoleBinding{}
			readRBAC(clusterRoleBinding, "byoh_csr_creator_clusterrolebinding.yaml")
			_, err = k8sClientSet.RbacV1().ClusterRoleBindings().Create(ctx, clusterRoleBinding, metav1.CreateOptions{})
			Expect(err).ShouldNot(HaveOccurred())
			DeferCleanup(func() {
				Expect(k8sClientSet.RbacV1().ClusterRoleBindings().Delete(ctx, clusterRoleBinding.Name, metav1.DeleteOptions{})).To(Succeed())
			})

			legacyUser := infrastructurev1beta1.HostUsername(namespace, hostName)
			migratedUser := infrastructurev1beta1.HostUsernameWithRegistrationID(namespace, hostName, newRegistrationID)
			host, err := testEnv.AddUser(envtest.User{Name: legacyUser, Groups: []string{infrastructurev1beta1.HostsGroup}}, cfg)
			Expect(err).ShouldNot(HaveOccurred())

			// A legacy certificate with plenty of lifetime remaining (30 days),
			// far before the normal 70-90% renewal window.
			certPEM, keyPEM, err := builder.ClientCertificate(legacyUser, []string{infrastructurev1beta1.HostsGroup}, time.Now().Add(-time.Hour), time.Now().Add(30*24*time.Hour))
			Expect(err).ShouldNot(HaveOccurred())
			store, err := registration.NewCertificateStore(logr.Discard())
			Expect(err).ShouldNot(HaveOccurred())
			_, err = store.Update(certPEM, keyPEM)
			Expect(err).ShouldNot(HaveOccurred())

			managerCtx, cancel := context.WithCancel(ctx)
			DeferCleanup(cancel)
			manager, err := registration.NewCertificateManager(managerCtx, host.Config(), store, namespace, hostName, newRegistrationID, certExpiryDuration)
			Expect(err).ShouldNot(HaveOccurred())
			manager.Start()

			var migrationCSR *certv1.CertificateSigningRequest
			Eventually(func() (*certv1.CertificateSigningRequest, error) {
				csrList, listErr := k8sClientSet.CertificatesV1().CertificateSigningRequests().List(ctx, metav1.ListOptions{})
				if listErr != nil {
					return nil, listErr
				}
				for i := range csrList.Items {
					if csrList.Items[i].Spec.Username == legacyUser {
						migrationCSR = &csrList.Items[i]
					}
				}
				return migrationCSR, nil
			}, 10*time.Second).ShouldNot(BeNil())
			DeferCleanup(func() {
				Expect(k8sClientSet.CertificatesV1().CertificateSigningRequests().Delete(ctx, migrationCSR.Name, metav1.DeleteOptions{})).To(Succeed())
			})

			pemData, _ := pem.Decode(migrationCSR.Spec.Request)
			Expect(pemData).NotTo(BeNil())
			request, err := x509.ParseCertificateRequest(pemData.Bytes)
			Expect(err).ShouldNot(HaveOccurred())
			Expect(request.Subject.CommonName).To(Equal(migratedUser))

			migrationCSR.Status.Conditions = append(migrationCSR.Status.Conditions, certv1.CertificateSigningRequestCondition{
				Type:   certv1.CertificateApproved,
				Reason: "approved",
				Status: corev1.ConditionTrue,
			})
			migrationCSR, err = k8sClientSet.CertificatesV1().CertificateSigningRequests().UpdateApproval(ctx, migrationCSR.Name, migrationCSR, metav1.UpdateOptions{})
			Expect(err).ShouldNot(HaveOccurred())
			migrationCSR.Status.Certificate, err = builder.IssueCertificate(migrationCSR.Spec.Request, time.Now(), time.Now().Add(24*time.Hour))
			Expect(err).ShouldNot(HaveOccurred())
			_, err = k8sClientSet.CertificatesV1().CertificateSigningRequests().UpdateStatus(ctx, migrationCSR, metav1.UpdateOptions{})
			Expect(err).ShouldNot(HaveOccurred())

			Eventually(func() (string, error) {
				current, curErr := store.Current()
				if curErr != nil {
					return "", curErr
				}
				return current.Leaf.Subject.CommonName, nil
			}, 10*time.Second).Should(Equal(migratedUser))
		})
	})
	Context("When GetBYOHConfigPath is called", func() {
		homePath := os.Getenv("HOME")
		BeforeEach(func() {
			registration.ConfigPath = ""
		})
		AfterEach(func() {
			os.Setenv("HOME", homePath)
		})
		It("should return ConfigPath if set", func() {
			registration.ConfigPath = "/tmp/config"
			actualPath := registration.GetBYOHConfigPath()
			Expect(actualPath).To(Equal(registration.ConfigPath))
		})
		It("should return default path if homedir is not set", func() {
			os.Setenv("HOME", "")
			actualPath := registration.GetBYOHConfigPath()
			Expect(actualPath).To(Equal(".byoh/config"))
		})
		It("should return path under user home dir if ConfigPath is not set", func() {
			homeDir, err := os.UserHomeDir()
			Expect(err).ShouldNot(HaveOccurred())
			expectedPath := filepath.Join(homeDir, registration.DefaultConfigPath)
			actualPath := registration.GetBYOHConfigPath()
			Expect(actualPath).To(Equal(expectedPath))
		})
	})
})
