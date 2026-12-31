// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package controllers_test

import (
	"bufio"
	"bytes"
	"context"
	b64 "encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/controllers/clustercache"
	"sigs.k8s.io/cluster-api/controllers/remote"
	"sigs.k8s.io/cluster-api/util"
	v1beta1patch "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/patch"
	"sigs.k8s.io/cluster-api/util/secret"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"
)

const (
	tenantANamespace       = "tenant-a"
	tenantBNamespace       = "tenant-b"
	multitenancyKeyBits    = 2048
	randomSuffixLen        = 6
	recorderBufSize        = 32
	kubeconfigTestFilePerm = 0o600
	kubeconfigWaitTimeout  = 10 * time.Second
	kubeconfigPollInterval = 100 * time.Millisecond
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func buildWorkloadKubeconfig(serverURL, clusterFields, userFields string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: workload
  cluster:
    server: %s
%s
contexts:
- name: workload
  context:
    cluster: workload
    user: workload
current-context: workload
users:
- name: workload
  user:
%s
`, serverURL, clusterFields, userFields)
}

func setupTestClusterCache(
	testCtx context.Context,
	clusterPrefix string,
	logBuf *syncBuffer,
) clustercache.ClusterCache {

	GinkgoHelper()

	mgrCtx, mgrCancel := context.WithCancel(testCtx)
	logger := zap.New(zap.WriteTo(io.MultiWriter(GinkgoWriter, logBuf)), zap.UseDevMode(true))

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:  scheme.Scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
		Logger:  logger,
	})
	Expect(err).NotTo(HaveOccurred())

	cc, err := clustercache.SetupWithManager(mgrCtx, mgr, clustercache.Options{
		SecretClient: mgr.GetClient(),
		Cache:        clustercache.CacheOptions{},
		Client: clustercache.ClientOptions{
			UserAgent: remote.DefaultClusterAPIUserAgent("byoh-controller-manager"),
			Cache: clustercache.ClientCacheOptions{
				DisableFor: []client.Object{
					&corev1.ConfigMap{},
					&corev1.Secret{},
				},
			},
		},
		ClusterFilter: func(cluster *clusterv1.Cluster) bool {
			return cluster.Namespace == tenantANamespace && strings.HasPrefix(cluster.Name, clusterPrefix)
		},
	}, controller.Options{SkipNameValidation: ptr.To(true)})
	Expect(err).NotTo(HaveOccurred())

	mgrDone := make(chan struct{})
	go func() {
		defer GinkgoRecover()
		defer close(mgrDone)
		Expect(mgr.Start(mgrCtx)).To(Succeed())
	}()
	DeferCleanup(func() {
		mgrCancel()
		<-mgrDone
	})

	Expect(mgr.GetCache().WaitForCacheSync(mgrCtx)).To(BeTrue())
	return cc
}

var byoHostGVR = schema.GroupVersionResource{
	Group:    infrastructurev1beta1.GroupVersion.Group,
	Version:  infrastructurev1beta1.GroupVersion.Version,
	Resource: "byohosts",
}

func decodeRBACManifest(relPath string) []runtime.Object {
	GinkgoHelper()

	data, err := os.ReadFile(filepath.Join("..", "..", "config", "rbac", relPath))
	Expect(err).NotTo(HaveOccurred())

	reader := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
	var objs []runtime.Object
	for {
		doc, readErr := reader.Read()
		if errors.Is(readErr, io.EOF) {
			break
		}
		Expect(readErr).NotTo(HaveOccurred())
		if len(bytes.TrimSpace(doc)) == 0 {
			continue
		}
		obj, _, decodeErr := scheme.Codecs.UniversalDeserializer().Decode(doc, nil, nil)
		Expect(decodeErr).NotTo(HaveOccurred(), "failed to decode %s", relPath)
		objs = append(objs, obj)
	}
	return objs
}

func ensureNamespace(ctx context.Context, c client.Client, name string) {
	GinkgoHelper()

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := c.Create(ctx, ns); err != nil {
		Expect(apierrors.IsAlreadyExists(err)).To(BeTrue(), "%v", err)
	}
}

func createOrSkipClusterRBAC(ctx context.Context, c client.Client, obj client.Object) {
	GinkgoHelper()

	if err := c.Create(ctx, obj); err != nil {
		Expect(apierrors.IsAlreadyExists(err)).To(BeTrue(), "%v", err)
		return
	}
	DeferCleanup(func() {
		Expect(client.IgnoreNotFound(c.Delete(ctx, obj))).To(Succeed())
	})
}

func applyHostRBACManifests(ctx context.Context, c client.Client) {
	GinkgoHelper()

	for _, obj := range decodeRBACManifest("byohost_editor_role.yaml") {
		cr, ok := obj.(*rbacv1.ClusterRole)
		Expect(ok).To(BeTrue())
		// config/default applies the kustomize namePrefix "byoh-".
		cr.Name = "byoh-" + cr.Name
		createOrSkipClusterRBAC(ctx, c, cr)
	}
	for _, obj := range decodeRBACManifest("byoh_csr_creator_clusterrole.yaml") {
		cr, ok := obj.(*rbacv1.ClusterRole)
		Expect(ok).To(BeTrue())
		createOrSkipClusterRBAC(ctx, c, cr)
	}
	for _, obj := range decodeRBACManifest("byoh_csr_creator_clusterrolebinding.yaml") {
		crb, ok := obj.(*rbacv1.ClusterRoleBinding)
		Expect(ok).To(BeTrue())
		createOrSkipClusterRBAC(ctx, c, crb)
	}
}

func extractBootstrapTokenID(kubeconfigData string) string {
	GinkgoHelper()

	cfgData, err := clientcmd.Load([]byte(kubeconfigData))
	Expect(err).NotTo(HaveOccurred())
	tokenID, _, found := strings.Cut(cfgData.AuthInfos[infrastructurev1beta1.DefaultAuth].Token, ".")
	Expect(found).To(BeTrue())
	return tokenID
}

func newHostEvent(namespace, hostName string) *eventsv1.Event {
	return &eventsv1.Event{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "host-event-" + util.RandomString(randomSuffixLen),
			Namespace: namespace,
		},
		EventTime:           metav1.MicroTime{Time: time.Now()},
		ReportingController: "byoh-host-agent",
		ReportingInstance:   hostName,
		Action:              "Register",
		Reason:              "HostRegistered",
		Type:                corev1.EventTypeNormal,
		Regarding:           corev1.ObjectReference{Kind: "ByoHost", Namespace: namespace, Name: hostName},
	}
}

func registerHostViaByoAdmission(testCtx context.Context, k8sClient client.Client, namespace, hostName string) string {
	GinkgoHelper()

	const (
		tokenID         = "mt0001"
		tokenSecretName = "bootstrap-token-" + tokenID
		bootstrapUser   = "system:bootstrap:" + tokenID
		registrationID  = "0123456789abcdef"
	)
	hostUser := infrastructurev1beta1.HostUsernameWithRegistrationID(namespace, hostName, registrationID)
	csrName := "byoh-csr-" + namespace + "." + hostName + "-" + util.RandomString(randomSuffixLen)
	bootstrapGroups := []string{"system:bootstrappers", infrastructurev1beta1.BootstrapTokenExtraGroups, "system:authenticated"}

	token := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      tokenSecretName,
			Namespace: metav1.NamespaceSystem,
			Annotations: map[string]string{
				infrastructurev1beta1.BootstrapTokenHostNamespaceAnnotation:  namespace,
				infrastructurev1beta1.BootstrapTokenHostNameAnnotation:       hostName,
				infrastructurev1beta1.BootstrapTokenRegistrationIDAnnotation: registrationID,
			},
		},
		Type: "bootstrap.kubernetes.io/token",
		Data: map[string][]byte{
			"token-id":     []byte(tokenID),
			"token-secret": []byte("0123456789abcdef"),
		},
	}
	_, err := clientSetFake.CoreV1().Secrets(metav1.NamespaceSystem).Create(testCtx, token, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() {
		Expect(client.IgnoreNotFound(clientSetFake.CoreV1().Secrets(metav1.NamespaceSystem).Delete(testCtx, tokenSecretName, metav1.DeleteOptions{}))).To(Succeed())
	})

	csr, err := builder.CertificateSigningRequest(csrName, hostUser, infrastructurev1beta1.HostsGroup, multitenancyKeyBits).
		WithRequester(bootstrapUser, bootstrapGroups...).
		Build()
	Expect(err).NotTo(HaveOccurred())
	csr.UID = types.UID("csr-uid-" + util.RandomString(randomSuffixLen))
	_, err = clientSetFake.CertificatesV1().CertificateSigningRequests().Create(testCtx, csr, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() {
		Expect(client.IgnoreNotFound(clientSetFake.CertificatesV1().CertificateSigningRequests().Delete(testCtx, csr.Name, metav1.DeleteOptions{}))).To(Succeed())
	})

	_, err = byoAdmissionReconciler.Reconcile(testCtx, reconcile.Request{NamespacedName: types.NamespacedName{Name: csr.Name}})
	Expect(err).NotTo(HaveOccurred())

	rbKey := types.NamespacedName{Namespace: namespace, Name: "byohost-editor-" + hostName}
	DeferCleanup(func() {
		Expect(client.IgnoreNotFound(k8sClient.Delete(testCtx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: rbKey.Name, Namespace: rbKey.Namespace},
		}))).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(byoAdmissionReconciler.Client.Get(testCtx, rbKey, &rbacv1.RoleBinding{}))
		}).Should(BeTrue())
	})

	updatedCSR, err := clientSetFake.CertificatesV1().CertificateSigningRequests().Get(testCtx, csr.Name, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	Expect(updatedCSR.Status.Conditions).To(ContainElement(HaveField("Type", certv1.CertificateApproved)))
	return hostUser
}

func assertCrossTenantHostAccessForbidden(
	testCtx context.Context,
	hostClient client.WithWatch,
	hostDynamic dynamic.Interface,
	tenantBHost *infrastructurev1beta1.ByoHost,
	tenantBSecretKey types.NamespacedName,
) {

	GinkgoHelper()

	tenantBHostKey := client.ObjectKeyFromObject(tenantBHost)

	// ByoHost: get, list, watch, update, patch.
	Expect(apierrors.IsForbidden(hostClient.Get(testCtx, tenantBHostKey, &infrastructurev1beta1.ByoHost{}))).To(BeTrue())
	Expect(apierrors.IsForbidden(hostClient.List(testCtx, &infrastructurev1beta1.ByoHostList{}, client.InNamespace(tenantBNamespace)))).To(BeTrue())
	hostWatch, err := hostClient.Watch(testCtx, &infrastructurev1beta1.ByoHostList{}, client.InNamespace(tenantBNamespace))
	if hostWatch != nil {
		hostWatch.Stop()
	}
	Expect(apierrors.IsForbidden(err)).To(BeTrue())

	hostForUpdate := tenantBHost.DeepCopy()
	hostForUpdate.Labels = map[string]string{"tampered": "true"}
	Expect(apierrors.IsForbidden(hostClient.Update(testCtx, hostForUpdate))).To(BeTrue())

	hostForPatch := tenantBHost.DeepCopy()
	hostForPatch.Labels = map[string]string{"tampered": "true"}
	Expect(apierrors.IsForbidden(hostClient.Patch(testCtx, hostForPatch, client.MergeFrom(tenantBHost)))).To(BeTrue())

	// ByoHost/status: get, update, patch.
	_, err = hostDynamic.Resource(byoHostGVR).Namespace(tenantBNamespace).Get(testCtx, tenantBHost.Name, metav1.GetOptions{}, "status")
	Expect(apierrors.IsForbidden(err)).To(BeTrue())

	hostStatusUpdate := tenantBHost.DeepCopy()
	hostStatusUpdate.Status.HostInfo.Architecture = "amd64"
	Expect(apierrors.IsForbidden(hostClient.Status().Update(testCtx, hostStatusUpdate))).To(BeTrue())

	hostStatusPatch := tenantBHost.DeepCopy()
	hostStatusPatch.Status.HostInfo.Architecture = "amd64"
	Expect(apierrors.IsForbidden(hostClient.Status().Patch(testCtx, hostStatusPatch, client.MergeFrom(tenantBHost)))).To(BeTrue())

	// Secret: get, list, watch.
	Expect(apierrors.IsForbidden(hostClient.Get(testCtx, tenantBSecretKey, &corev1.Secret{}))).To(BeTrue())
	Expect(apierrors.IsForbidden(hostClient.List(testCtx, &corev1.SecretList{}, client.InNamespace(tenantBNamespace)))).To(BeTrue())
	secretWatch, err := hostClient.Watch(testCtx, &corev1.SecretList{}, client.InNamespace(tenantBNamespace))
	if secretWatch != nil {
		secretWatch.Stop()
	}
	Expect(apierrors.IsForbidden(err)).To(BeTrue())

	// events.k8s.io/Event: create.
	Expect(apierrors.IsForbidden(hostClient.Create(testCtx, newHostEvent(tenantBNamespace, "host-b")))).To(BeTrue())
}

var _ = Describe("Multitenancy guardrails", func() {
	Context("With two tenant namespaces", func() {
		var (
			testCtx           context.Context
			k8sClientUncached client.Client
		)

		BeforeEach(func() {
			testCtx = context.Background()
			var err error
			k8sClientUncached, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
			Expect(err).NotTo(HaveOccurred())

			ensureNamespace(testCtx, k8sClientUncached, tenantANamespace)
			ensureNamespace(testCtx, k8sClientUncached, tenantBNamespace)
			applyHostRBACManifests(testCtx, k8sClientUncached)
		})

		It("forbids a tenant-a host from accessing tenant-b ByoHosts, ByoHost/status, Secrets, and Events", func() {
			const hostAName = "host1"
			hostGroups := []string{infrastructurev1beta1.HostsGroup, "system:authenticated"}

			hostAUser := registerHostViaByoAdmission(testCtx, k8sClientUncached, tenantANamespace, hostAName)

			tenantBHost := &infrastructurev1beta1.ByoHost{
				ObjectMeta: metav1.ObjectMeta{Name: "host-b", Namespace: tenantBNamespace},
			}
			Expect(k8sClientUncached.Create(testCtx, tenantBHost)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClientUncached.Delete(testCtx, tenantBHost))).To(Succeed())
			})

			tenantBSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "tenant-b-secret", Namespace: tenantBNamespace},
				Data:       map[string][]byte{"value": []byte("secret-data")},
			}
			Expect(k8sClientUncached.Create(testCtx, tenantBSecret)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClientUncached.Delete(testCtx, tenantBSecret))).To(Succeed())
			})

			hostCfg := rest.CopyConfig(cfg)
			hostCfg.Impersonate = rest.ImpersonationConfig{
				UserName: hostAUser,
				Groups:   hostGroups,
			}
			hostClient, err := client.NewWithWatch(hostCfg, client.Options{Scheme: scheme.Scheme})
			Expect(err).NotTo(HaveOccurred())
			hostDynamic, err := dynamic.NewForConfig(hostCfg)
			Expect(err).NotTo(HaveOccurred())

			// Sanity check: the host can operate on its ByoHost created by ByoAdmission
			// in its own namespace (tenant-a), but cannot create ByoHosts itself.
			ownHost := &infrastructurev1beta1.ByoHost{}
			Expect(hostClient.Get(testCtx, client.ObjectKey{Namespace: tenantANamespace, Name: hostAName}, ownHost)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClientUncached.Delete(testCtx, ownHost))).To(Succeed())
			})
			Expect(apierrors.IsForbidden(hostClient.Create(testCtx, &infrastructurev1beta1.ByoHost{
				ObjectMeta: metav1.ObjectMeta{Name: hostAName + "-extra", Namespace: tenantANamespace},
			}))).To(BeTrue())
			ownHost.Status.HostInfo.Architecture = "amd64"
			Expect(hostClient.Status().Update(testCtx, ownHost)).To(Succeed())
			ownEvent := newHostEvent(tenantANamespace, hostAName)
			Expect(hostClient.Create(testCtx, ownEvent)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClientUncached.Delete(testCtx, ownEvent))).To(Succeed())
			})

			// Cross-tenant operations in tenant-b must all be Forbidden.
			assertCrossTenantHostAccessForbidden(testCtx, hostClient, hostDynamic, tenantBHost, client.ObjectKeyFromObject(tenantBSecret))
		})

		It("prevents a tenant-a ByoMachine from resolving a tenant-b installer template or a disallowed installerRef Kind", func() {
			suffix := util.RandomString(randomSuffixLen)
			clusterName := "cluster-a-" + suffix

			tenantAByoCluster := builder.ByoCluster(tenantANamespace, clusterName).Build()
			Expect(k8sClientUncached.Create(testCtx, tenantAByoCluster)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClientUncached.Delete(testCtx, tenantAByoCluster))).To(Succeed())
			})

			tenantACluster := builder.Cluster(tenantANamespace, clusterName).WithInfrastructureRef(tenantAByoCluster).Build()
			Expect(k8sClientUncached.Create(testCtx, tenantACluster)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClientUncached.Delete(testCtx, tenantACluster))).To(Succeed())
			})

			tenantAMachine := builder.Machine(tenantANamespace, "machine-a-"+suffix).
				WithClusterName(clusterName).
				WithBootstrapDataSecret(fakeBootstrapSecret).
				Build()
			Expect(k8sClientUncached.Create(testCtx, tenantAMachine)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClientUncached.Delete(testCtx, tenantAMachine))).To(Succeed())
			})

			tenantAByoMachine := builder.ByoMachine(tenantANamespace, "byomachine-a-"+suffix).
				WithClusterLabel(clusterName).
				WithOwnerMachine(tenantAMachine).
				Build()
			Expect(k8sClientUncached.Create(testCtx, tenantAByoMachine)).To(Succeed())
			DeferCleanup(func() {
				current := &infrastructurev1beta1.ByoMachine{}
				if getErr := k8sClientUncached.Get(testCtx, client.ObjectKeyFromObject(tenantAByoMachine), current); getErr == nil {
					if controllerutil.RemoveFinalizer(current, infrastructurev1beta1.MachineFinalizer) {
						Expect(k8sClientUncached.Update(testCtx, current)).To(Succeed())
					}
					Expect(client.IgnoreNotFound(k8sClientUncached.Delete(testCtx, current))).To(Succeed())
				}
			})

			tenantBTemplate := builder.K8sInstallerConfigTemplate(tenantBNamespace, "tenant-b-template-").
				WithKubernetesRepository("https://example.com/tenant-b").
				Build()
			Expect(k8sClientUncached.Create(testCtx, tenantBTemplate)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClientUncached.Delete(testCtx, tenantBTemplate))).To(Succeed())
			})

			WaitForObjectsToBePopulatedInCache(tenantAByoCluster, tenantACluster, tenantAMachine, tenantAByoMachine, tenantBTemplate)

			tenantReconciler := &controllers.ByoMachineReconciler{
				Client:        k8sManager.GetClient(),
				Scheme:        k8sManager.GetScheme(),
				ClusterCache:  clustercache.NewFakeClusterCache(fake.NewClientBuilder().Build(), client.ObjectKeyFromObject(tenantACluster)),
				Recorder:      events.NewFakeRecorder(recorderBufSize),
				RequeuePeriod: 3 * time.Second,
			}

			// 1. Referencing a template that exists only in tenant-b must fail with NotFound
			// and must not copy it into tenant-a.
			ph, err := v1beta1patch.NewHelper(tenantAByoMachine, k8sClientUncached)
			Expect(err).NotTo(HaveOccurred())
			tenantAByoMachine.Spec.InstallerRef = &infrastructurev1beta1.InstallerReference{
				APIVersion: infrastructurev1beta1.GroupVersion.String(),
				Kind:       "K8sInstallerConfigTemplate",
				Name:       tenantBTemplate.Name,
			}
			Expect(ph.Patch(testCtx, tenantAByoMachine)).To(Succeed())
			WaitForObjectToBeUpdatedInCache(tenantAByoMachine, func(obj client.Object) bool {
				ref := obj.(*infrastructurev1beta1.ByoMachine).Spec.InstallerRef
				return ref != nil && ref.Name == tenantBTemplate.Name
			})

			byoMachineKey := client.ObjectKeyFromObject(tenantAByoMachine)
			_, err = tenantReconciler.Reconcile(testCtx, reconcile.Request{NamespacedName: byoMachineKey})
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "expected NotFound, got %v", err)
			Expect(apierrors.IsNotFound(k8sClientUncached.Get(testCtx, byoMachineKey, &infrastructurev1beta1.K8sInstallerConfig{}))).To(BeTrue())

			// 2. Referencing a disallowed Kind (Secret) must be rejected with a terminal error.
			Expect(k8sClientUncached.Get(testCtx, byoMachineKey, tenantAByoMachine)).To(Succeed())
			ph, err = v1beta1patch.NewHelper(tenantAByoMachine, k8sClientUncached)
			Expect(err).NotTo(HaveOccurred())
			tenantAByoMachine.Spec.InstallerRef = &infrastructurev1beta1.InstallerReference{
				APIVersion: "v1",
				Kind:       "Secret",
				Name:       "any-secret",
			}
			Expect(ph.Patch(testCtx, tenantAByoMachine)).To(Succeed())
			WaitForObjectToBeUpdatedInCache(tenantAByoMachine, func(obj client.Object) bool {
				ref := obj.(*infrastructurev1beta1.ByoMachine).Spec.InstallerRef
				return ref != nil && ref.Kind == "Secret"
			})

			_, err = tenantReconciler.Reconcile(testCtx, reconcile.Request{NamespacedName: byoMachineKey})
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeTrue())
			Expect(err.Error()).To(ContainSubstring("is not allowed"))
			Expect(apierrors.IsNotFound(k8sClientUncached.Get(testCtx, byoMachineKey, &infrastructurev1beta1.K8sInstallerConfig{}))).To(BeTrue())
		})

		It("deletes only tenant-a's kube-system bootstrap token Secret when tenant-a's BootstrapKubeconfig is deleted", func() {
			newBK := func(namespace, hostName string) *infrastructurev1beta1.BootstrapKubeconfig {
				return &infrastructurev1beta1.BootstrapKubeconfig{
					ObjectMeta: metav1.ObjectMeta{GenerateName: "bk-", Namespace: namespace},
					Spec: infrastructurev1beta1.BootstrapKubeconfigSpec{
						APIServer:                "123.123.123.123:1234",
						CertificateAuthorityData: b64.StdEncoding.EncodeToString([]byte("test-ca-data")),
						HostName:                 hostName,
					},
				}
			}

			bkA := newBK(tenantANamespace, "host-a")
			bkB := newBK(tenantBNamespace, "host-b")
			Expect(k8sClientUncached.Create(testCtx, bkA)).To(Succeed())
			Expect(k8sClientUncached.Create(testCtx, bkB)).To(Succeed())
			WaitForObjectsToBePopulatedInCache(bkA, bkB)

			keyA := client.ObjectKeyFromObject(bkA)
			keyB := client.ObjectKeyFromObject(bkB)
			DeferCleanup(func() {
				for _, key := range []types.NamespacedName{keyA, keyB} {
					current := &infrastructurev1beta1.BootstrapKubeconfig{}
					if getErr := k8sClientUncached.Get(testCtx, key, current); getErr == nil {
						if current.DeletionTimestamp.IsZero() {
							Expect(k8sClientUncached.Delete(testCtx, current)).To(Succeed())
						}
						WaitForObjectToBeUpdatedInCache(current, func(obj client.Object) bool {
							return !obj.GetDeletionTimestamp().IsZero()
						})
						_, recErr := bootstrapKubeconfigReconciler.Reconcile(testCtx, reconcile.Request{NamespacedName: key})
						Expect(recErr).NotTo(HaveOccurred())
					}
				}
			})

			_, err := bootstrapKubeconfigReconciler.Reconcile(testCtx, reconcile.Request{NamespacedName: keyA})
			Expect(err).NotTo(HaveOccurred())
			_, err = bootstrapKubeconfigReconciler.Reconcile(testCtx, reconcile.Request{NamespacedName: keyB})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClientUncached.Get(testCtx, keyA, bkA)).To(Succeed())
			Expect(k8sClientUncached.Get(testCtx, keyB, bkB)).To(Succeed())
			Expect(bkA.Status.BootstrapKubeconfigData).NotTo(BeNil())
			Expect(bkB.Status.BootstrapKubeconfigData).NotTo(BeNil())

			tokenKeyA := types.NamespacedName{
				Namespace: metav1.NamespaceSystem,
				Name:      "bootstrap-token-" + extractBootstrapTokenID(*bkA.Status.BootstrapKubeconfigData),
			}
			tokenKeyB := types.NamespacedName{
				Namespace: metav1.NamespaceSystem,
				Name:      "bootstrap-token-" + extractBootstrapTokenID(*bkB.Status.BootstrapKubeconfigData),
			}
			Expect(k8sClientUncached.Get(testCtx, tokenKeyA, &corev1.Secret{})).To(Succeed())
			Expect(k8sClientUncached.Get(testCtx, tokenKeyB, &corev1.Secret{})).To(Succeed())

			// Delete tenant-a's BootstrapKubeconfig and reconcile its deletion.
			Expect(k8sClientUncached.Delete(testCtx, bkA)).To(Succeed())
			WaitForObjectToBeUpdatedInCache(bkA, func(obj client.Object) bool {
				return !obj.GetDeletionTimestamp().IsZero()
			})
			_, err = bootstrapKubeconfigReconciler.Reconcile(testCtx, reconcile.Request{NamespacedName: keyA})
			Expect(err).NotTo(HaveOccurred())

			// tenant-a's token Secret and BootstrapKubeconfig are deleted;
			// tenant-b's token Secret and BootstrapKubeconfig remain intact.
			Expect(apierrors.IsNotFound(k8sClientUncached.Get(testCtx, tokenKeyA, &corev1.Secret{}))).To(BeTrue())
			Expect(apierrors.IsNotFound(k8sClientUncached.Get(testCtx, keyA, &infrastructurev1beta1.BootstrapKubeconfig{}))).To(BeTrue())
			Expect(k8sClientUncached.Get(testCtx, tokenKeyB, &corev1.Secret{})).To(Succeed())
			Expect(k8sClientUncached.Get(testCtx, keyB, &infrastructurev1beta1.BootstrapKubeconfig{})).To(Succeed())
		})
	})

	Context("RBAC manifests", func() {
		It("only allows allowlisted ClusterRoleBindings for byoh:hosts and system:bootstrappers:byoh", func() {
			kustomizationBytes, err := os.ReadFile(filepath.Join("..", "..", "config", "rbac", "kustomization.yaml"))
			Expect(err).NotTo(HaveOccurred())

			var kustomization struct {
				Resources []string `json:"resources"`
			}
			Expect(yaml.Unmarshal(kustomizationBytes, &kustomization)).To(Succeed())
			Expect(kustomization.Resources).NotTo(BeEmpty())

			hostSubjectGroups := []string{
				infrastructurev1beta1.HostsGroup,
				infrastructurev1beta1.BootstrapTokenExtraGroups,
			}

			var foundBindings []string
			for _, resourcePath := range kustomization.Resources {
				for _, obj := range decodeRBACManifest(resourcePath) {
					crb, ok := obj.(*rbacv1.ClusterRoleBinding)
					if !ok {
						continue
					}
					for _, subject := range crb.Subjects {
						if slices.Contains(hostSubjectGroups, subject.Name) {
							foundBindings = append(foundBindings, crb.Name)
							break
						}
					}
				}
			}

			// Only CSR creation is cluster-scoped for hosts and bootstrap tokens.
			// Namespace-scoped permissions must be granted via per-namespace RoleBindings.
			Expect(foundBindings).To(ConsistOf("byoh-csr-creator-clusterrole-binding"))
		})

		It("does not grant manager-role list/watch on secrets or wildcards on infrastructure.cluster.x-k8s.io", func() {
			objs := decodeRBACManifest("role.yaml")
			Expect(objs).To(HaveLen(1))

			managerRole, ok := objs[0].(*rbacv1.ClusterRole)
			Expect(ok).To(BeTrue())
			Expect(managerRole.Name).To(Equal("manager-role"))

			for _, rule := range managerRole.Rules {
				if slices.Contains(rule.APIGroups, "") || slices.Contains(rule.APIGroups, "*") {
					if slices.Contains(rule.Resources, "secrets") || slices.Contains(rule.Resources, "*") {
						Expect(rule.Verbs).NotTo(ContainElement("list"))
						Expect(rule.Verbs).NotTo(ContainElement("watch"))
						Expect(rule.Verbs).NotTo(ContainElement("*"))
					}
				}
				if slices.Contains(rule.APIGroups, infrastructurev1beta1.GroupVersion.Group) || slices.Contains(rule.APIGroups, "*") {
					Expect(rule.Resources).NotTo(ContainElement("*"))
					Expect(rule.Verbs).NotTo(ContainElement("*"))
				}
			}
		})
	})

	Context("Workload cluster kubeconfig validation", func() {
		var (
			testCtx           context.Context
			k8sClientUncached client.Client
			server            *httptest.Server
			requestCount      atomic.Int32
			logBuf            *syncBuffer
			clusterPrefix     string
			clusterCache      clustercache.ClusterCache
			localFilePath     string
		)

		BeforeEach(func() {
			testCtx = context.Background()
			var err error
			k8sClientUncached, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
			Expect(err).NotTo(HaveOccurred())

			ensureNamespace(testCtx, k8sClientUncached, tenantANamespace)

			requestCount.Store(0)
			server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requestCount.Add(1)
				w.WriteHeader(http.StatusUnauthorized)
			}))
			DeferCleanup(server.Close)

			localFilePath = filepath.Join(GinkgoT().TempDir(), "controller-secret")
			Expect(os.WriteFile(localFilePath, []byte("controller-local-data"), kubeconfigTestFilePerm)).To(Succeed())

			logBuf = &syncBuffer{}
			clusterPrefix = "kc-val-" + util.RandomString(randomSuffixLen) + "-"
			clusterCache = setupTestClusterCache(testCtx, clusterPrefix, logBuf)
		})

		createClusterWithKubeconfig := func(kubeconfigYAML string) client.ObjectKey {
			GinkgoHelper()

			clusterName := clusterPrefix + util.RandomString(randomSuffixLen)
			kubeconfigSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      secret.Name(clusterName, secret.Kubeconfig),
					Namespace: tenantANamespace,
				},
				Data: map[string][]byte{
					secret.KubeconfigDataName: []byte(kubeconfigYAML),
				},
			}
			Expect(k8sClientUncached.Create(testCtx, kubeconfigSecret)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClientUncached.Delete(testCtx, kubeconfigSecret))).To(Succeed())
			})

			cluster := builder.Cluster(tenantANamespace, clusterName).Build()
			Expect(k8sClientUncached.Create(testCtx, cluster)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClientUncached.Delete(testCtx, cluster))).To(Succeed())
			})

			ph, err := v1beta1patch.NewHelper(cluster, k8sClientUncached)
			Expect(err).NotTo(HaveOccurred())
			cluster.Status.Initialization.InfrastructureProvisioned = ptr.To(true)
			Expect(ph.Patch(testCtx, cluster)).To(Succeed())

			return client.ObjectKeyFromObject(cluster)
		}

		DescribeTable("rejects kubeconfig Secrets containing file references",
			func(buildFields func(filePath string) (string, string), wantErr string) {
				clusterFields, userFields := buildFields(localFilePath)
				clusterKey := createClusterWithKubeconfig(buildWorkloadKubeconfig(server.URL, clusterFields, userFields))

				Eventually(func(g Gomega) {
					state := clusterCache.GetHealthCheckingState(testCtx, clusterKey)
					g.Expect(state.ConsecutiveFailures).To(BeNumerically(">=", 1))
					g.Expect(state.LastProbeSuccessTime.IsZero()).To(BeTrue())
					g.Expect(logBuf.String()).To(ContainSubstring(wantErr))
				}, kubeconfigWaitTimeout, kubeconfigPollInterval).Should(Succeed())

				_, err := clusterCache.GetClient(testCtx, clusterKey)
				Expect(errors.Is(err, clustercache.ErrClusterNotConnected)).To(BeTrue())
				Expect(requestCount.Load()).To(Equal(int32(0)))
			},
			Entry("tokenFile",
				func(filePath string) (string, string) {
					return "    insecure-skip-tls-verify: true", "    tokenFile: " + filePath
				},
				"BearerTokenFile is not supported in ClusterCache",
			),
			Entry("certificate-authority",
				func(filePath string) (string, string) {
					return "    certificate-authority: " + filePath, "    token: inline-token"
				},
				"TLSClientConfig.CAFile is not supported in ClusterCache",
			),
			Entry("client-certificate",
				func(filePath string) (string, string) {
					return "    insecure-skip-tls-verify: true", "    client-certificate: " + filePath + "\n    client-key: " + filePath
				},
				"TLSClientConfig.CertFile is not supported in ClusterCache",
			),
			Entry("client-key",
				func(filePath string) (string, string) {
					return "    insecure-skip-tls-verify: true",
						"    client-certificate-data: " + b64.StdEncoding.EncodeToString([]byte("cert")) + "\n    client-key: " + filePath
				},
				"TLSClientConfig.KeyFile is not supported in ClusterCache",
			),
		)

		It("attempts to connect when kubeconfig uses inline credentials", func() {
			kubeconfigYAML := buildWorkloadKubeconfig(server.URL, "    insecure-skip-tls-verify: true", "    token: inline-token")
			createClusterWithKubeconfig(kubeconfigYAML)

			Eventually(requestCount.Load, kubeconfigWaitTimeout, kubeconfigPollInterval).Should(BeNumerically(">", 0))
		})
	})
})
