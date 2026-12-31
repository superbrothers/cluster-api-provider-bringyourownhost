// Copyright 2021 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

// nolint: testpackage
package e2e

import (
	"context"
	b64 "encoding/base64"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	infraproviderv1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/test/builder"
	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/tools/clientcmd"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/test/framework"
	"sigs.k8s.io/cluster-api/test/framework/bootstrap"
	"sigs.k8s.io/cluster-api/test/framework/clusterctl"
	"sigs.k8s.io/cluster-api/util"
)

const (
	KubernetesVersion           = "KUBERNETES_VERSION"
	KubernetesVersionManagement = "KUBERNETES_VERSION_MANAGEMENT"
	CNIPath                     = "CNI"
	CNIResources                = "CNI_RESOURCES"
	IPFamily                    = "IP_FAMILY"

	// KubernetesVersionUpgradeFrom and KubernetesVersionUpgradeTo are the
	// versions of the workload clusters that the upgrade specs upgrade from
	// and to.
	KubernetesVersionUpgradeFrom = "KUBERNETES_VERSION_UPGRADE_FROM"
	KubernetesVersionUpgradeTo   = "KUBERNETES_VERSION_UPGRADE_TO"

	// ByohVersionUpgradeFrom is the release of BYOH that the provider upgrade
	// spec upgrades from.
	ByohVersionUpgradeFrom = "BYOH_VERSION_UPGRADE_FROM"
	// byohReleaseURL is the URL of the files of the releases of BYOH.
	byohReleaseURL = "https://github.com/superbrothers/cluster-api-provider-bringyourownhost/releases/download"

	// controllerImageEnv is the variable of the image of the manager of BYOH.
	// make test-e2e sets it to the image that it builds with the ID of the
	// working tree in its tag.
	controllerImageEnv = "E2E_CONTROLLER_IMAGE"
	// configControllerImage is the image of the manager of BYOH in the e2e
	// config and in the kustomization of the manager, which
	// controllerImageEnv replaces.
	configControllerImage = "ghcr.io/superbrothers/cluster-api-byoh-controller:dev"
	// byohProviderName is the name of the provider of BYOH in the e2e config.
	byohProviderName = "byoh"
)

// Test suite flags
var (
	// configPath is the path to the e2e config file.
	configPath string

	// useExistingCluster instructs the test to use the current cluster instead of creating a new one (default discovery rules apply).
	useExistingCluster bool

	existingClusterKubeConfig string

	// artifactFolder is the folder to store e2e test artifacts.
	artifactFolder string

	// skipCleanup prevents cleanup of test resources e.g. for debug purposes.
	skipCleanup bool

	// e2eConfig to be used for this test, read from configPath.
	e2eConfig *clusterctl.E2EConfig

	// clusterctlConfigPath to be used for this test, created by generating a clusterctl local repository
	// with the providers specified in the configPath.
	clusterctlConfigPath string

	// bootstrapClusterProvider manages provisioning of the bootstrap cluster to be used for the e2e tests.
	// Please note that provisioning will be skipped if e2e.use-existing-cluster is provided.
	bootstrapClusterProvider bootstrap.ClusterProvider

	// bootstrapClusterProxy allows interacting with the bootstrap cluster to be used for the e2e tests.
	bootstrapClusterProxy framework.ClusterProxy

	// TODO: Remove this later
	clusterConName string

	pathToHostAgentBinary string
)

func init() {
	flag.StringVar(&configPath, "e2e.config", "", "path to the e2e config file")
	flag.StringVar(&artifactFolder, "e2e.artifacts-folder", "", "folder where e2e test artifact should be stored")
	flag.BoolVar(&skipCleanup, "e2e.skip-resource-cleanup", false, "if true, the resource cleanup after tests will be skipped")
	flag.BoolVar(&useExistingCluster, "e2e.use-existing-cluster", false, "if true, the test uses the current cluster instead of creating a new one (default discovery rules apply)")
	flag.StringVar(&existingClusterKubeConfig, "e2e.existing-cluster-kubeconfig-path", "", "path to the existing cluster's kubeconfig")
}

func TestE2E(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Controller Suite")
}

// Using a SynchronizedBeforeSuite for controlling how to create resources shared across ParallelNodes (~ginkgo threads).
// The local clusterctl repository & the bootstrap cluster are created once and shared across all the tests.
var _ = SynchronizedBeforeSuite(func() []byte {
	// Before all ParallelNodes.

	Expect(configPath).To(BeAnExistingFile(), "Invalid test suite argument. e2e.config should be an existing file.")
	Expect(os.MkdirAll(artifactFolder, 0755)).To(Succeed(), "Invalid test suite argument. Can't create e2e.artifacts-folder %q", artifactFolder)

	By("Checking the kernel limits of the machine for the hosts in containers")
	checkKernelLimits()

	By("Initializing a runtime.Scheme with all the GVK relevant for this test")
	scheme := initScheme()

	Byf("Loading the e2e test configuration from %q", configPath)
	e2eConfig = loadE2EConfig(configPath)

	Byf("Creating a clusterctl local repository into %q", artifactFolder)
	clusterctlConfigPath = createClusterctlLocalRepository(e2eConfig, filepath.Join(artifactFolder, "repository"))
	if image := os.Getenv(controllerImageEnv); image != "" {
		expectControllerImageInRepository(filepath.Join(artifactFolder, "repository"), currentByohVersion(e2eConfig), image)
	}

	By("Setting up the bootstrap cluster")
	bootstrapClusterProvider, bootstrapClusterProxy = setupBootstrapCluster(e2eConfig, scheme, useExistingCluster, existingClusterKubeConfig)

	By("Initializing the bootstrap cluster")
	initBootstrapCluster(bootstrapClusterProxy, e2eConfig, clusterctlConfigPath, artifactFolder)

	var err error
	By("building host agent binary")
	pathToHostAgentBinary, err = BuildHostAgentBinary()
	Expect(err).NotTo(HaveOccurred())

	clusterConName = e2eConfig.ManagementClusterName
	return []byte(
		strings.Join([]string{
			artifactFolder,
			configPath,
			clusterctlConfigPath,
			bootstrapClusterProxy.GetKubeconfigPath(),
		}, ","),
	)
}, func(data []byte) {
	// Before each ParallelNode.

	parts := strings.Split(string(data), ",")
	Expect(parts).To(HaveLen(4))

	artifactFolder = parts[0]
	configPath = parts[1]
	clusterctlConfigPath = parts[2]
	kubeconfigPath := parts[3]

	e2eConfig = loadE2EConfig(configPath)
	bootstrapClusterProxy = framework.NewClusterProxy("bootstrap", kubeconfigPath, initScheme(), framework.WithMachineLogCollector(framework.DockerLogCollector{}))
})

// Using a SynchronizedAfterSuite for controlling how to delete resources shared across ParallelNodes (~ginkgo threads).
// The bootstrap cluster is shared across all the tests, so it should be deleted only after all ParallelNodes completes.
// The local clusterctl repository is preserved like everything else created into the artifact folder.
var _ = SynchronizedAfterSuite(func() {
	// After each ParallelNode.
}, func() {
	// After all ParallelNodes.

	By("Tearing down the management cluster")
	if !skipCleanup {
		tearDown(bootstrapClusterProvider, bootstrapClusterProxy)
	}
})

func initScheme() *runtime.Scheme {
	sc := runtime.NewScheme()
	framework.TryAddDefaultSchemes(sc)
	Expect(certv1.AddToScheme(sc)).NotTo(HaveOccurred())
	Expect(infraproviderv1.AddToScheme(sc)).NotTo(HaveOccurred())
	return sc
}

// checkKernelLimits fails the suite when the kernel limits of this machine are
// lower than the host containers require, as they share the kernel:
//   - kube-proxy raises nf_conntrack_max to max(32768 * CPUs, 131072) when it
//     is lower, but it cannot write it from the network namespace of a
//     container, and exits.
//   - systemd, containerd and the kubelet in each host use the inotify
//     instances and watches of root on this machine, and the kubelet exits
//     when it cannot get one. These are the values that kind recommends.
func checkKernelLimits() {
	limits := []struct {
		sysctl string
		min    int
	}{
		{"net.netfilter.nf_conntrack_max", max(32768*goruntime.NumCPU(), 131072)},
		{"fs.inotify.max_user_instances", 512},
		{"fs.inotify.max_user_watches", 524288},
	}

	var low []string
	for _, limit := range limits {
		path := "/proc/sys/" + strings.ReplaceAll(limit.sysctl, ".", "/")
		data, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred(), "Failed to read %s. For nf_conntrack_max, load the module with `sudo modprobe nf_conntrack` on this machine.", path)
		current, err := strconv.Atoi(strings.TrimSpace(string(data)))
		Expect(err).NotTo(HaveOccurred(), "Failed to parse %s", path)
		if current < limit.min {
			low = append(low, fmt.Sprintf("%s=%d", limit.sysctl, limit.min))
		}
	}
	Expect(low).To(BeEmpty(), "The kernel limits of this machine are too low for the hosts in containers. Run `sudo sysctl -w %s` on this machine.", strings.Join(low, " "))
}

func loadE2EConfig(configPath string) *clusterctl.E2EConfig {
	config := clusterctl.LoadE2EConfig(context.TODO(), clusterctl.LoadE2EConfigInput{ConfigPath: configPath})
	Expect(config).NotTo(BeNil(), "Failed to load E2E config from %s", configPath)

	if image := os.Getenv(controllerImageEnv); image != "" {
		setControllerImage(config, image)
	}
	addByohUpgradeFromVersion(config)
	return config
}

// byohProvider returns the provider of BYOH in the config.
func byohProvider(config *clusterctl.E2EConfig) *clusterctl.ProviderConfig {
	for i := range config.Providers {
		if config.Providers[i].Name == byohProviderName {
			return &config.Providers[i]
		}
	}
	Fail("The e2e config has no provider " + byohProviderName)
	return nil
}

// currentByohVersion returns the version of BYOH under test, which is the first
// one in the config.
func currentByohVersion(config *clusterctl.E2EConfig) string {
	return byohProvider(config).Versions[0].Name
}

// addByohUpgradeFromVersion adds the release that the provider upgrade spec
// upgrades from to the versions of BYOH, so that the version is only in one
// variable. clusterctl uses the latest version unless a spec gives another one,
// which is the version under test.
func addByohUpgradeFromVersion(config *clusterctl.E2EConfig) {
	provider := byohProvider(config)
	Expect(provider.Versions).To(HaveLen(1), "The e2e config must have only the version of %s under test", byohProviderName)
	from := config.MustGetVariable(ByohVersionUpgradeFrom)
	Expect(version.MustParseSemantic(from).LessThan(version.MustParseSemantic(provider.Versions[0].Name))).To(BeTrue(),
		"The version under test %s must be later than %s=%s", provider.Versions[0].Name, ByohVersionUpgradeFrom, from)
	provider.Versions = append(provider.Versions, clusterctl.ProviderVersionSource{
		Name:  from,
		Value: byohReleaseURL + "/" + from + "/infrastructure-components.yaml",
		Type:  clusterctl.URLSource,
		Files: provider.Versions[0].Files,
	})
}

// setControllerImage replaces the image of the manager of BYOH in the config
// with the given one: the image that the tests load into the management
// cluster, and the image in the manifests of the provider, which the
// kustomization of the manager sets to configControllerImage.
func setControllerImage(config *clusterctl.E2EConfig, image string) {
	var loaded, replaced bool
	for i := range config.Images {
		if config.Images[i].Name == configControllerImage {
			config.Images[i].Name = image
			loaded = true
		}
	}
	for i := range config.Providers {
		if config.Providers[i].Name != byohProviderName {
			continue
		}
		for j := range config.Providers[i].Versions {
			source := &config.Providers[i].Versions[j]
			// After the replacements in the config, which may also replace
			// another image with configControllerImage.
			source.Replacements = append(source.Replacements, clusterctl.ComponentReplacement{Old: configControllerImage, New: image})
			replaced = true
		}
	}
	Expect(loaded).To(BeTrue(), "The e2e config does not load the image %s into the management cluster", configControllerImage)
	Expect(replaced).To(BeTrue(), "The e2e config has no versions of the provider %s", byohProviderName)
}

// expectControllerImageInRepository checks that the manifests of the version of
// BYOH in the clusterctl local repository run the given image, as the manager
// would run another image if the kustomization of the manager set another one.
func expectControllerImageInRepository(repositoryFolder, byohVersion, image string) {
	components, err := filepath.Glob(filepath.Join(repositoryFolder, "infrastructure-"+byohProviderName, byohVersion, "components.yaml"))
	Expect(err).NotTo(HaveOccurred())
	Expect(components).NotTo(BeEmpty(), "No manifests of %s in the clusterctl local repository %s", byohProviderName, repositoryFolder)
	for _, path := range components {
		data, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).To(ContainSubstring("image: "+image+"\n"), "The manifests in %s do not run the image %s", path, image)
	}
}

func createClusterctlLocalRepository(config *clusterctl.E2EConfig, repositoryFolder string) string {
	createRepositoryInput := clusterctl.CreateRepositoryInput{
		E2EConfig:        config,
		RepositoryFolder: repositoryFolder,
	}

	// Ensuring a CNI file is defined in the config and register a FileTransformation to inject the referenced file in place of the CNI_RESOURCES envSubst variable.
	Expect(config.Variables).To(HaveKey(CNIPath), "Missing %s variable in the config", CNIPath)
	cniPath := config.MustGetVariable(CNIPath)
	Expect(cniPath).To(BeAnExistingFile(), "The %s variable should resolve to an existing file", CNIPath)

	createRepositoryInput.RegisterClusterResourceSetConfigMapTransformation(cniPath, CNIResources)

	clusterctlConfig := clusterctl.CreateRepository(context.TODO(), createRepositoryInput)
	Expect(clusterctlConfig).To(BeAnExistingFile(), "The clusterctl config file does not exists in the local repository %s", repositoryFolder)
	return clusterctlConfig
}

func setupBootstrapCluster(config *clusterctl.E2EConfig, scheme *runtime.Scheme, useExistingCluster bool, existingClusterKubeConfig string) (bootstrap.ClusterProvider, framework.ClusterProxy) {
	var clusterProvider bootstrap.ClusterProvider
	kubeconfigPath := existingClusterKubeConfig
	if !useExistingCluster {
		clusterProvider = bootstrap.CreateKindBootstrapClusterAndLoadImages(context.TODO(), bootstrap.CreateKindBootstrapClusterAndLoadImagesInput{
			Name:               config.ManagementClusterName,
			KubernetesVersion:  config.MustGetVariable(KubernetesVersionManagement),
			RequiresDockerSock: config.HasDockerProvider(),
			Images:             config.Images,
			IPFamily:           config.MustGetVariable(IPFamily),
		})
		Expect(clusterProvider).NotTo(BeNil(), "Failed to create a bootstrap cluster")

		kubeconfigPath = clusterProvider.GetKubeconfigPath()
		Expect(kubeconfigPath).To(BeAnExistingFile(), "Failed to get the kubeconfig file for the bootstrap cluster")
	}

	clusterProxy := framework.NewClusterProxy("bootstrap", kubeconfigPath, scheme)
	Expect(clusterProxy).NotTo(BeNil(), "Failed to get a bootstrap cluster proxy")

	return clusterProvider, clusterProxy
}

func initBootstrapCluster(bootstrapClusterProxy framework.ClusterProxy, config *clusterctl.E2EConfig, clusterctlConfig, artifactFolder string) {
	clusterctl.InitManagementClusterAndWatchControllerLogs(context.TODO(), clusterctl.InitManagementClusterAndWatchControllerLogsInput{
		ClusterProxy:            bootstrapClusterProxy,
		ClusterctlConfigPath:    clusterctlConfig,
		InfrastructureProviders: config.InfrastructureProviders(),
		LogFolder:               filepath.Join(artifactFolder, "clusters", bootstrapClusterProxy.GetName()),
	}, config.GetIntervals(bootstrapClusterProxy.GetName(), "wait-controllers")...)
}

func tearDown(bootstrapClusterProvider bootstrap.ClusterProvider, bootstrapClusterProxy framework.ClusterProxy) {
	if bootstrapClusterProxy != nil {
		bootstrapClusterProxy.Dispose(context.TODO())
	}
	if bootstrapClusterProvider != nil {
		bootstrapClusterProvider.Dispose(context.TODO())
	}
}

func setupSpecNamespace(ctx context.Context, specName string, clusterProxy framework.ClusterProxy, artifactFolder string) (*corev1.Namespace, context.CancelFunc) {
	Byf("Creating a namespace for hosting the %q test spec", specName)
	namespace, cancelWatches := framework.CreateNamespaceAndWatchEvents(ctx, framework.CreateNamespaceAndWatchEventsInput{
		Creator:   clusterProxy.GetClient(),
		ClientSet: clusterProxy.GetClientSet(),
		Name:      fmt.Sprintf("%s-%s", specName, util.RandomString(6)),
		LogFolder: filepath.Join(artifactFolder, "clusters", clusterProxy.GetName()),
	})

	return namespace, cancelWatches
}

func dumpSpecResourcesAndCleanup(ctx context.Context, specName string, clusterProxy framework.ClusterProxy, artifactFolder string, namespace *corev1.Namespace, cancelWatches context.CancelFunc, cluster *clusterv1.Cluster, intervalsGetter func(spec, key string) []interface{}, skipCleanup bool) {
	Byf("Dumping logs from the %q workload cluster", cluster.Name)

	// Dump all the logs from the workload cluster before deleting them.
	clusterProxy.CollectWorkloadClusterLogs(ctx, cluster.Namespace, cluster.Name, filepath.Join(artifactFolder, "clusters", cluster.Name, "machines"))

	Byf("Dumping all the Cluster API resources in the %q namespace", namespace.Name)

	// Dump all Cluster API related resources to artifacts before deleting them.
	framework.DumpAllResources(ctx, framework.DumpAllResourcesInput{
		Lister:               clusterProxy.GetClient(),
		KubeConfigPath:       clusterProxy.GetKubeconfigPath(),
		ClusterctlConfigPath: clusterctlConfigPath,
		Namespace:            namespace.Name,
		LogPath:              filepath.Join(artifactFolder, "clusters", clusterProxy.GetName(), "resources"),
	})

	if !skipCleanup {
		Byf("Deleting cluster %s/%s", cluster.Namespace, cluster.Name)
		// While https://github.com/kubernetes-sigs/cluster-api/issues/2955 is addressed in future iterations, there is a chance
		// that cluster variable is not set even if the cluster exists, so we are calling DeleteAllClustersAndWait
		// instead of DeleteClusterAndWait
		framework.DeleteAllClustersAndWait(ctx, framework.DeleteAllClustersAndWaitInput{
			ClusterProxy:         clusterProxy,
			ClusterctlConfigPath: clusterctlConfigPath,
			Namespace:            namespace.Name,
			ArtifactFolder:       artifactFolder,
		}, intervalsGetter(specName, "wait-delete-cluster")...)

		Byf("Deleting namespace used for hosting the %q test spec", specName)
		framework.DeleteNamespace(ctx, framework.DeleteNamespaceInput{
			Deleter: clusterProxy.GetClient(),
			Name:    namespace.Name,
		})
	}
	cancelWatches()
}

func Byf(format string, a ...interface{}) {
	By(fmt.Sprintf(format, a...))
}

// generateBootstrapKubeconfig creates a BootstrapKubeconfig for the host of
// the namespace and the host name, as its bootstrap token can get the
// certificate of that host only, and returns the bootstrap kubeconfig.
func generateBootstrapKubeconfig(ctx context.Context, clusterProxy framework.ClusterProxy, name, namespace, hostName string) string {
	config, _ := clientcmd.LoadFromFile(clusterProxy.GetKubeconfigPath())
	name = "kind-" + name

	server := config.Clusters[name].Server
	caData := b64.StdEncoding.EncodeToString(config.Clusters[name].CertificateAuthorityData)
	skipTLS := config.Clusters[name].InsecureSkipTLSVerify
	bootstrapKubeconfigCRD := builder.BootstrapKubeconfig(namespace, hostName+"-").
		WithHostName(hostName).
		WithServer(server).
		WithSkipTLSVerify(skipTLS).
		WithCAData(caData).
		Build()
	Expect(clusterProxy.GetClient().Create(context.TODO(), bootstrapKubeconfigCRD)).NotTo(HaveOccurred(), "failed to create test BootstrapKubeconfig CRD")

	bootstrapKubeconfigLookupKey := types.NamespacedName{
		Name:      bootstrapKubeconfigCRD.Name,
		Namespace: bootstrapKubeconfigCRD.Namespace,
	}
	return waitForBootstrapKubeconfig(ctx, clusterProxy, bootstrapKubeconfigLookupKey)
}

// waitForBootstrapKubeconfig waits until the BootstrapKubeconfig refers to the
// Secret with the bootstrap kubeconfig, and returns the bootstrap kubeconfig.
// The manager of v0.6 has it in status.bootstrapKubeconfigData instead, which
// the CRD of the later versions does not have.
func waitForBootstrapKubeconfig(ctx context.Context, clusterProxy framework.ClusterProxy, key types.NamespacedName) string {
	bootstrapKubeconfig := &unstructured.Unstructured{}
	bootstrapKubeconfig.SetGroupVersionKind(infraproviderv1.GroupVersion.WithKind("BootstrapKubeconfig"))
	var secretName, data string
	Eventually(func(g Gomega) {
		g.Expect(clusterProxy.GetClient().Get(ctx, key, bootstrapKubeconfig)).To(Succeed())
		var err error
		data, _, err = unstructured.NestedString(bootstrapKubeconfig.Object, "status", "bootstrapKubeconfigData")
		g.Expect(err).NotTo(HaveOccurred())
		secretName, _, err = unstructured.NestedString(bootstrapKubeconfig.Object, "status", "bootstrapKubeconfigSecret", "name")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(data + secretName).NotTo(BeEmpty())
	}, "2m", "1s").Should(Succeed(), "BootstrapKubeconfig %s did not get the bootstrap kubeconfig", key)
	if data != "" {
		return data
	}

	secret := &corev1.Secret{}
	secretKey := types.NamespacedName{Namespace: key.Namespace, Name: secretName}
	Expect(clusterProxy.GetClient().Get(ctx, secretKey, secret)).To(Succeed())
	return string(secret.Data[infraproviderv1.BootstrapKubeconfigSecretKey])
}
