// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

// nolint: testpackage
package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	infrastructurev1beta1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"
	corev1 "k8s.io/api/core/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/test/framework"
	"sigs.k8s.io/cluster-api/test/framework/bootstrap"
	"sigs.k8s.io/cluster-api/test/framework/clusterctl"
	"sigs.k8s.io/cluster-api/util"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// The spec upgrades BYOH in the order of docs/upgrading.md. Between the
// upgrades of the manager and of the agents, it checks the version skew that
// is supported: the manager under test with the agents of the previous version.
var _ = Describe("When upgrading BYOH from the previous version", func() {
	var (
		ctx              context.Context
		specName         = "provider-upgrade"
		fromVersion      string
		managementProxy  framework.ClusterProxy
		namespace        *corev1.Namespace
		cancelWatches    context.CancelFunc
		clusterResources *clusterctl.ApplyClusterTemplateAndWaitResult
		hosts            *byoHosts
	)

	BeforeEach(func() {
		ctx = context.TODO()
		Expect(e2eConfig).NotTo(BeNil(), "Invalid argument. e2eConfig can't be nil when calling %s spec", specName)
		Expect(clusterctlConfigPath).To(BeAnExistingFile(), "Invalid argument. clusterctlConfigPath must be an existing file when calling %s spec", specName)
		Expect(os.MkdirAll(artifactFolder, 0o755)).To(Succeed(), "Invalid argument. artifactFolder can't be created for %s spec", specName)

		fromVersion = e2eConfig.MustGetVariable(ByohVersionUpgradeFrom)
		clusterResources = new(clusterctl.ApplyClusterTemplateAndWaitResult)
		namespace = nil

		// The management cluster of the suite runs the version under test.
		managementName := fmt.Sprintf("%s-%s", specName, util.RandomString(6))
		Byf("Creating the management cluster %s with BYOH %s", managementName, fromVersion)
		managementProxy = createManagementCluster(ctx, managementName, fromVersion, specName)

		hosts = newByoHosts(ctx)
		hosts.kindClusterName = managementName
		hosts.agentBinary = downloadHostAgentBinary(ctx, fromVersion, filepath.Join(artifactFolder, "releases", fromVersion))
		namespace, cancelWatches = setupSpecNamespace(ctx, specName, managementProxy, artifactFolder)
	})

	It("Should keep the nodes, and create and delete machines with the agents of both versions", func() {
		clusterName := fmt.Sprintf("%s-%s", specName, util.RandomString(6))
		newHost := func(role byoHostRole) byoHost {
			return byoHost{Name: fmt.Sprintf("byohost-%s", util.RandomString(6)), Role: role}
		}
		pool := []byoHost{newHost(controlPlaneRole), newHost(workerRole), newHost(workerRole)}

		Byf("Registering one control plane host and two worker hosts with the %s agent", fromVersion)
		hosts.StartWithSystemd(ctx, managementProxy, namespace.Name, pool)

		By("Creating a workload cluster with one control plane node and one worker node")
		clusterctl.ApplyClusterTemplateAndWait(ctx, clusterctl.ApplyClusterTemplateAndWaitInput{
			ClusterProxy: managementProxy,
			ConfigCluster: clusterctl.ConfigClusterInput{
				LogFolder:                filepath.Join(artifactFolder, "clusters", managementProxy.GetName()),
				ClusterctlConfigPath:     clusterctlConfigPath,
				KubeconfigPath:           managementProxy.GetKubeconfigPath(),
				InfrastructureProvider:   clusterctl.DefaultInfrastructureProvider,
				Flavor:                   clusterctl.DefaultFlavor,
				Namespace:                namespace.Name,
				ClusterName:              clusterName,
				KubernetesVersion:        e2eConfig.MustGetVariable(KubernetesVersion),
				ControlPlaneMachineCount: ptr.To[int64](1),
				WorkerMachineCount:       ptr.To[int64](1),
			},
			WaitForClusterIntervals:      e2eConfig.GetIntervals(specName, "wait-cluster"),
			WaitForControlPlaneIntervals: e2eConfig.GetIntervals(specName, "wait-control-plane"),
			WaitForMachineDeployments:    e2eConfig.GetIntervals(specName, "wait-worker-nodes"),
		}, clusterResources)
		workloadProxy := managementProxy.GetWorkloadCluster(ctx, namespace.Name, clusterName)
		DeferCleanup(func() { workloadProxy.Dispose(context.WithoutCancel(ctx)) })

		nodeHosts := attachedHosts(ctx, managementProxy, namespace.Name)
		Expect(nodeHosts).To(HaveLen(2))
		nodeStates := captureAllHostStates(ctx, hosts, workloadProxy, nodeHosts)
		expectSameNodes := func(when string) {
			GinkgoHelper()
			Expect(captureAllHostStates(ctx, hosts, workloadProxy, nodeHosts)).To(Equal(nodeStates), "the nodes changed %s", when)
			Expect(attachedHosts(ctx, managementProxy, namespace.Name)).To(ConsistOf(nodeHosts), "the hosts of the machines changed %s", when)
		}

		Byf("Upgrading the manager to %s", currentByohVersion(e2eConfig))
		// docs/upgrading.md asks to delete them before the upgrade.
		Expect(managementProxy.GetClient().DeleteAllOf(ctx, &infrastructurev1beta1.BootstrapKubeconfig{}, ctrlclient.InNamespace(namespace.Name))).To(Succeed())
		clusterctl.UpgradeManagementClusterAndWait(ctx, clusterctl.UpgradeManagementClusterAndWaitInput{
			ClusterProxy:            managementProxy,
			ClusterctlConfigPath:    clusterctlConfigPath,
			InfrastructureProviders: []string{byohProviderVersion(currentByohVersion(e2eConfig))},
			LogFolder:               filepath.Join(artifactFolder, "clusters", managementProxy.GetName()),
		}, e2eConfig.GetIntervals(specName, "wait-controllers")...)
		expectControllerImage(ctx, managementProxy, controllerImage())

		Byf("Creating and deleting a worker machine with the %s agent", fromVersion)
		scaleOutAndIn(ctx, specName, managementProxy, clusterResources, 2)
		for _, host := range pool {
			byoHost := getByoHost(ctx, managementProxy, namespace.Name, host.Name)
			Expect(byoHost.Status.AgentInfo).NotTo(BeNil())
			Expect(byoHost.Status.AgentInfo.Version).To(Equal(fromVersion), "the agent of %s is not the previous version", host.Name)
			Expect(byoHost.Spec.RegistrationID).To(BeEmpty(), "%s migrated before its agent was upgraded", host.Name)
		}
		expectSameNodes("after the upgrade of the manager")

		By("Upgrading the agents")
		hosts.agentBinary = pathToHostAgentBinary
		for _, host := range pool {
			hosts.UpgradeSystemdAgent(ctx, host.Name)
			waitForUpgradedAgent(ctx, specName, managementProxy, namespace.Name, host.Name, fromVersion)
		}
		expectSameNodes("after the upgrade of the agents")

		By("Registering a new host, and creating and deleting worker machines on it and on the migrated host")
		hosts.AddWithSystemd(ctx, managementProxy, namespace.Name, true, newHost(workerRole))
		scaleOutAndIn(ctx, specName, managementProxy, clusterResources, 3)
		expectSameNodes("after the machines were created and deleted with the upgraded agents")
	})

	JustAfterEach(func() {
		if CurrentSpecReport().Failed() && managementProxy != nil {
			ShowInfo(managementProxy.GetKubeconfigPath(), nil)
			hosts.DumpSystemdAgentLogs(ctx)
		}
	})

	AfterEach(func() {
		// The management cluster is deleted after this in any case.
		if namespace == nil || clusterResources.Cluster == nil {
			return
		}
		dumpSpecResourcesAndCleanup(ctx, specName, managementProxy, artifactFolder, namespace, cancelWatches, clusterResources.Cluster, e2eConfig.GetIntervals, skipCleanup)
	})
})

// byohProviderVersion returns the provider of BYOH of the version for
// clusterctl.
func byohProviderVersion(byohVersion string) string {
	return byohProviderName + ":" + byohVersion
}

// createManagementCluster creates a kind cluster with the given version of BYOH
// and with the images of the suite, and registers its deletion.
func createManagementCluster(ctx context.Context, name, byohVersion, specName string) framework.ClusterProxy {
	provider := bootstrap.CreateKindBootstrapClusterAndLoadImages(ctx, bootstrap.CreateKindBootstrapClusterAndLoadImagesInput{
		Name:              name,
		KubernetesVersion: e2eConfig.MustGetVariable(KubernetesVersionManagement),
		Images:            e2eConfig.Images,
		IPFamily:          e2eConfig.MustGetVariable(IPFamily),
		LogFolder:         filepath.Join(artifactFolder, "kind", name),
	})
	Expect(provider).NotTo(BeNil(), "Failed to create the management cluster %s", name)
	proxy := framework.NewClusterProxy(name, provider.GetKubeconfigPath(), initScheme())
	DeferCleanup(func() {
		if !skipCleanup {
			tearDown(provider, proxy)
		}
	})

	clusterctl.InitManagementClusterAndWatchControllerLogs(ctx, clusterctl.InitManagementClusterAndWatchControllerLogsInput{
		ClusterProxy:            proxy,
		ClusterctlConfigPath:    clusterctlConfigPath,
		InfrastructureProviders: []string{byohProviderVersion(byohVersion)},
		LogFolder:               filepath.Join(artifactFolder, "clusters", name),
	}, e2eConfig.GetIntervals(specName, "wait-controllers")...)
	return proxy
}

// downloadHostAgentBinary downloads the agent of the release for the
// architecture of this machine into dir, checks it with checksums.txt of the
// release, and returns its path.
func downloadHostAgentBinary(ctx context.Context, release, dir string) string {
	name := "byoh-hostagent-linux-" + goruntime.GOARCH
	Byf("Downloading %s of %s", name, release)
	binary := download(ctx, byohReleaseURL+"/"+release+"/"+name)
	checksums := download(ctx, byohReleaseURL+"/"+release+"/checksums.txt")
	sum := sha256.Sum256(binary)
	Expect(strings.Split(string(checksums), "\n")).To(ContainElement(hex.EncodeToString(sum[:])+"  "+name),
		"the checksum of %s does not match checksums.txt of %s", name, release)

	Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
	path := filepath.Join(dir, name)
	Expect(os.WriteFile(path, binary, 0o755)).To(Succeed()) //nolint:gosec // The agent is executable.
	return path
}

func download(ctx context.Context, url string) []byte {
	var body []byte
	Eventually(func(g Gomega) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
		g.Expect(err).NotTo(HaveOccurred())
		resp, err := http.DefaultClient.Do(req)
		g.Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp.Body.Close() }()
		g.Expect(resp.StatusCode).To(Equal(http.StatusOK))
		body, err = io.ReadAll(resp.Body)
		g.Expect(err).NotTo(HaveOccurred())
	}, "3m", "10s").Should(Succeed(), "failed to download %s", url)
	return body
}

func getByoHost(ctx context.Context, clusterProxy framework.ClusterProxy, namespace, name string) *infrastructurev1beta1.ByoHost {
	GinkgoHelper()
	byoHost := &infrastructurev1beta1.ByoHost{}
	Expect(clusterProxy.GetClient().Get(ctx, k8stypes.NamespacedName{Namespace: namespace, Name: name}, byoHost)).To(Succeed())
	return byoHost
}

// attachedHosts returns the names of the ByoHosts that are attached to a
// ByoMachine.
func attachedHosts(ctx context.Context, clusterProxy framework.ClusterProxy, namespace string) []string {
	GinkgoHelper()
	byoHosts := &infrastructurev1beta1.ByoHostList{}
	Expect(clusterProxy.GetClient().List(ctx, byoHosts, ctrlclient.InNamespace(namespace))).To(Succeed())
	names := []string{}
	for i := range byoHosts.Items {
		if byoHosts.Items[i].Spec.ByoMachineRef != nil {
			names = append(names, byoHosts.Items[i].Name)
		}
	}
	return names
}

// expectControllerImage checks that the manager of BYOH runs the image.
func expectControllerImage(ctx context.Context, clusterProxy framework.ClusterProxy, image string) {
	GinkgoHelper()
	images := []string{}
	for _, deployment := range framework.GetControllerDeployments(ctx, framework.GetControllerDeploymentsInput{Lister: clusterProxy.GetClient()}) {
		for i := range deployment.Spec.Template.Spec.Containers {
			images = append(images, deployment.Spec.Template.Spec.Containers[i].Image)
		}
	}
	Expect(images).To(ContainElement(image))
}

// scaleOutAndIn scales the MachineDeployment out from one machine to replicas,
// and back to one. It deletes the machines that it has created, and waits until
// their hosts are reset and free.
func scaleOutAndIn(ctx context.Context, specName string, clusterProxy framework.ClusterProxy, resources *clusterctl.ApplyClusterTemplateAndWaitResult, replicas int32) {
	mgmtClient := clusterProxy.GetClient()
	md := resources.MachineDeployments[0]
	before := attachedHosts(ctx, clusterProxy, md.Namespace)
	machinesOf := func() []clusterv1.Machine {
		return framework.GetMachinesByMachineDeployments(ctx, framework.GetMachinesByMachineDeploymentsInput{
			Lister:            mgmtClient,
			ClusterName:       resources.Cluster.Name,
			Namespace:         md.Namespace,
			MachineDeployment: *md,
		})
	}
	scale := func(n int32) {
		framework.ScaleAndWaitMachineDeployment(ctx, framework.ScaleAndWaitMachineDeploymentInput{
			ClusterProxy:              clusterProxy,
			Cluster:                   resources.Cluster,
			MachineDeployment:         md,
			Replicas:                  n,
			WaitForMachineDeployments: e2eConfig.GetIntervals(specName, "wait-worker-nodes"),
		})
	}

	old := machinesOf()
	Expect(old).To(HaveLen(1))
	scale(replicas)
	started := map[string]*infrastructurev1beta1.ByoHost{}
	for _, name := range attachedHosts(ctx, clusterProxy, md.Namespace) {
		started[name] = getByoHost(ctx, clusterProxy, md.Namespace, name)
	}
	for _, name := range before {
		delete(started, name)
	}
	Expect(started).To(HaveLen(int(replicas) - 1))

	machines := machinesOf()
	for i := range machines {
		if machines[i].Name == old[0].Name {
			continue
		}
		patch := ctrlclient.MergeFrom(machines[i].DeepCopy())
		if machines[i].Annotations == nil {
			machines[i].Annotations = map[string]string{}
		}
		machines[i].Annotations[clusterv1.DeleteMachineAnnotation] = "true"
		Expect(mgmtClient.Patch(ctx, &machines[i], patch)).To(Succeed())
	}
	scale(1)

	for name, attached := range started {
		Eventually(func(g Gomega) {
			byoHost := &infrastructurev1beta1.ByoHost{}
			g.Expect(mgmtClient.Get(ctx, k8stypes.NamespacedName{Namespace: md.Namespace, Name: name}, byoHost)).To(Succeed())
			g.Expect(byoHost.Spec.ByoMachineRef).To(BeNil())
			g.Expect(byoHost.Spec.ResetRequested).To(BeFalse())
			g.Expect(byoHost.Status.LastReset).NotTo(BeNil())
			g.Expect(byoHost.Status.LastReset).NotTo(Equal(attached.Status.LastReset))
		}, e2eConfig.GetIntervals(specName, "wait-worker-nodes")...).Should(Succeed(), "the host %s is not reset and free", name)
	}
}

// waitForUpgradedAgent waits until the host has a registration ID and its agent
// uses the certificate with it, as docs/upgrading.md tells to check.
func waitForUpgradedAgent(ctx context.Context, specName string, clusterProxy framework.ClusterProxy, namespace, name, fromVersion string) {
	Eventually(func(g Gomega) {
		byoHost := &infrastructurev1beta1.ByoHost{}
		g.Expect(clusterProxy.GetClient().Get(ctx, k8stypes.NamespacedName{Namespace: namespace, Name: name}, byoHost)).To(Succeed())
		g.Expect(byoHost.Status.AgentInfo).NotTo(BeNil())
		g.Expect(byoHost.Status.AgentInfo.Version).NotTo(Equal(fromVersion))
		g.Expect(byoHost.Spec.RegistrationID).NotTo(BeEmpty())
		g.Expect(byoHost.Status.AgentInfo.RegistrationID).To(Equal(byoHost.Spec.RegistrationID))
	}, e2eConfig.GetIntervals(specName, "wait-agent-upgrade")...).Should(Succeed(), "the agent of %s did not migrate", name)
}
