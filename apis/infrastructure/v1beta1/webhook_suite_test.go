// Copyright 2021 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package v1beta1_test

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	byohv1beta1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"

	admissionv1beta1 "k8s.io/api/admission/v1beta1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/kubectl/pkg/scheme"

	//+kubebuilder:scaffold:imports

	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
)

// These tests use Ginkgo (BDD-style Go testing framework). Refer to
// http://onsi.github.io/ginkgo/ to learn more about Ginkgo.

var (
	cfg                  *rest.Config
	k8sClient            client.Client
	InvalidUserK8sClient client.Client
	ValidUserK8sClient   client.Client
	testEnv              *envtest.Environment
	ctx                  context.Context
	cancel               context.CancelFunc

	// Host3K8sClient is the client of the agent of host3 in the namespace
	// default, which a test lets use more verbs with RBAC than the agents, to
	// check the webhook alone.
	Host3K8sClient client.Client

	// RegisteredHost1K8sClient and RegisteredHost1RotatedK8sClient are clients
	// of host1 in the namespace default authenticating with registration IDs.
	RegisteredHost1K8sClient        client.Client
	RegisteredHost1RotatedK8sClient client.Client
)

func TestAPIs(t *testing.T) {
	RegisterFailHandler(Fail)

	RunSpecsWithDefaultAndCustomReporters(t,
		"Webhook Suite",
		[]Reporter{})
}

var _ = BeforeSuite(func() {
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))

	ctx, cancel = context.WithCancel(context.TODO())

	By("bootstrapping test environment")
	testEnv = &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: false,
		WebhookInstallOptions: envtest.WebhookInstallOptions{
			Paths: []string{filepath.Join("..", "..", "..", "config", "webhook")},
		},
	}

	var err error
	cfg, err = testEnv.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(cfg).NotTo(BeNil())

	err = byohv1beta1.AddToScheme(scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())

	err = admissionv1beta1.AddToScheme(scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())

	err = byohv1beta1.AddToScheme(scheme.Scheme)

	Expect(err).NotTo(HaveOccurred())

	//+kubebuilder:scaffold:scheme

	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	Expect(k8sClient).NotTo(BeNil())

	// Apply Custom RBAC
	// This is required as in the envtest there is no default API
	// to include RBAC. We are using a helper func parseK8sYaml to manually
	// achieve this.
	rbacDir := filepath.Join("..", "..", "..", "config", "rbac")
	files, err := os.ReadDir(rbacDir)
	Expect(err).ShouldNot(HaveOccurred())
	for _, f := range files {
		bytes, ferr := os.ReadFile(filepath.Join(rbacDir, f.Name()))
		if ferr != nil {
			fmt.Println(ferr)
			continue
		}
		obj := parseK8sYaml(bytes)
		if len(obj) < 1 {
			continue
		}
		err = k8sClient.Create(ctx, obj[0].(client.Object))
		if err != nil {
			continue
		}
	}
	// In production, ByoAdmission grants each host byoh-byohost-editor-role only
	// in its own namespace with a RoleBinding. Bind byohost-editor-role to
	// byoh:hosts cluster-wide in this test suite so cross-namespace and
	// invalid-user requests reach the ByoHost webhook and exercise its
	// defense-in-depth checks while still testing byohost-editor-role's verbs.
	Expect(k8sClient.Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "test-byohost-editor-clusterrole-binding"},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName,
			Kind:     "ClusterRole",
			Name:     "byohost-editor-role",
		},
		Subjects: []rbacv1.Subject{{
			APIGroup: rbacv1.GroupName,
			Kind:     rbacv1.GroupKind,
			Name:     byohv1beta1.HostsGroup,
		}},
	})).To(Succeed())
	// start webhook server using Manager
	webhookInstallOptions := &testEnv.WebhookInstallOptions
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme.Scheme,
		WebhookServer: webhook.NewServer(webhook.Options{
			Host:    webhookInstallOptions.LocalServingHost,
			Port:    webhookInstallOptions.LocalServingPort,
			CertDir: webhookInstallOptions.LocalServingCertDir,
		}),
		LeaderElection: false,
		Metrics:        metricsserver.Options{BindAddress: "0"},
	})
	Expect(err).NotTo(HaveOccurred())
	invalidUser, err := testEnv.ControlPlane.AddUser(envtest.User{
		Name:   "test-user",
		Groups: []string{"byoh:hosts"},
	}, nil)
	Expect(err).NotTo(HaveOccurred())

	InvalidUserK8sClient, err = client.New(invalidUser.Config(), client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	Expect(k8sClient).NotTo(BeNil())

	validUser, err := testEnv.ControlPlane.AddUser(envtest.User{
		Name:   "byoh:host:default:host1",
		Groups: []string{"byoh:hosts"},
	}, nil)
	Expect(err).NotTo(HaveOccurred())
	ValidUserK8sClient, err = client.New(validUser.Config(), client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	Expect(k8sClient).NotTo(BeNil())

	host3, err := testEnv.ControlPlane.AddUser(envtest.User{
		Name:   "byoh:host:default:host3",
		Groups: []string{"byoh:hosts"},
	}, nil)
	Expect(err).NotTo(HaveOccurred())
	Host3K8sClient, err = client.New(host3.Config(), client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())

	registeredHost1, err := testEnv.ControlPlane.AddUser(envtest.User{
		Name:   "byoh:host:default:host1:abcd1234",
		Groups: []string{"byoh:hosts"},
	}, nil)
	Expect(err).NotTo(HaveOccurred())
	RegisteredHost1K8sClient, err = client.New(registeredHost1.Config(), client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())

	registeredHost1Rotated, err := testEnv.ControlPlane.AddUser(envtest.User{
		Name:   "byoh:host:default:host1:efgh5678",
		Groups: []string{"byoh:hosts"},
	}, nil)
	Expect(err).NotTo(HaveOccurred())
	RegisteredHost1RotatedK8sClient, err = client.New(registeredHost1Rotated.Config(), client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())

	mgr.GetWebhookServer().Register("/validate-infrastructure-cluster-x-k8s-io-v1beta1-byohost", &webhook.Admission{Handler: byohv1beta1.NewByoHostValidator(scheme.Scheme)})

	err = (&byohv1beta1.BootstrapKubeconfig{}).SetupWebhookWithManager(mgr)
	Expect(err).NotTo(HaveOccurred())

	//+kubebuilder:scaffold:webhook

	go func() {
		err = mgr.Start(ctx)
		if err != nil {
			Expect(err).NotTo(HaveOccurred())
		}
	}()

	// wait for the webhook server to get ready
	dialer := &net.Dialer{Timeout: time.Second}
	addrPort := fmt.Sprintf("%s:%d", webhookInstallOptions.LocalServingHost, webhookInstallOptions.LocalServingPort)
	Eventually(func() error {
		conn, err := tls.DialWithDialer(dialer, "tcp", addrPort, &tls.Config{InsecureSkipVerify: true})
		if err != nil {
			return err
		}
		return conn.Close()
	}).Should(Succeed())

})

var _ = AfterSuite(func() {
	cancel()
	By("tearing down the test environment")
	err := testEnv.Stop()
	Expect(err).NotTo(HaveOccurred())
})

// ref: https://github.com/kubernetes/client-go/issues/193#issuecomment-363318588
func parseK8sYaml(fileR []byte) []runtime.Object {
	acceptedK8sTypes := regexp.MustCompile(`(Role|ClusterRole|RoleBinding|ClusterRoleBinding|ServiceAccount)`)
	fileAsString := string(fileR)
	sepYamlfiles := strings.Split(fileAsString, "---")
	retVal := make([]runtime.Object, 0, len(sepYamlfiles))
	for _, f := range sepYamlfiles {
		if f == "\n" || f == "" {
			// ignore empty cases
			continue
		}
		decode := scheme.Codecs.UniversalDeserializer().Decode
		obj, groupVersionKind, err := decode([]byte(f), nil, nil)
		if err != nil {
			fmt.Printf("Error while decoding YAML object")
			continue
		}
		if !acceptedK8sTypes.MatchString(groupVersionKind.Kind) {
			fmt.Printf("Skipping object with type: %s\n", groupVersionKind.Kind)
		} else {
			retVal = append(retVal, obj)
		}
	}
	return retVal
}
