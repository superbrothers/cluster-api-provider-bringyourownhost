// Copyright 2021 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

// nolint: nolintlint,testpackage
package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	dClient "github.com/docker/docker/client"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gexec"
	infrastructurev1beta1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/test/e2e"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/test/utils/crds"
	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientset "k8s.io/client-go/kubernetes"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

var (
	pathToHostAgentBinary string
	kubeconfigFile        *os.File
	k8sClient             client.Client
	clientSet             clientset.Interface
	tmpFilePrefix         = "kubeconfigFile-"
	defaultByoMachineName = "my-byomachine"
	// logDir has the files of the logs of the agent and of the commands in the
	// containers, which BeforeSuite creates for this run, as the tests of
	// other working trees on the same machine may run at the same time.
	logDir                 string
	agentLogFile           string
	execLogFile            string
	fakeBootstrapSecret    = "fake-bootstrap-secret"
	fakeInstallationSecret = "fake-installation-secret"
	testEnv                *envtest.Environment
	dockerClient           *dClient.Client
)

func TestHostAgent(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Agent Suite")
}

func getKubeConfig() *os.File {
	return kubeconfigFile
}

func setKubeConfig(kubeConfig *os.File) {
	kubeconfigFile = kubeConfig
}

var _ = BeforeSuite(func() {
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))
	capiCoreCRDs, err := crds.ClusterAPICoreDir()
	Expect(err).NotTo(HaveOccurred())
	capiKubeadmBootstrapCRDs, err := crds.ClusterAPIKubeadmBootstrapDir()
	Expect(err).NotTo(HaveOccurred())
	testEnv = &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join("..", "config", "crd", "bases"),
			capiCoreCRDs,
			capiKubeadmBootstrapCRDs,
		},

		ErrorIfCRDPathMissing: true,
	}

	cfg, err := testEnv.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(cfg).NotTo(BeNil())

	scheme := runtime.NewScheme()

	err = infrastructurev1beta1.AddToScheme(scheme)
	Expect(err).NotTo(HaveOccurred())

	err = corev1.AddToScheme(scheme)
	Expect(err).NotTo(HaveOccurred())

	err = clusterv1.AddToScheme(scheme)
	Expect(err).NotTo(HaveOccurred())

	err = certv1.AddToScheme(scheme)
	Expect(err).NotTo(HaveOccurred())

	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme})
	Expect(err).NotTo(HaveOccurred())

	clientSet = clientset.NewForConfigOrDie(cfg)

	dockerClient, err = dClient.NewClientWithOpts(dClient.FromEnv, dClient.WithAPIVersionNegotiation())
	Expect(err).NotTo(HaveOccurred())

	pathToHostAgentBinary, err = e2e.BuildHostAgentBinary()
	Expect(err).NotTo(HaveOccurred())

	logDir, err = os.MkdirTemp("", "byoh-agent-test-")
	Expect(err).NotTo(HaveOccurred())
	agentLogFile = filepath.Join(logDir, "agent-integration.log")
	execLogFile = filepath.Join(logDir, "agent-exec.log")

	writeKubeConfig()
})

var _ = AfterSuite(func() {
	gexec.CleanupBuildArtifacts()
	Expect(os.RemoveAll(logDir)).To(Succeed())
	err := os.Remove(getKubeConfig().Name())
	Expect(err).NotTo(HaveOccurred())
	gexec.TerminateAndWait(time.Duration(10) * time.Second)
	err = testEnv.Stop()
	Expect(err).NotTo(HaveOccurred())
})

func writeKubeConfig() {
	kubeConf, err := os.CreateTemp("", tmpFilePrefix)
	Expect(err).NotTo(HaveOccurred())
	setKubeConfig(kubeConf)

	defer func(config *os.File) {
		_ = config.Close()
	}(getKubeConfig())

	user, err := testEnv.ControlPlane.AddUser(envtest.User{
		Name:   "envtest-admin",
		Groups: []string{"system:masters"},
	}, nil)
	Expect(err).NotTo(HaveOccurred())

	kubeConfigData, err := user.KubeConfig()
	Expect(err).NotTo(HaveOccurred())

	_, err = getKubeConfig().Write(kubeConfigData)
	Expect(err).NotTo(HaveOccurred())
}

func setupTestInfra(ctx context.Context, hostname, kubeconfig string, namespace *corev1.Namespace) *e2e.ByoHostRunner {
	byohostRunner := e2e.ByoHostRunner{
		Context:               ctx,
		Namespace:             namespace.Name,
		PathToHostAgentBinary: pathToHostAgentBinary,
		DockerClient:          dockerClient,
		NetworkInterface:      "host",
		ByoHostName:           hostname,
		// The host shares the hostname of this machine on the host network,
		// so the container has a name of its own, as the tests of other
		// working trees on the same machine may run at the same time.
		ContainerName: hostname + "-" + util.RandomString(6),
		Port:          testEnv.ControlPlane.APIServer.Port,
		CommandArgs: map[string]string{
			"--namespace": namespace.Name,
			"-v":          "1",
			// The agent shares the network of this machine, so it does not
			// serve the metrics, whose port the agents of the tests of other
			// working trees may have.
			"--metricsbindaddress": "0",
		},
		KubeconfigFile: kubeconfig,
	}

	return &byohostRunner
}

func cleanup(ctx context.Context, byoHostContainer *container.CreateResponse, namespace *corev1.Namespace, agentLogFile string) {
	err := dockerClient.ContainerStop(ctx, byoHostContainer.ID, container.StopOptions{})
	Expect(err).NotTo(HaveOccurred())

	err = dockerClient.ContainerRemove(ctx, byoHostContainer.ID, container.RemoveOptions{RemoveVolumes: true})
	Expect(err).NotTo(HaveOccurred())

	err = k8sClient.Delete(ctx, namespace)
	Expect(err).NotTo(HaveOccurred(), "failed to delete test namespace")

	_, err = os.Stat(agentLogFile)
	if err == nil {
		err = os.Remove(agentLogFile)
		if err != nil {
			e2e.Showf("error removing log file %s: %v", agentLogFile, err)
		}
	}
}
