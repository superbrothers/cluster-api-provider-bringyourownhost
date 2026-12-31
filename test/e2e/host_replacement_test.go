// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

// nolint: testpackage
package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	infrastructurev1beta1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/test/framework"
	"sigs.k8s.io/cluster-api/test/framework/clusterctl"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("When replacing a BYO Host in a running cluster", func() {

	var (
		ctx              context.Context
		specName         = "host-replacement"
		namespace        *corev1.Namespace
		cancelWatches    context.CancelFunc
		clusterResources *clusterctl.ApplyClusterTemplateAndWaitResult
		hosts            *byoHosts
	)

	BeforeEach(func() {
		ctx = context.TODO()
		Expect(ctx).NotTo(BeNil(), "ctx is required for %s spec", specName)

		Expect(e2eConfig).NotTo(BeNil(), "Invalid argument. e2eConfig can't be nil when calling %s spec", specName)
		Expect(clusterctlConfigPath).To(BeAnExistingFile(), "Invalid argument. clusterctlConfigPath must be an existing file when calling %s spec", specName)
		Expect(bootstrapClusterProxy).NotTo(BeNil(), "Invalid argument. bootstrapClusterProxy can't be nil when calling %s spec", specName)
		Expect(os.MkdirAll(artifactFolder, 0o755)).To(Succeed(), "Invalid argument. artifactFolder can't be created for %s spec", specName)
		Expect(e2eConfig.Variables).To(HaveKey(KubernetesVersion))

		// set up a Namespace where to host objects for this spec and create a watcher for the namespace events.
		namespace, cancelWatches = setupSpecNamespace(ctx, specName, bootstrapClusterProxy, artifactFolder)
		clusterResources = new(clusterctl.ApplyClusterTemplateAndWaitResult)
		hosts = newByoHosts(ctx)
	})

	It("Should replace a worker BYO Host with a newly registered host", func() {
		clusterName := fmt.Sprintf("%s-%s", specName, util.RandomString(6))
		controlPlaneHostName := fmt.Sprintf("byohost-%s", util.RandomString(6))
		oldWorkerHostName := fmt.Sprintf("byohost-%s", util.RandomString(6))
		newWorkerHostName := fmt.Sprintf("byohost-%s", util.RandomString(6))

		By("Creating initial byohost capacity pool containing 1 control plane host and 1 worker host")
		hosts.Start(ctx, namespace.Name, []byoHost{
			{Name: controlPlaneHostName, Role: controlPlaneRole},
			{Name: oldWorkerHostName, Role: workerRole},
		})

		By("Creating a workload cluster with one control plane node and one worker node")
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
				ControlPlaneMachineCount: ptr.To[int64](1),
				WorkerMachineCount:       ptr.To[int64](1),
			},
			WaitForClusterIntervals:      e2eConfig.GetIntervals(specName, "wait-cluster"),
			WaitForControlPlaneIntervals: e2eConfig.GetIntervals(specName, "wait-control-plane"),
			WaitForMachineDeployments:    e2eConfig.GetIntervals(specName, "wait-worker-nodes"),
		}, clusterResources)

		oldWorkerKey := k8stypes.NamespacedName{Name: oldWorkerHostName, Namespace: namespace.Name}
		expectByoHostAttachedToCluster(ctx, oldWorkerKey, clusterName)
		oldWorkerMachine, oldByoMachineUID := machineForByoHost(ctx, oldWorkerKey, clusterName)
		oldWorkerMachineKey := client.ObjectKeyFromObject(oldWorkerMachine)

		By("Registering a new worker BYO Host and labeling it as worker")
		hosts.Add(ctx, namespace.Name, byoHost{Name: newWorkerHostName, Role: workerRole})

		By("Removing the role label from the old worker ByoHost so it is not re-selected after reset")
		unlabelByoHost(ctx, namespace.Name, oldWorkerHostName)

		By("Deleting the worker Machine backed by the old ByoHost")
		Expect(bootstrapClusterProxy.GetClient().Delete(ctx, oldWorkerMachine)).To(Succeed())

		By("Waiting for the old worker Machine to be deleted and the old ByoHost to be reset and detached")
		waitForHostResetAndMachineDeleted(ctx, oldWorkerKey, oldWorkerMachineKey, oldByoMachineUID, e2eConfig.GetIntervals(specName, "wait-worker-nodes"))

		By("Waiting for the MachineDeployment to provision a replacement Machine on the new ByoHost")
		framework.WaitForMachineDeploymentNodesToExist(ctx, framework.WaitForMachineDeploymentNodesToExistInput{
			Lister:            bootstrapClusterProxy.GetClient(),
			Cluster:           clusterResources.Cluster,
			MachineDeployment: clusterResources.MachineDeployments[0],
		}, e2eConfig.GetIntervals(specName, "wait-worker-nodes")...)

		newWorkerKey := k8stypes.NamespacedName{Name: newWorkerHostName, Namespace: namespace.Name}
		waitForReplacementMachineOnHost(ctx, newWorkerKey, clusterName, oldWorkerMachineKey.Name, e2eConfig.GetIntervals(specName, "wait-worker-nodes"))
		expectByoHostAttachedToCluster(ctx, newWorkerKey, clusterName)

		By("Waiting until workload cluster nodes are ready with the replacement host")
		workloadProxy := bootstrapClusterProxy.GetWorkloadCluster(ctx, namespace.Name, clusterResources.Cluster.Name)
		workloadClient := workloadProxy.GetClient()
		framework.WaitForNodesReady(ctx, framework.WaitForNodesReadyInput{
			Lister:            workloadClient,
			KubernetesVersion: e2eConfig.MustGetVariable(KubernetesVersion),
			Count:             int(clusterResources.ExpectedTotalNodes()),
			WaitForNodesReady: e2eConfig.GetIntervals(specName, "wait-nodes-ready"),
		})

		nodes := &corev1.NodeList{}
		Expect(workloadClient.List(ctx, nodes)).To(Succeed())
		var nodeNames []string
		for i := range nodes.Items {
			nodeNames = append(nodeNames, nodes.Items[i].Name)
		}
		Expect(nodeNames).To(ConsistOf(controlPlaneHostName, newWorkerHostName))
	})

	JustAfterEach(func() {
		if CurrentSpecReport().Failed() {
			ShowInfo(bootstrapClusterProxy.GetKubeconfigPath(), hosts.LogFiles())
		}
	})

	AfterEach(func() {
		// Dumps all the resources in the spec namespace, then cleanups the cluster object and the spec namespace itself.
		// The hosts are removed after this.
		dumpSpecResourcesAndCleanup(ctx, specName, bootstrapClusterProxy, artifactFolder, namespace, cancelWatches, clusterResources.Cluster, e2eConfig.GetIntervals, skipCleanup)
	})
})

// machineForByoHost returns the Machine of the cluster backed by the ByoHost
// and the UID of its ByoMachine.
func machineForByoHost(ctx context.Context, byoHostKey k8stypes.NamespacedName, clusterName string) (*clusterv1.Machine, k8stypes.UID) {
	mgmtClient := bootstrapClusterProxy.GetClient()
	byoHost := &infrastructurev1beta1.ByoHost{}
	Expect(mgmtClient.Get(ctx, byoHostKey, byoHost)).To(Succeed())
	Expect(byoHost.Spec.ByoMachineRef).NotTo(BeNil(), "ByoHost %s is not attached to a ByoMachine", byoHostKey)

	machines := framework.GetMachinesByCluster(ctx, framework.GetMachinesByClusterInput{
		Lister:      mgmtClient,
		ClusterName: clusterName,
		Namespace:   byoHostKey.Namespace,
	})
	for i := range machines {
		m := &machines[i]
		if m.Spec.InfrastructureRef.Name == byoHost.Spec.ByoMachineRef.Name {
			Expect(m.Status.NodeRef.IsDefined()).To(BeTrue(), "Machine %s has no node", m.Name)
			Expect(m.Status.NodeRef.Name).To(Equal(byoHostKey.Name))
			return m, byoHost.Spec.ByoMachineRef.UID
		}
	}
	Fail(fmt.Sprintf("Machine for ByoHost %s (ByoMachine %s) not found", byoHostKey, byoHost.Spec.ByoMachineRef.Name))
	return nil, ""
}

// waitForHostResetAndMachineDeleted waits until the deleted Machine is gone and
// its ByoHost has been reset for the old ByoMachine and detached.
func waitForHostResetAndMachineDeleted(ctx context.Context, byoHostKey, machineKey k8stypes.NamespacedName, oldByoMachineUID k8stypes.UID, intervals []any) {
	mgmtClient := bootstrapClusterProxy.GetClient()
	Eventually(func(g Gomega) {
		machine := &clusterv1.Machine{}
		err := mgmtClient.Get(ctx, machineKey, machine)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "old worker Machine %s still exists", machineKey)

		byoHost := &infrastructurev1beta1.ByoHost{}
		g.Expect(mgmtClient.Get(ctx, byoHostKey, byoHost)).To(Succeed())
		// Only the registration ID stays, as the host is still registered.
		g.Expect(byoHost.Spec.RegistrationID).NotTo(BeEmpty())
		g.Expect(byoHost.Spec).To(Equal(infrastructurev1beta1.ByoHostSpec{RegistrationID: byoHost.Spec.RegistrationID}))
		g.Expect(byoHost.Status.LastReset).NotTo(BeNil())
		g.Expect(byoHost.Status.LastReset.ByoMachineUID).To(Equal(oldByoMachineUID))
	}, intervals...).Should(Succeed())
}

// waitForReplacementMachineOnHost waits until a new Running Machine is attached
// to the replacement ByoHost and backed by its Node.
func waitForReplacementMachineOnHost(ctx context.Context, byoHostKey k8stypes.NamespacedName, clusterName, oldMachineName string, intervals []any) {
	mgmtClient := bootstrapClusterProxy.GetClient()
	Eventually(func(g Gomega) {
		byoHost := &infrastructurev1beta1.ByoHost{}
		g.Expect(mgmtClient.Get(ctx, byoHostKey, byoHost)).To(Succeed())
		g.Expect(byoHost.Spec.ByoMachineRef).NotTo(BeNil(), "replacement ByoHost %s is not attached to a ByoMachine", byoHostKey)

		machines := framework.GetMachinesByCluster(ctx, framework.GetMachinesByClusterInput{
			Lister:      mgmtClient,
			ClusterName: clusterName,
			Namespace:   byoHostKey.Namespace,
		})
		var replacement *clusterv1.Machine
		for i := range machines {
			m := &machines[i]
			if m.Spec.InfrastructureRef.Name == byoHost.Spec.ByoMachineRef.Name {
				replacement = m
				break
			}
		}
		g.Expect(replacement).NotTo(BeNil(), "replacement Machine for ByoMachine %s not found", byoHost.Spec.ByoMachineRef.Name)
		g.Expect(replacement.Name).NotTo(Equal(oldMachineName))
		g.Expect(replacement.Status.Phase).To(Equal(string(clusterv1.MachinePhaseRunning)))
		g.Expect(replacement.Status.NodeRef.IsDefined()).To(BeTrue(), "replacement Machine %s has no node", replacement.Name)
		g.Expect(replacement.Status.NodeRef.Name).To(Equal(byoHostKey.Name))
	}, intervals...).Should(Succeed())
}
