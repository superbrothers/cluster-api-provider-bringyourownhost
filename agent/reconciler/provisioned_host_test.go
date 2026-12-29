// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package reconciler_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/agent/cloudinit/cloudinitfakes"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/agent/reconciler"
	infrastructurev1beta1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/test/builder"
	eventutils "github.com/superbrothers/cluster-api-provider-bringyourownhost/test/utils/events"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	clusterv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1"
	v1beta1conditions "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/conditions"
	v1beta1patch "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/patch"
	controllerruntime "sigs.k8s.io/controller-runtime"
)

func generateTestCA(commonName string) (pemBytes []byte, spkiHash string, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, "", err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject: pkix.Name{
			CommonName: commonName,
		},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, "", err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	hash := "sha256:" + hex.EncodeToString(sum[:])
	pemData := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: der,
	})
	return pemData, hash, nil
}

func writeKubeletConfWithCAData(path string, caPEM []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	content := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: kubernetes
  cluster:
    certificate-authority-data: %s
    server: https://192.168.1.10:6443
contexts:
- name: system:node:worker@kubernetes
  context:
    cluster: kubernetes
    user: system:node:worker
current-context: system:node:worker@kubernetes
users:
- name: system:node:worker
  user:
    client-certificate: /var/lib/kubelet/pki/kubelet-client-current.pem
    client-key: /var/lib/kubelet/pki/kubelet-client-current.pem
`, base64.StdEncoding.EncodeToString(caPEM))
	return os.WriteFile(path, []byte(content), 0o600)
}

func writeKubeletConfWithCAFile(path, caFilePath string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	content := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: kubernetes
  cluster:
    certificate-authority: %s
    server: https://192.168.1.10:6443
contexts:
- name: system:node:worker@kubernetes
  context:
    cluster: kubernetes
    user: system:node:worker
current-context: system:node:worker@kubernetes
`, caFilePath)
	return os.WriteFile(path, []byte(content), 0o600)
}

func writeDummyFile(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte("dummy"), 0o600)
}

func buildInitBootstrapScript(caPEM []byte, encodeBase64 bool) string {
	if encodeBase64 {
		return fmt.Sprintf(`#cloud-config
write_files:
- path: /etc/kubernetes/pki/ca.crt
  encoding: base64
  content: %s
runCmd:
- kubeadm init --config /run/kubeadm/kubeadm.yaml
`, base64.StdEncoding.EncodeToString(caPEM))
	}
	indented := "    " + strings.ReplaceAll(strings.TrimRight(string(caPEM), "\n"), "\n", "\n    ")
	return fmt.Sprintf(`#cloud-config
write_files:
- path: /etc/kubernetes/pki/ca.crt
  content: |
%s
runCmd:
- kubeadm init --config /run/kubeadm/kubeadm.yaml
`, indented)
}

func buildJoinBootstrapScript(caHash string) string {
	return fmt.Sprintf(`#cloud-config
write_files:
- path: /run/kubeadm/kubeadm-join-config.yaml
  content: |
    apiVersion: kubeadm.k8s.io/v1beta4
    kind: JoinConfiguration
    discovery:
      bootstrapToken:
        apiServerEndpoint: 192.168.1.10:6443
        caCertHashes:
        - %s
        token: abcdef.0123456789abcdef
    ---
    apiVersion: kubelet.config.k8s.io/v1beta1
    kind: KubeletConfiguration
runCmd:
- kubeadm join --config /run/kubeadm/kubeadm-join-config.yaml
`, caHash)
}

func TestProvisionedHostDetectorIsProvisioned(t *testing.T) {
	caPEM, _, err := generateTestCA("cluster-a-ca")
	if err != nil {
		t.Fatalf("failed to generate CA: %v", err)
	}

	cases := []struct {
		name  string
		setup func(d *reconciler.ProvisionedHostDetector) error
		want  bool
	}{
		{
			name:  "unprovisioned host returns false",
			setup: func(*reconciler.ProvisionedHostDetector) error { return nil },
			want:  false,
		},
		{
			name: "only kubelet.conf without kubelet-client-current.pem returns false",
			setup: func(d *reconciler.ProvisionedHostDetector) error {
				return writeKubeletConfWithCAData(d.KubeletConfPath, caPEM)
			},
			want: false,
		},
		{
			name: "kubelet.conf and kubelet-client-current.pem both exist returns true",
			setup: func(d *reconciler.ProvisionedHostDetector) error {
				if writeErr := writeKubeletConfWithCAData(d.KubeletConfPath, caPEM); writeErr != nil {
					return writeErr
				}
				return writeDummyFile(d.KubeletClientCertPath)
			},
			want: true,
		},
		{
			name: "kube-apiserver manifest marks host as provisioned",
			setup: func(d *reconciler.ProvisionedHostDetector) error {
				return writeDummyFile(d.ControlPlaneMarkerPaths[0])
			},
			want: true,
		},
		{
			name: "etcd manifest marks host as provisioned",
			setup: func(d *reconciler.ProvisionedHostDetector) error {
				return writeDummyFile(d.ControlPlaneMarkerPaths[1])
			},
			want: true,
		},
		{
			name: "etcd member dir marks host as provisioned",
			setup: func(d *reconciler.ProvisionedHostDetector) error {
				return os.MkdirAll(d.ControlPlaneMarkerPaths[2], 0o755)
			},
			want: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			detector := reconciler.NewProvisionedHostDetectorWithRoot(t.TempDir())
			if setupErr := tc.setup(detector); setupErr != nil {
				t.Fatalf("setup failed: %v", setupErr)
			}
			got, detErr := detector.IsProvisioned()
			if detErr != nil {
				t.Fatalf("unexpected error: %v", detErr)
			}
			if got != tc.want {
				t.Fatalf("IsProvisioned() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestProvisionedHostDetectorVerifyBootstrapCA(t *testing.T) {
	caPEM, caHash, err := generateTestCA("cluster-a-ca")
	if err != nil {
		t.Fatalf("failed to generate CA: %v", err)
	}
	_, otherCAHash, err := generateTestCA("cluster-b-ca")
	if err != nil {
		t.Fatalf("failed to generate second CA: %v", err)
	}

	t.Run("supports certificate-authority file path and uppercase hash", func(t *testing.T) {
		root := t.TempDir()
		detector := reconciler.NewProvisionedHostDetectorWithRoot(root)
		caFile := filepath.Join(root, "etc", "kubernetes", "pki", "ca.crt")
		if mkErr := os.MkdirAll(filepath.Dir(caFile), 0o755); mkErr != nil {
			t.Fatalf("failed to mkdir: %v", mkErr)
		}
		if writeErr := os.WriteFile(caFile, caPEM, 0o600); writeErr != nil {
			t.Fatalf("failed to write ca.crt: %v", writeErr)
		}
		if writeErr := writeKubeletConfWithCAFile(detector.KubeletConfPath, caFile); writeErr != nil {
			t.Fatalf("failed to write kubelet.conf: %v", writeErr)
		}

		joinScript := buildJoinBootstrapScript(strings.ToUpper(caHash))
		if verifyErr := detector.VerifyBootstrapCA(joinScript); verifyErr != nil {
			t.Fatalf("expected CA match, got error: %v", verifyErr)
		}

		mismatchScript := buildJoinBootstrapScript(otherCAHash)
		if verifyErr := detector.VerifyBootstrapCA(mismatchScript); verifyErr == nil {
			t.Fatalf("expected CA mismatch error, got nil")
		}
	})

	t.Run("supports base64-encoded init ca.crt", func(t *testing.T) {
		detector := reconciler.NewProvisionedHostDetectorWithRoot(t.TempDir())
		if writeErr := writeKubeletConfWithCAData(detector.KubeletConfPath, caPEM); writeErr != nil {
			t.Fatalf("failed to write kubelet.conf: %v", writeErr)
		}
		initScript := buildInitBootstrapScript(caPEM, true)
		if verifyErr := detector.VerifyBootstrapCA(initScript); verifyErr != nil {
			t.Fatalf("expected CA match for base64 init script, got error: %v", verifyErr)
		}
	})
}

var _ = Describe("Provisioned Host Adoption and Safety Guard", func() {
	var (
		ctx                 context.Context
		ns                  = "default"
		byoHost             *infrastructurev1beta1.ByoHost
		byoMachine          *infrastructurev1beta1.ByoMachine
		bootstrapSecret     *corev1.Secret
		installationSecret  *corev1.Secret
		byoHostLookupKey    types.NamespacedName
		recorder            *events.FakeRecorder
		detector            *reconciler.ProvisionedHostDetector
		localReconciler     *reconciler.HostReconciler
		localCmdRunner      *cloudinitfakes.FakeICmdRunner
		localFileWriter     *cloudinitfakes.FakeIFileWriter
		localTemplateParser *cloudinitfakes.FakeITemplateParser
		hostCAPEM           []byte
		hostCAHash          string
		otherCAPEM          []byte
		otherCAHash         string
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		hostCAPEM, hostCAHash, err = generateTestCA("workload-cluster-ca")
		Expect(err).NotTo(HaveOccurred())
		otherCAPEM, otherCAHash, err = generateTestCA("other-cluster-ca")
		Expect(err).NotTo(HaveOccurred())

		localCmdRunner = &cloudinitfakes.FakeICmdRunner{}
		localFileWriter = &cloudinitfakes.FakeIFileWriter{}
		localTemplateParser = &cloudinitfakes.FakeITemplateParser{}
		recorder = events.NewFakeRecorder(32)
		hostRootDir := GinkgoT().TempDir()
		detector = reconciler.NewProvisionedHostDetectorWithRoot(hostRootDir)

		localReconciler = &reconciler.HostReconciler{
			Client:                  k8sClient,
			CmdRunner:               localCmdRunner,
			FileWriter:              localFileWriter,
			TemplateParser:          localTemplateParser,
			Recorder:                recorder,
			SkipK8sInstallation:     false,
			UninstallScriptPath:     filepath.Join(GinkgoT().TempDir(), "uninstall.sh"),
			EtcdDataDir:             filepath.Join(hostRootDir, "var", "lib", "etcd"),
			ProvisionedHostDetector: detector,
		}

		byoHost = builder.ByoHost(ns, "adopt-test-host").Build()
		Expect(k8sClient.Create(ctx, byoHost)).To(Succeed())
		byoHostLookupKey = types.NamespacedName{Name: byoHost.Name, Namespace: ns}

		byoMachine = builder.ByoMachine(ns, "adopt-test-machine").Build()
		Expect(k8sClient.Create(ctx, byoMachine)).To(Succeed())

		installationSecret = builder.Secret(ns, "adopt-install-secret").
			WithKeyData("install", "echo install").
			WithKeyData("uninstall", "echo uninstall").
			Build()
		Expect(k8sClient.Create(ctx, installationSecret)).To(Succeed())
	})

	AfterEach(func() {
		if bootstrapSecret != nil {
			Expect(k8sClient.Delete(ctx, bootstrapSecret)).To(Succeed())
			bootstrapSecret = nil
		}
		Expect(k8sClient.Delete(ctx, installationSecret)).To(Succeed())
		Expect(k8sClient.Delete(ctx, byoMachine)).To(Succeed())
		Expect(k8sClient.Delete(ctx, byoHost)).To(Succeed())
	})

	attachWithBootstrap := func(script string) {
		bootstrapSecret = builder.Secret(ns, "adopt-bootstrap-secret").
			WithData(script).
			Build()
		Expect(k8sClient.Create(ctx, bootstrapSecret)).To(Succeed())

		ph, err := v1beta1patch.NewHelper(byoHost, k8sClient)
		Expect(err).NotTo(HaveOccurred())
		byoHost.Spec.ByoMachineRef = &infrastructurev1beta1.ByoMachineReference{
			Name: byoMachine.Name,
			UID:  byoMachine.UID,
		}
		byoHost.Spec.BootstrapSecret = &infrastructurev1beta1.SecretReference{
			Name: bootstrapSecret.Name,
		}
		byoHost.Spec.InstallationSecret = &infrastructurev1beta1.SecretReference{
			Name: installationSecret.Name,
		}
		Expect(ph.Patch(ctx, byoHost)).To(Succeed())
	}

	It("should adopt a provisioned host with matching init bootstrap secret CA without running any commands", func() {
		Expect(writeKubeletConfWithCAData(detector.KubeletConfPath, hostCAPEM)).To(Succeed())
		Expect(writeDummyFile(detector.KubeletClientCertPath)).To(Succeed())
		attachWithBootstrap(buildInitBootstrapScript(hostCAPEM, false))

		result, err := localReconciler.Reconcile(ctx, controllerruntime.Request{NamespacedName: byoHostLookupKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(controllerruntime.Result{}))

		Expect(localCmdRunner.RunCmdCallCount()).To(Equal(0))
		Expect(localFileWriter.WriteToFileCallCount()).To(Equal(0))

		updated := &infrastructurev1beta1.ByoHost{}
		Expect(k8sClient.Get(ctx, byoHostLookupKey, updated)).To(Succeed())
		Expect(*v1beta1conditions.Get(updated, infrastructurev1beta1.K8sComponentsInstallationSucceeded)).To(v1beta1conditions.MatchCondition(clusterv1beta1.Condition{
			Type:   infrastructurev1beta1.K8sComponentsInstallationSucceeded,
			Status: corev1.ConditionTrue,
		}))
		Expect(*v1beta1conditions.Get(updated, infrastructurev1beta1.K8sNodeBootstrapSucceeded)).To(v1beta1conditions.MatchCondition(clusterv1beta1.Condition{
			Type:   infrastructurev1beta1.K8sNodeBootstrapSucceeded,
			Status: corev1.ConditionTrue,
		}))

		evts := eventutils.CollectEvents(recorder.Events)
		Expect(evts).To(ConsistOf("Normal HostAdopted adopted already provisioned host"))

		// Second reconcile should be a no-op.
		result, err = localReconciler.Reconcile(ctx, controllerruntime.Request{NamespacedName: byoHostLookupKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(controllerruntime.Result{}))
		Expect(localCmdRunner.RunCmdCallCount()).To(Equal(0))
	})

	It("should adopt a provisioned host with matching join bootstrap secret CA hash without running any commands", func() {
		Expect(writeKubeletConfWithCAData(detector.KubeletConfPath, hostCAPEM)).To(Succeed())
		Expect(writeDummyFile(detector.KubeletClientCertPath)).To(Succeed())
		attachWithBootstrap(buildJoinBootstrapScript(hostCAHash))

		result, err := localReconciler.Reconcile(ctx, controllerruntime.Request{NamespacedName: byoHostLookupKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(controllerruntime.Result{}))

		Expect(localCmdRunner.RunCmdCallCount()).To(Equal(0))
		Expect(localFileWriter.WriteToFileCallCount()).To(Equal(0))

		updated := &infrastructurev1beta1.ByoHost{}
		Expect(k8sClient.Get(ctx, byoHostLookupKey, updated)).To(Succeed())
		Expect(*v1beta1conditions.Get(updated, infrastructurev1beta1.K8sComponentsInstallationSucceeded)).To(v1beta1conditions.MatchCondition(clusterv1beta1.Condition{
			Type:   infrastructurev1beta1.K8sComponentsInstallationSucceeded,
			Status: corev1.ConditionTrue,
		}))
		Expect(*v1beta1conditions.Get(updated, infrastructurev1beta1.K8sNodeBootstrapSucceeded)).To(v1beta1conditions.MatchCondition(clusterv1beta1.Condition{
			Type:   infrastructurev1beta1.K8sNodeBootstrapSucceeded,
			Status: corev1.ConditionTrue,
		}))
	})

	It("should refuse without running commands or reset when provisioned host CA does not match bootstrap secret", func() {
		Expect(writeKubeletConfWithCAData(detector.KubeletConfPath, hostCAPEM)).To(Succeed())
		Expect(writeDummyFile(detector.KubeletClientCertPath)).To(Succeed())
		attachWithBootstrap(buildJoinBootstrapScript(otherCAHash))

		result, err := localReconciler.Reconcile(ctx, controllerruntime.Request{NamespacedName: byoHostLookupKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(controllerruntime.Result{}))

		Expect(localCmdRunner.RunCmdCallCount()).To(Equal(0))
		Expect(localFileWriter.WriteToFileCallCount()).To(Equal(0))

		updated := &infrastructurev1beta1.ByoHost{}
		Expect(k8sClient.Get(ctx, byoHostLookupKey, updated)).To(Succeed())
		cond := v1beta1conditions.Get(updated, infrastructurev1beta1.K8sNodeBootstrapSucceeded)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(corev1.ConditionFalse))
		Expect(cond.Reason).To(Equal(infrastructurev1beta1.HostAlreadyProvisionedReason))
		Expect(cond.Severity).To(Equal(clusterv1beta1.ConditionSeverityError))
		Expect(cond.Message).To(ContainSubstring("does not match"))
		Expect(v1beta1conditions.Get(updated, infrastructurev1beta1.K8sComponentsInstallationSucceeded)).To(BeNil())

		evts := eventutils.CollectEvents(recorder.Events)
		Expect(evts).To(HaveLen(1))
		Expect(evts[0]).To(ContainSubstring("Warning HostAlreadyProvisioned"))
	})

	It("should refuse without running commands or reset when only control-plane marker (/var/lib/etcd/member) exists without kubelet.conf", func() {
		Expect(os.MkdirAll(detector.ControlPlaneMarkerPaths[2], 0o755)).To(Succeed())
		attachWithBootstrap(buildInitBootstrapScript(otherCAPEM, false))

		result, err := localReconciler.Reconcile(ctx, controllerruntime.Request{NamespacedName: byoHostLookupKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(controllerruntime.Result{}))

		Expect(localCmdRunner.RunCmdCallCount()).To(Equal(0))
		Expect(localFileWriter.WriteToFileCallCount()).To(Equal(0))

		updated := &infrastructurev1beta1.ByoHost{}
		Expect(k8sClient.Get(ctx, byoHostLookupKey, updated)).To(Succeed())
		cond := v1beta1conditions.Get(updated, infrastructurev1beta1.K8sNodeBootstrapSucceeded)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(corev1.ConditionFalse))
		Expect(cond.Reason).To(Equal(infrastructurev1beta1.HostAlreadyProvisionedReason))
		Expect(cond.Severity).To(Equal(clusterv1beta1.ConditionSeverityError))
		Expect(v1beta1conditions.Get(updated, infrastructurev1beta1.K8sComponentsInstallationSucceeded)).To(BeNil())
	})

	It("should refuse without running commands or reset when bootstrap secret has no CA hash", func() {
		Expect(writeKubeletConfWithCAData(detector.KubeletConfPath, hostCAPEM)).To(Succeed())
		Expect(writeDummyFile(detector.KubeletClientCertPath)).To(Succeed())
		attachWithBootstrap("write_files:\n- path: /tmp/foo\n  content: bar\nrunCmd:\n- echo hi\n")

		result, err := localReconciler.Reconcile(ctx, controllerruntime.Request{NamespacedName: byoHostLookupKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(controllerruntime.Result{}))

		Expect(localCmdRunner.RunCmdCallCount()).To(Equal(0))
		Expect(localFileWriter.WriteToFileCallCount()).To(Equal(0))

		updated := &infrastructurev1beta1.ByoHost{}
		Expect(k8sClient.Get(ctx, byoHostLookupKey, updated)).To(Succeed())
		cond := v1beta1conditions.Get(updated, infrastructurev1beta1.K8sNodeBootstrapSucceeded)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(corev1.ConditionFalse))
		Expect(cond.Reason).To(Equal(infrastructurev1beta1.HostAlreadyProvisionedReason))
		Expect(cond.Severity).To(Equal(clusterv1beta1.ConditionSeverityError))
	})

	It("should execute normal installation and bootstrap when the host is not provisioned", func() {
		attachWithBootstrap(buildJoinBootstrapScript(hostCAHash))

		result, err := localReconciler.Reconcile(ctx, controllerruntime.Request{NamespacedName: byoHostLookupKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(controllerruntime.Result{}))

		// 1 for install script + 1 for kubeadm join runCmd
		Expect(localCmdRunner.RunCmdCallCount()).To(Equal(2))
		Expect(localFileWriter.WriteToFileCallCount()).To(Equal(1))

		updated := &infrastructurev1beta1.ByoHost{}
		Expect(k8sClient.Get(ctx, byoHostLookupKey, updated)).To(Succeed())
		Expect(v1beta1conditions.IsTrue(updated, infrastructurev1beta1.K8sComponentsInstallationSucceeded)).To(BeTrue())
		Expect(v1beta1conditions.IsTrue(updated, infrastructurev1beta1.K8sNodeBootstrapSucceeded)).To(BeTrue())
	})
})
