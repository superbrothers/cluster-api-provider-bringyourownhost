// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

// nolint: testpackage
package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	infrastructurev1beta1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/test/framework"
	"sigs.k8s.io/cluster-api/test/framework/clusterctl"
	"sigs.k8s.io/cluster-api/util"
	v1beta1conditions "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/conditions"
	v1beta1patch "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/patch"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	selfHostedControlPlaneCountEnv = "SELF_HOSTED_CONTROL_PLANE_COUNT"
	selfHostedWorkerCountEnv       = "SELF_HOSTED_WORKER_COUNT"
	defaultSelfHostedCPCount       = 1
	defaultSelfHostedWorkerCount   = 2
	providerIDGuardrailCheckPeriod = 10 * time.Second
)

var _ = Describe("When moving a BYOH cluster to self-hosted", func() {
	var (
		ctx               context.Context
		specName          = "self-hosted"
		namespace         *corev1.Namespace
		cancelWatches     context.CancelFunc
		clusterResources  *clusterctl.ApplyClusterTemplateAndWaitResult
		hosts             *byoHosts
		workloadProxy     framework.ClusterProxy
		movedToSelfHosted bool
		kindPaused        bool
		unpauseKind       func()
	)

	BeforeEach(func() {
		ctx = context.TODO()
		Expect(ctx).NotTo(BeNil(), "ctx is required for %s spec", specName)

		Expect(e2eConfig).NotTo(BeNil(), "Invalid argument. e2eConfig can't be nil when calling %s spec", specName)
		Expect(clusterctlConfigPath).To(BeAnExistingFile(), "Invalid argument. clusterctlConfigPath must be an existing file when calling %s spec", specName)
		Expect(bootstrapClusterProxy).NotTo(BeNil(), "Invalid argument. bootstrapClusterProxy can't be nil when calling %s spec", specName)
		Expect(os.MkdirAll(artifactFolder, 0o755)).To(Succeed(), "Invalid argument. artifactFolder can't be created for %s spec", specName)
		Expect(e2eConfig.Variables).To(HaveKey(KubernetesVersion))

		namespace, cancelWatches = setupSpecNamespace(ctx, specName, bootstrapClusterProxy, artifactFolder)
		clusterResources = new(clusterctl.ApplyClusterTemplateAndWaitResult)
		hosts = newByoHosts(ctx)
		workloadProxy = nil
		movedToSelfHosted = false
		kindPaused = false
		unpauseKind = nil
	})

	It("Should move to self-hosted without recreating nodes, support Day-2 scale and host restart with kind paused, and enforce guardrails", func() {
		clusterName := fmt.Sprintf("%s-%s", specName, util.RandomString(6))
		cpCount := envIntOrDefault(selfHostedControlPlaneCountEnv, defaultSelfHostedCPCount)
		workerCount := envIntOrDefault(selfHostedWorkerCountEnv, defaultSelfHostedWorkerCount)

		initialPool, cpHostNames, workerHostNames := buildSelfHostedPool(cpCount, workerCount)
		allInitialHosts := append(append([]string(nil), cpHostNames...), workerHostNames...)

		Byf("Creating %d control-plane and %d worker BYO hosts running byoh-hostagent under systemd", cpCount, workerCount)
		hosts.StartWithSystemd(ctx, bootstrapClusterProxy, namespace.Name, initialPool)

		By("Creating the initial workload cluster from the kind bootstrap management cluster")
		clusterctl.ApplyClusterTemplateAndWait(ctx, clusterctl.ApplyClusterTemplateAndWaitInput{
			ClusterProxy: bootstrapClusterProxy,
			ConfigCluster: clusterctl.ConfigClusterInput{
				LogFolder:                filepath.Join(artifactFolder, "clusters", bootstrapClusterProxy.GetName()),
				ClusterctlConfigPath:     clusterctlConfigPath,
				KubeconfigPath:           bootstrapClusterProxy.GetKubeconfigPath(),
				InfrastructureProvider:   clusterctl.DefaultInfrastructureProvider,
				Flavor:                   clusterctl.DefaultFlavor,
				Namespace:                namespace.Name,
				ClusterName:              clusterName,
				KubernetesVersion:        e2eConfig.MustGetVariable(KubernetesVersion),
				ControlPlaneMachineCount: ptr.To(int64(cpCount)),
				WorkerMachineCount:       ptr.To(int64(workerCount)),
			},
			WaitForClusterIntervals:      e2eConfig.GetIntervals(specName, "wait-cluster"),
			WaitForControlPlaneIntervals: e2eConfig.GetIntervals(specName, "wait-control-plane"),
			WaitForMachineDeployments:    e2eConfig.GetIntervals(specName, "wait-worker-nodes"),
		}, clusterResources)

		workloadProxy = bootstrapClusterProxy.GetWorkloadCluster(ctx, namespace.Name, clusterName)
		cleanupCtx := context.WithoutCancel(ctx)
		DeferCleanup(func() {
			if workloadProxy != nil {
				workloadProxy.Dispose(cleanupCtx)
			}
		})

		By("Recording pre-move Node, kubelet, client certificate, and etcd member state")
		preMoveStates := captureAllHostStates(ctx, hosts, workloadProxy, allInitialHosts)
		preMoveEtcdMembers := getEtcdMemberIDs(ctx, hosts.dockerClient, cpHostNames[0])

		By("Initializing CAPI and BYOH providers on the workload cluster and moving management objects")
		moveClusterToSelfHosted(ctx, specName, hosts, workloadProxy, namespace.Name, allInitialHosts)
		movedToSelfHosted = true

		By("Re-registering all host agents against the self-hosted cluster and verifying safe adoption")
		reregisterAndVerifyAdoption(
			ctx, specName, hosts, workloadProxy, namespace.Name, clusterName,
			allInitialHosts, cpHostNames[0], preMoveStates, preMoveEtcdMembers,
		)

		By("Pausing the kind bootstrap cluster containers")
		pausedIDs := kindContainers(ctx, hosts.dockerClient, clusterConName)
		unpauseKind = func() {
			if !kindPaused {
				return
			}
			for _, id := range pausedIDs {
				_ = hosts.dockerClient.ContainerUnpause(cleanupCtx, id)
			}
			kindPaused = false
		}
		DeferCleanup(unpauseKind)
		for _, id := range pausedIDs {
			Expect(hosts.dockerClient.ContainerPause(ctx, id)).To(Succeed())
		}
		kindPaused = true

		By("Verifying the ByoHost webhook rejects normal deletion of an attached ByoHost")
		verifyAttachedByoHostDeletionRejected(ctx, workloadProxy, namespace.Name, workerHostNames[0])

		By("Running Day-2 worker scale-up and scale-down on the self-hosted cluster while kind is paused")
		spareWorkerName := fmt.Sprintf("byohost-%s", util.RandomString(6))
		freeWorkerName, activeWorkerName := verifySelfHostedDay2Scale(
			ctx, specName, hosts, workloadProxy, namespace.Name, clusterName, spareWorkerName, workerCount,
		)

		By("Verifying a ByoMachine with spec.providerID does not claim a free ByoHost")
		verifyProviderIDDoesNotClaimFreeHost(ctx, workloadProxy, namespace.Name, clusterName, freeWorkerName)

		By("Restarting a worker host container and verifying the node is preserved without re-bootstrapping")
		verifyHostRestartPreservesNode(ctx, specName, hosts, workloadProxy, namespace.Name, activeWorkerName)

		By("Verifying a pre-provisioned host with a mismatched CA is rejected with HostAlreadyProvisioned")
		verifyMismatchedCARejectsHost(ctx, specName, hosts, workloadProxy, namespace.Name, clusterName, freeWorkerName, workerCount)
	})

	JustAfterEach(func() {
		if CurrentSpecReport().Failed() {
			if movedToSelfHosted && workloadProxy != nil {
				ShowInfo(workloadProxy.GetKubeconfigPath(), nil)
			} else if !kindPaused {
				ShowInfo(bootstrapClusterProxy.GetKubeconfigPath(), nil)
			}
			hosts.DumpSystemdAgentLogs(ctx)
		}
	})

	AfterEach(func() {
		if unpauseKind != nil {
			unpauseKind()
		}
		if movedToSelfHosted && workloadProxy != nil {
			dumpSelfHostedAndCleanupBootstrapNamespace(ctx, specName, workloadProxy, bootstrapClusterProxy, artifactFolder, namespace, cancelWatches, skipCleanup)
			return
		}
		dumpSpecResourcesAndCleanup(ctx, specName, bootstrapClusterProxy, artifactFolder, namespace, cancelWatches, clusterResources.Cluster, e2eConfig.GetIntervals, skipCleanup)
	})
})

func envIntOrDefault(name string, defaultVal int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return defaultVal
	}
	v, err := strconv.Atoi(raw)
	Expect(err).NotTo(HaveOccurred(), "invalid integer in %s=%q", name, raw)
	Expect(v).To(BeNumerically(">=", 1), "%s must be >= 1, got %d", name, v)
	return v
}

func buildSelfHostedPool(cpCount, workerCount int) (pool []byoHost, cpNames, workerNames []string) {
	for range cpCount {
		name := fmt.Sprintf("byohost-%s", util.RandomString(6))
		cpNames = append(cpNames, name)
		pool = append(pool, byoHost{Name: name, Role: controlPlaneRole})
	}
	for range workerCount {
		name := fmt.Sprintf("byohost-%s", util.RandomString(6))
		workerNames = append(workerNames, name)
		pool = append(pool, byoHost{Name: name, Role: workerRole})
	}
	return pool, cpNames, workerNames
}

func captureAllHostStates(ctx context.Context, hosts *byoHosts, workloadProxy framework.ClusterProxy, hostNames []string) map[string]hostNodeState {
	states := make(map[string]hostNodeState, len(hostNames))
	workloadClient := workloadProxy.GetClient()
	for _, hostName := range hostNames {
		states[hostName] = captureHostNodeState(ctx, hosts.dockerClient, workloadClient, hostName)
	}
	return states
}

func moveClusterToSelfHosted(ctx context.Context, specName string, hosts *byoHosts, workloadProxy framework.ClusterProxy, namespace string, allHostNames []string) {
	hosts.LoadImageIntoHosts(ctx, controllerImage(), allHostNames)

	targetNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
	err := workloadProxy.GetClient().Create(ctx, targetNS)
	Expect(ctrlclient.IgnoreAlreadyExists(err)).NotTo(HaveOccurred())

	clusterctl.InitManagementClusterAndWatchControllerLogs(ctx, clusterctl.InitManagementClusterAndWatchControllerLogsInput{
		ClusterProxy:            workloadProxy,
		ClusterctlConfigPath:    clusterctlConfigPath,
		InfrastructureProviders: e2eConfig.InfrastructureProviders(),
		LogFolder:               filepath.Join(artifactFolder, "clusters", workloadProxy.GetName()),
	}, e2eConfig.GetIntervals(specName, "wait-controllers")...)

	clusterctl.Move(ctx, clusterctl.MoveInput{
		LogFolder:            filepath.Join(artifactFolder, "clusters", "bootstrap-logs"),
		ClusterctlConfigPath: clusterctlConfigPath,
		FromKubeconfigPath:   bootstrapClusterProxy.GetKubeconfigPath(),
		ToKubeconfigPath:     workloadProxy.GetKubeconfigPath(),
		Namespace:            namespace,
	})
}

func reregisterAndVerifyAdoption(
	ctx context.Context,
	specName string,
	hosts *byoHosts,
	workloadProxy framework.ClusterProxy,
	namespace, clusterName string,
	allHostNames []string,
	controlPlaneHost string,
	preMoveStates map[string]hostNodeState,
	preMoveEtcdMembers map[string]string,
) {

	sinceByHost := make(map[string]string, len(allHostNames))
	for _, hostName := range allHostNames {
		sinceByHost[hostName] = containerUTCTimestamp(ctx, hosts.dockerClient, hostName)
		hosts.ReRegisterSystemdAgent(ctx, workloadProxy, namespace, hostName)
	}

	workloadClient := workloadProxy.GetClient()
	intervals := e2eConfig.GetIntervals(specName, "wait-nodes-ready")
	for _, hostName := range allHostNames {
		waitForAdoptedHost(ctx, workloadClient, namespace, clusterName, hostName, intervals)
	}

	for _, hostName := range allHostNames {
		postState := captureHostNodeState(ctx, hosts.dockerClient, workloadClient, hostName)
		preState := preMoveStates[hostName]
		Expect(postState.NodeUID).To(Equal(preState.NodeUID), "Node UID changed for %s after move", hostName)
		Expect(postState.NodeCreationTimestamp).To(Equal(preState.NodeCreationTimestamp), "Node CreationTimestamp changed for %s after move", hostName)
		Expect(postState.ProviderID).To(Equal(preState.ProviderID), "Node ProviderID changed for %s after move", hostName)
		Expect(postState.KubeletActiveEnterTimestamp).To(Equal(preState.KubeletActiveEnterTimestamp), "kubelet restarted on %s after move", hostName)
		Expect(postState.KubeletClientCertTarget).To(Equal(preState.KubeletClientCertTarget), "kubelet client cert changed on %s after move", hostName)

		journal := agentJournalSince(ctx, hosts.dockerClient, hostName, sinceByHost[hostName])
		Expect(journal).To(ContainSubstring(hostAgentAdoptLogMessage), "expected adoption log on %s after move", hostName)
		Expect(journal).NotTo(ContainSubstring("kubeadm"), "unexpected kubeadm execution on %s after move", hostName)
	}

	postMoveEtcdMembers := getEtcdMemberIDs(ctx, hosts.dockerClient, controlPlaneHost)
	Expect(postMoveEtcdMembers).To(Equal(preMoveEtcdMembers), "etcd member IDs changed after move")
}

func waitForAdoptedHost(ctx context.Context, workloadClient ctrlclient.Client, namespace, clusterName, hostName string, intervals []any) {
	hostKey := k8stypes.NamespacedName{Namespace: namespace, Name: hostName}
	Eventually(func(g Gomega) {
		byoHost := &infrastructurev1beta1.ByoHost{}
		g.Expect(workloadClient.Get(ctx, hostKey, byoHost)).To(Succeed())
		g.Expect(byoHost.Spec.ByoMachineRef).NotTo(BeNil(), "ByoHost %s is not attached after move", hostKey)
		g.Expect(v1beta1conditions.IsTrue(byoHost, infrastructurev1beta1.K8sNodeBootstrapSucceeded)).To(BeTrue(),
			"ByoHost %s K8sNodeBootstrapSucceeded is not True", hostKey)

		byoMachine := &infrastructurev1beta1.ByoMachine{}
		bmKey := k8stypes.NamespacedName{Namespace: namespace, Name: byoHost.Spec.ByoMachineRef.Name}
		g.Expect(workloadClient.Get(ctx, bmKey, byoMachine)).To(Succeed())
		g.Expect(byoMachine.UID).To(Equal(byoHost.Spec.ByoMachineRef.UID), "ByoHost %s ByoMachineRef.UID not updated to moved ByoMachine UID", hostKey)
		g.Expect(byoMachine.Labels).To(HaveKeyWithValue(clusterv1.ClusterNameLabel, clusterName))
		g.Expect(byoMachine.Status.Ready).To(BeTrue(), "ByoMachine %s is not Ready after move", bmKey)
	}, intervals...).Should(Succeed())
}

func verifyAttachedByoHostDeletionRejected(ctx context.Context, workloadProxy framework.ClusterProxy, namespace, hostName string) {
	workloadClient := workloadProxy.GetClient()
	byoHost := &infrastructurev1beta1.ByoHost{}
	Expect(workloadClient.Get(ctx, k8stypes.NamespacedName{Namespace: namespace, Name: hostName}, byoHost)).To(Succeed())
	Expect(byoHost.Spec.ByoMachineRef).NotTo(BeNil())

	err := workloadClient.Delete(ctx, byoHost)
	Expect(err).To(HaveOccurred(), "expected webhook to reject deletion of attached ByoHost %s", hostName)
	Expect(err.Error()).To(ContainSubstring("cannot delete ByoHost " + hostName + " while it is attached to ByoMachine"))
}

func verifySelfHostedDay2Scale(
	ctx context.Context,
	specName string,
	hosts *byoHosts,
	workloadProxy framework.ClusterProxy,
	namespace, clusterName, spareWorkerName string,
	workerCount int,
) (freeWorkerName, activeWorkerName string) {

	hosts.AddWithSystemd(ctx, workloadProxy, namespace, false, byoHost{Name: spareWorkerName, Role: workerRole})

	workloadClient := workloadProxy.GetClient()
	cluster := &clusterv1.Cluster{}
	Expect(workloadClient.Get(ctx, k8stypes.NamespacedName{Namespace: namespace, Name: clusterName}, cluster)).To(Succeed())

	mdList := framework.GetMachineDeploymentsByCluster(ctx, framework.GetMachineDeploymentsByClusterInput{
		Lister:      workloadClient,
		ClusterName: clusterName,
		Namespace:   namespace,
	})
	Expect(mdList).To(HaveLen(1))
	md := mdList[0]

	scaleUpReplicas := int32(workerCount + 1) //nolint:gosec
	framework.ScaleAndWaitMachineDeployment(ctx, framework.ScaleAndWaitMachineDeploymentInput{
		ClusterProxy:              workloadProxy,
		Cluster:                   cluster,
		MachineDeployment:         md,
		Replicas:                  scaleUpReplicas,
		WaitForMachineDeployments: e2eConfig.GetIntervals(specName, "wait-worker-nodes"),
	})

	// Load the local controller image into the newly joined worker so that if scale-down drains
	// the node currently running byoh-controller-manager, it can reschedule here without ImagePullBackOff.
	hosts.LoadImageIntoHosts(ctx, controllerImage(), []string{spareWorkerName})

	scaleDownReplicas := int32(workerCount) //nolint:gosec
	framework.ScaleAndWaitMachineDeployment(ctx, framework.ScaleAndWaitMachineDeploymentInput{
		ClusterProxy:              workloadProxy,
		Cluster:                   cluster,
		MachineDeployment:         md,
		Replicas:                  scaleDownReplicas,
		WaitForMachineDeployments: e2eConfig.GetIntervals(specName, "wait-worker-nodes"),
	})

	Eventually(func(g Gomega) {
		byoHostList := &infrastructurev1beta1.ByoHostList{}
		g.Expect(workloadClient.List(ctx, byoHostList, ctrlclient.InNamespace(namespace), ctrlclient.MatchingLabels{"role": string(workerRole)})).To(Succeed())

		freeWorkerName = ""
		activeWorkerName = ""
		for i := range byoHostList.Items {
			bh := &byoHostList.Items[i]
			if bh.Spec.ByoMachineRef == nil && bh.Status.LastReset != nil {
				freeWorkerName = bh.Name
			} else if bh.Spec.ByoMachineRef != nil {
				activeWorkerName = bh.Name
			}
		}
		g.Expect(freeWorkerName).NotTo(BeEmpty(), "expected one reset and detached worker ByoHost after scale-down")
		g.Expect(activeWorkerName).NotTo(BeEmpty(), "expected at least one active worker ByoHost after scale-down")
	}, e2eConfig.GetIntervals(specName, "wait-worker-nodes")...).Should(Succeed())

	return freeWorkerName, activeWorkerName
}

func verifyProviderIDDoesNotClaimFreeHost(ctx context.Context, workloadProxy framework.ClusterProxy, namespace, clusterName, freeWorkerName string) {
	workloadClient := workloadProxy.GetClient()
	suffix := util.RandomString(6)
	secretName := "guardrail-bootstrap-" + suffix
	machineName := "guardrail-machine-" + suffix
	byoMachineName := "guardrail-byomachine-" + suffix

	bootstrapSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: namespace},
		Data:       map[string][]byte{"value": []byte("#cloud-config\n")},
	}
	Expect(workloadClient.Create(ctx, bootstrapSecret)).To(Succeed())
	DeferCleanup(func() {
		_ = workloadClient.Delete(context.WithoutCancel(ctx), bootstrapSecret)
	})

	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      machineName,
			Namespace: namespace,
			Labels:    map[string]string{clusterv1.ClusterNameLabel: clusterName},
		},
		Spec: clusterv1.MachineSpec{
			ClusterName: clusterName,
			Bootstrap: clusterv1.Bootstrap{
				DataSecretName: ptr.To(secretName),
			},
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: infrastructurev1beta1.GroupVersion.Group,
				Kind:     "ByoMachine",
				Name:     byoMachineName,
			},
		},
	}
	Expect(workloadClient.Create(ctx, machine)).To(Succeed())
	DeferCleanup(func() {
		_ = workloadClient.Delete(context.WithoutCancel(ctx), machine)
	})

	byoMachine := &infrastructurev1beta1.ByoMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      byoMachineName,
			Namespace: namespace,
			Labels:    map[string]string{clusterv1.ClusterNameLabel: clusterName},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: clusterv1.GroupVersion.String(),
					Kind:       "Machine",
					Name:       machine.Name,
					UID:        machine.UID,
				},
			},
		},
		Spec: infrastructurev1beta1.ByoMachineSpec{
			ProviderID: "byoh://missing-moved-host/abc123",
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"role": string(workerRole)},
			},
		},
	}
	Expect(workloadClient.Create(ctx, byoMachine)).To(Succeed())
	DeferCleanup(func() {
		_ = workloadClient.Delete(context.WithoutCancel(ctx), byoMachine)
	})

	bmKey := k8stypes.NamespacedName{Namespace: namespace, Name: byoMachineName}
	Eventually(func(g Gomega) {
		current := &infrastructurev1beta1.ByoMachine{}
		g.Expect(workloadClient.Get(ctx, bmKey, current)).To(Succeed())
		g.Expect(current.Finalizers).To(ContainElement(infrastructurev1beta1.MachineFinalizer))
	}, "1m", "1s").Should(Succeed())

	freeHostKey := k8stypes.NamespacedName{Namespace: namespace, Name: freeWorkerName}
	Consistently(func(g Gomega) {
		bh := &infrastructurev1beta1.ByoHost{}
		g.Expect(workloadClient.Get(ctx, freeHostKey, bh)).To(Succeed())
		g.Expect(bh.Spec.ByoMachineRef).To(BeNil(), "free ByoHost %s must not be claimed by ByoMachine with spec.providerID", freeWorkerName)
	}, providerIDGuardrailCheckPeriod, time.Second).Should(Succeed())

	Expect(workloadClient.Delete(ctx, machine)).To(Succeed())
	Expect(workloadClient.Delete(ctx, byoMachine)).To(Succeed())
	Eventually(func() bool {
		err := workloadClient.Get(ctx, bmKey, &infrastructurev1beta1.ByoMachine{})
		return apierrors.IsNotFound(err)
	}, "1m", "1s").Should(BeTrue())
}

func verifyHostRestartPreservesNode(ctx context.Context, specName string, hosts *byoHosts, workloadProxy framework.ClusterProxy, namespace, workerHostName string) {
	workloadClient := workloadProxy.GetClient()
	preRestart := captureHostNodeState(ctx, hosts.dockerClient, workloadClient, workerHostName)
	beforeRestart := containerUTCTimestamp(ctx, hosts.dockerClient, workerHostName)

	Expect(hosts.dockerClient.ContainerRestart(ctx, workerHostName, container.StopOptions{})).To(Succeed())

	runner := ByoHostRunner{
		Context:      ctx,
		ByoHostName:  workerHostName,
		DockerClient: hosts.dockerClient,
	}
	runner.waitForSystemd(workerHostName)

	Eventually(func() (string, error) {
		out, _, err := execInContainer(ctx, hosts.dockerClient, workerHostName, []string{systemctlCmd, "is-active", hostAgentSystemdServiceName})
		return strings.TrimSpace(out), err
	}, "2m", "2s").Should(Equal("active"), "byoh-hostagent.service did not become active after restarting %s", workerHostName)

	nodeKey := k8stypes.NamespacedName{Name: workerHostName}
	Eventually(func(g Gomega) {
		node := &corev1.Node{}
		g.Expect(workloadClient.Get(ctx, nodeKey, node)).To(Succeed())
		var ready bool
		for _, cond := range node.Status.Conditions {
			if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
				ready = true
				break
			}
		}
		g.Expect(ready).To(BeTrue(), "Node %s did not return to Ready after restart", workerHostName)
	}, e2eConfig.GetIntervals(specName, "wait-nodes-ready")...).Should(Succeed())

	// Wait for management controller Deployments (which may have been scheduled on the restarted worker)
	// to become ready again so subsequent webhook-backed API calls do not fail with connection refused.
	controllerNamespaces := []string{
		"byoh-system",
		"capi-system",
		"capi-kubeadm-bootstrap-system",
		"capi-kubeadm-control-plane-system",
		"cert-manager",
	}
	Eventually(func(g Gomega) {
		for _, ns := range controllerNamespaces {
			var deployments appsv1.DeploymentList
			g.Expect(workloadClient.List(ctx, &deployments, ctrlclient.InNamespace(ns))).To(Succeed())
			for i := range deployments.Items {
				dep := &deployments.Items[i]
				if dep.Spec.Replicas == nil || *dep.Spec.Replicas == 0 {
					continue
				}
				g.Expect(dep.Status.ReadyReplicas).To(BeNumerically(">=", *dep.Spec.Replicas),
					"Deployment %s/%s is not ready after worker restart (%d/%d)",
					dep.Namespace, dep.Name, dep.Status.ReadyReplicas, *dep.Spec.Replicas)
			}
		}
	}, e2eConfig.GetIntervals(specName, "wait-controllers")...).Should(Succeed())

	postRestart := captureHostNodeState(ctx, hosts.dockerClient, workloadClient, workerHostName)
	Expect(postRestart.NodeUID).To(Equal(preRestart.NodeUID), "Node UID changed after restarting %s", workerHostName)
	Expect(postRestart.NodeCreationTimestamp).To(Equal(preRestart.NodeCreationTimestamp), "Node CreationTimestamp changed after restarting %s", workerHostName)
	Expect(postRestart.ProviderID).To(Equal(preRestart.ProviderID), "Node ProviderID changed after restarting %s", workerHostName)
	Expect(postRestart.KubeletClientCertTarget).To(Equal(preRestart.KubeletClientCertTarget), "kubelet client cert changed after restarting %s", workerHostName)

	byoHost := &infrastructurev1beta1.ByoHost{}
	Expect(workloadClient.Get(ctx, k8stypes.NamespacedName{Namespace: namespace, Name: workerHostName}, byoHost)).To(Succeed())
	Expect(byoHost.Spec.ByoMachineRef).NotTo(BeNil())
	Expect(v1beta1conditions.IsTrue(byoHost, infrastructurev1beta1.K8sNodeBootstrapSucceeded)).To(BeTrue())

	journal := agentJournalSince(ctx, hosts.dockerClient, workerHostName, beforeRestart)
	Expect(journal).NotTo(ContainSubstring("kubeadm"), "unexpected kubeadm execution on %s after container restart", workerHostName)
}

func verifyMismatchedCARejectsHost(
	ctx context.Context,
	specName string,
	hosts *byoHosts,
	workloadProxy framework.ClusterProxy,
	namespace, clusterName, freeWorkerName string,
	workerCount int,
) {

	Expect(writeMismatchedKubeletFiles(ctx, hosts.dockerClient, freeWorkerName)).To(Succeed())
	beforeMismatch := containerUTCTimestamp(ctx, hosts.dockerClient, freeWorkerName)

	workloadClient := workloadProxy.GetClient()
	Eventually(func(g Gomega) {
		mdList := framework.GetMachineDeploymentsByCluster(ctx, framework.GetMachineDeploymentsByClusterInput{
			Lister:      workloadClient,
			ClusterName: clusterName,
			Namespace:   namespace,
		})
		g.Expect(mdList).To(HaveLen(1))
		md := mdList[0]

		patchHelper, err := v1beta1patch.NewHelper(md, workloadClient)
		g.Expect(err).NotTo(HaveOccurred())
		md.Spec.Replicas = ptr.To(int32(workerCount + 1)) //nolint:gosec
		g.Expect(patchHelper.Patch(ctx, md)).To(Succeed())
	}, "2m", "2s").Should(Succeed())

	hostKey := k8stypes.NamespacedName{Namespace: namespace, Name: freeWorkerName}
	Eventually(func(g Gomega) {
		bh := &infrastructurev1beta1.ByoHost{}
		g.Expect(workloadClient.Get(ctx, hostKey, bh)).To(Succeed())
		g.Expect(bh.Spec.ByoMachineRef).NotTo(BeNil(), "free ByoHost %s was not attached for CA mismatch check", freeWorkerName)

		cond := v1beta1conditions.Get(bh, infrastructurev1beta1.K8sNodeBootstrapSucceeded)
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Status).To(Equal(corev1.ConditionFalse))
		g.Expect(cond.Reason).To(Equal(infrastructurev1beta1.HostAlreadyProvisionedReason))
	}, e2eConfig.GetIntervals(specName, "wait-worker-nodes")...).Should(Succeed())

	journal := agentJournalSince(ctx, hosts.dockerClient, freeWorkerName, beforeMismatch)
	Expect(journal).To(ContainSubstring(hostAgentRejectCAMismatchLogMsg), "expected CA mismatch refusal log on %s", freeWorkerName)
	Expect(journal).NotTo(ContainSubstring("kubeadm"), "unexpected kubeadm execution on %s despite CA mismatch", freeWorkerName)
}

func dumpSelfHostedAndCleanupBootstrapNamespace(
	ctx context.Context,
	specName string,
	workloadProxy, bootstrapProxy framework.ClusterProxy,
	artifactFolder string,
	namespace *corev1.Namespace,
	cancelWatches context.CancelFunc,
	skipCleanup bool,
) {

	Byf("Dumping all Cluster API resources from the self-hosted cluster in namespace %q", namespace.Name)
	framework.DumpAllResources(ctx, framework.DumpAllResourcesInput{
		Lister:               workloadProxy.GetClient(),
		KubeConfigPath:       workloadProxy.GetKubeconfigPath(),
		ClusterctlConfigPath: clusterctlConfigPath,
		Namespace:            namespace.Name,
		LogPath:              filepath.Join(artifactFolder, "clusters", workloadProxy.GetName(), "resources"),
	})

	if !skipCleanup {
		Byf("Deleting bootstrap namespace used for hosting the %q test spec", specName)
		framework.DeleteNamespace(ctx, framework.DeleteNamespaceInput{
			Deleter: bootstrapProxy.GetClient(),
			Name:    namespace.Name,
		})
	}
	cancelWatches()
}
