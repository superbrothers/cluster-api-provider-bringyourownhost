// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

// nolint: testpackage
package e2e

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	b64 "encoding/base64"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
	. "github.com/onsi/gomega"
	infrastructurev1beta1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/test/builder"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/cluster-api/test/framework"
	v1beta1patch "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/patch"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	hostAgentSystemdBinaryPath      = "/usr/bin/byoh-hostagent"
	hostAgentSystemdUnitDestPath    = "/etc/systemd/system/byoh-hostagent.service"
	hostAgentSystemdEnvPath         = "/etc/default/byoh-hostagent"
	hostAgentSystemdBootstrapPath   = "/etc/byoh-hostagent/bootstrap-kubeconfig"
	hostAgentSystemdServiceName     = "byoh-hostagent.service"
	systemctlCmd                    = "systemctl"
	hostAgentConfigPath             = "/root/.byoh/config"
	kubeletConfPath                 = "/etc/kubernetes/kubelet.conf"
	kubeletClientCertLinkPath       = "/var/lib/kubelet/pki/kubelet-client-current.pem"
	hostAgentAdoptLogMessage        = "host is already provisioned for this cluster; adopting without re-bootstrapping"
	hostAgentRejectCAMismatchLogMsg = "host is already provisioned and does not match the bootstrap secret; refusing to re-bootstrap or reset"
	execFileModePrivate             = 0o600
	execFileModeReadable            = 0o644
)

// hostNodeState captures immutable state of a BYO host before move or restart.
type hostNodeState struct {
	NodeUID                     k8stypes.UID
	NodeCreationTimestamp       metav1.Time
	ProviderID                  string
	KubeletActiveEnterTimestamp string
	KubeletClientCertTarget     string
}

// controllerImage returns the BYOH controller image built for this e2e run.
func controllerImage() string {
	if image := os.Getenv(controllerImageEnv); image != "" {
		return image
	}
	return configControllerImage
}

// execInContainer runs cmd inside containerName and returns stdout, stderr, and
// any execution or non-zero exit error.
func execInContainer(ctx context.Context, dockerClient *client.Client, containerName string, cmd []string) (stdoutStr, stderrStr string, err error) {
	execResp, err := dockerClient.ContainerExecCreate(ctx, containerName, container.ExecOptions{
		AttachStdout: true,
		AttachStderr: true,
		Cmd:          cmd,
	})
	if err != nil {
		return "", "", fmt.Errorf("creating exec in %s: %w", containerName, err)
	}

	attachResp, err := dockerClient.ContainerExecAttach(ctx, execResp.ID, container.ExecStartOptions{})
	if err != nil {
		return "", "", fmt.Errorf("attaching exec in %s: %w", containerName, err)
	}
	defer attachResp.Close()

	var stdout, stderr bytes.Buffer
	if _, copyErr := stdcopy.StdCopy(&stdout, &stderr, attachResp.Reader); copyErr != nil {
		return stdout.String(), stderr.String(), fmt.Errorf("reading exec output in %s: %w", containerName, copyErr)
	}

	inspect, err := dockerClient.ContainerExecInspect(ctx, execResp.ID)
	if err != nil {
		return stdout.String(), stderr.String(), fmt.Errorf("inspecting exec in %s: %w", containerName, err)
	}
	if inspect.ExitCode != 0 {
		return stdout.String(), stderr.String(), fmt.Errorf("command %v in %s exited with code %d: stdout=%q stderr=%q",
			cmd, containerName, inspect.ExitCode, strings.TrimSpace(stdout.String()), strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), stderr.String(), nil
}

// copyBytesToContainer writes data to a temporary file and copies it to
// destPath inside containerName.
func copyBytesToContainer(ctx context.Context, dockerClient *client.Client, containerName, destPath string, data []byte, mode os.FileMode) error {
	dir, err := os.MkdirTemp("", "byoh-e2e-copy-")
	if err != nil {
		return err
	}
	defer func() {
		if removeErr := os.RemoveAll(dir); removeErr != nil {
			Showf("error removing %s: %v", dir, removeErr)
		}
	}()

	srcPath := filepath.Join(dir, filepath.Base(destPath))
	if writeErr := os.WriteFile(srcPath, data, mode); writeErr != nil {
		return writeErr
	}
	return copyToContainer(ctx, dockerClient, cpConfig{
		sourcePath: srcPath,
		destPath:   destPath,
		container:  containerName,
	})
}

// loadDockerImageIntoContainer streams imageName from the host Docker daemon
// into containerd (k8s.io namespace) inside containerName.
func loadDockerImageIntoContainer(ctx context.Context, dockerClient *client.Client, containerName, imageName string) error {
	imgReader, err := dockerClient.ImageSave(ctx, []string{imageName})
	if err != nil {
		return fmt.Errorf("saving docker image %s: %w", imageName, err)
	}
	defer func() {
		if closeErr := imgReader.Close(); closeErr != nil {
			Showf("error closing image reader for %s: %v", imageName, closeErr)
		}
	}()

	execResp, err := dockerClient.ContainerExecCreate(ctx, containerName, container.ExecOptions{
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		Cmd:          []string{"ctr", "--namespace=k8s.io", "images", "import", "-"},
	})
	if err != nil {
		return fmt.Errorf("creating ctr import exec in %s: %w", containerName, err)
	}

	attachResp, err := dockerClient.ContainerExecAttach(ctx, execResp.ID, container.ExecStartOptions{})
	if err != nil {
		return fmt.Errorf("attaching ctr import exec in %s: %w", containerName, err)
	}
	defer attachResp.Close()

	copyErrCh := make(chan error, 1)
	go func() {
		_, copyErr := io.Copy(attachResp.Conn, imgReader)
		closeErr := attachResp.CloseWrite()
		if copyErr != nil {
			copyErrCh <- copyErr
			return
		}
		copyErrCh <- closeErr
	}()

	var stdout, stderr bytes.Buffer
	_, stdCopyErr := stdcopy.StdCopy(&stdout, &stderr, attachResp.Reader)
	copyErr := <-copyErrCh
	if copyErr != nil {
		return fmt.Errorf("streaming image %s into %s: %w", imageName, containerName, copyErr)
	}
	if stdCopyErr != nil {
		return fmt.Errorf("reading ctr import output in %s: %w", containerName, stdCopyErr)
	}

	inspect, err := dockerClient.ContainerExecInspect(ctx, execResp.ID)
	if err != nil {
		return fmt.Errorf("inspecting ctr import exec in %s: %w", containerName, err)
	}
	if inspect.ExitCode != 0 {
		return fmt.Errorf("ctr images import in %s exited with code %d: stdout=%q stderr=%q",
			containerName, inspect.ExitCode, strings.TrimSpace(stdout.String()), strings.TrimSpace(stderr.String()))
	}
	return nil
}

// generateBootstrapKubeconfigForCluster creates a BootstrapKubeconfig on any
// management cluster proxy (kind or self-hosted) using its active kubeconfig
// context, and returns the generated bootstrap kubeconfig YAML.
func generateBootstrapKubeconfigForCluster(ctx context.Context, clusterProxy framework.ClusterProxy, namespace, hostName string) string {
	cfg, err := clientcmd.LoadFromFile(clusterProxy.GetKubeconfigPath())
	Expect(err).NotTo(HaveOccurred(), "failed to load kubeconfig from %s", clusterProxy.GetKubeconfigPath())

	currentCtx, ok := cfg.Contexts[cfg.CurrentContext]
	Expect(ok).To(BeTrue(), "current context %q not found in kubeconfig", cfg.CurrentContext)
	clusterCfg, ok := cfg.Clusters[currentCtx.Cluster]
	Expect(ok).To(BeTrue(), "cluster %q not found in kubeconfig", currentCtx.Cluster)

	caData := b64.StdEncoding.EncodeToString(clusterCfg.CertificateAuthorityData)
	bootstrapKubeconfigCRD := builder.BootstrapKubeconfig(namespace, hostName+"-").
		WithHostName(hostName).
		WithServer(clusterCfg.Server).
		WithSkipTLSVerify(clusterCfg.InsecureSkipTLSVerify).
		WithCAData(caData).
		Build()
	Expect(clusterProxy.GetClient().Create(ctx, bootstrapKubeconfigCRD)).NotTo(HaveOccurred(), "failed to create BootstrapKubeconfig CRD")

	lookupKey := k8stypes.NamespacedName{
		Name:      bootstrapKubeconfigCRD.Name,
		Namespace: bootstrapKubeconfigCRD.Namespace,
	}
	return waitForBootstrapKubeconfig(ctx, clusterProxy, lookupKey)
}

// rewriteServerForKindNetwork rewrites the server URL in kubeconfigData to the
// kind control-plane container IP on byoHostNetwork so host containers can reach
// the kind API server.
func rewriteServerForKindNetwork(ctx context.Context, dockerClient *client.Client, kindClusterName, kubeconfigData string) []byte {
	listOpt := container.ListOptions{Filters: filters.NewArgs()}
	listOpt.Filters.Add("name", kindClusterName+"-control-plane")
	containers, err := dockerClient.ContainerList(ctx, listOpt)
	Expect(err).NotTo(HaveOccurred())
	Expect(containers).To(HaveLen(1), "expected one kind control-plane container for %s", kindClusterName)

	profile, err := dockerClient.ContainerInspect(ctx, containers[0].ID)
	Expect(err).NotTo(HaveOccurred())
	endpoint, ok := profile.NetworkSettings.Networks[byoHostNetwork]
	Expect(ok).To(BeTrue(), "kind control-plane container is not connected to network %s", byoHostNetwork)

	re := regexp.MustCompile("server:.*")
	return re.ReplaceAll([]byte(kubeconfigData), []byte("server: https://"+endpoint.IPAddress+":6443"))
}

// StartWithSystemd creates host containers running byoh-hostagent as a systemd
// service (using packaging/byoh-hostagent/byoh-hostagent.service), registers
// them against targetProxy, the kind cluster of the hosts, labels them by role,
// and starts the control plane endpoint.
func (h *byoHosts) StartWithSystemd(ctx context.Context, targetProxy framework.ClusterProxy, namespace string, hosts []byoHost) {
	Expect(h.controlPlaneEndpointIP).To(BeEmpty(), "the hosts are already started")
	var controlPlaneHosts []string
	for _, host := range hosts {
		Expect(host.Role).To(BeElementOf(controlPlaneRole, workerRole), "the host %s has an unknown role", host.Name)
		if host.Role == controlPlaneRole {
			controlPlaneHosts = append(controlPlaneHosts, host.Name)
		}
	}
	Expect(controlPlaneHosts).NotTo(BeEmpty(), "no control plane hosts for the control plane endpoint")

	for _, host := range hosts {
		h.startSystemdHost(ctx, targetProxy, namespace, host, true)
	}
	for _, host := range hosts {
		labelByoHostOnCluster(ctx, targetProxy, namespace, host)
	}

	h.startControlPlaneEndpoint(ctx, controlPlaneHosts)
}

// AddWithSystemd creates additional worker host containers running
// byoh-hostagent under systemd and registers them against targetProxy.
func (h *byoHosts) AddWithSystemd(ctx context.Context, targetProxy framework.ClusterProxy, namespace string, rewriteToKind bool, hosts ...byoHost) {
	Expect(h.controlPlaneEndpointIP).NotTo(BeEmpty(), "StartWithSystemd must be called before AddWithSystemd")
	for _, host := range hosts {
		Expect(host.Role).To(Equal(workerRole), "only worker hosts can be added after Start, got %s for %s", host.Role, host.Name)
	}
	for _, host := range hosts {
		h.startSystemdHost(ctx, targetProxy, namespace, host, rewriteToKind)
	}
	for _, host := range hosts {
		labelByoHostOnCluster(ctx, targetProxy, namespace, host)
	}
}

// startSystemdHost creates a Docker host container, installs byoh-hostagent
// and its systemd unit, writes the bootstrap kubeconfig, and enables and starts
// byoh-hostagent.service.
func (h *byoHosts) startSystemdHost(ctx context.Context, targetProxy framework.ClusterProxy, namespace string, host byoHost, rewriteToKind bool) {
	runner := ByoHostRunner{
		Context:          ctx,
		clusterConName:   h.kindClusterName,
		ByoHostName:      host.Name,
		Namespace:        namespace,
		DockerClient:     h.dockerClient,
		NetworkInterface: byoHostNetwork,
	}

	h.hostContainers = append(h.hostContainers, host.Name)
	byohost, err := runner.createDockerContainer()
	Expect(err).NotTo(HaveOccurred())
	Expect(h.dockerClient.ContainerStart(ctx, byohost.ID, container.StartOptions{})).To(Succeed())
	runner.waitForSystemd(byohost.ID)

	h.installSystemdAgentBinary(ctx, byohost.ID)

	unitSourcePath := filepath.Join("..", "..", "packaging", "byoh-hostagent", "byoh-hostagent.service")
	Expect(unitSourcePath).To(BeAnExistingFile(), "byoh-hostagent.service unit file not found")
	Expect(copyToContainer(ctx, h.dockerClient, cpConfig{
		sourcePath: unitSourcePath,
		destPath:   hostAgentSystemdUnitDestPath,
		container:  byohost.ID,
	})).To(Succeed())

	envContent := fmt.Sprintf("BYOH_HOSTAGENT_ARGS=\"--namespace=%s --v=1\"\n", namespace)
	Expect(copyBytesToContainer(ctx, h.dockerClient, byohost.ID, hostAgentSystemdEnvPath, []byte(envContent), execFileModeReadable)).To(Succeed())

	_, _, err = execInContainer(ctx, h.dockerClient, byohost.ID, []string{"mkdir", "-p", filepath.Dir(hostAgentSystemdBootstrapPath)})
	Expect(err).NotTo(HaveOccurred())

	bootstrapData := generateBootstrapKubeconfigForCluster(ctx, targetProxy, namespace, host.Name)
	kubeconfigBytes := []byte(bootstrapData)
	if rewriteToKind {
		kubeconfigBytes = rewriteServerForKindNetwork(ctx, h.dockerClient, h.kindClusterName, bootstrapData)
	}
	Expect(copyBytesToContainer(ctx, h.dockerClient, byohost.ID, hostAgentSystemdBootstrapPath, kubeconfigBytes, execFileModePrivate)).To(Succeed())

	_, _, err = execInContainer(ctx, h.dockerClient, byohost.ID, shellCommand("systemctl daemon-reload && systemctl enable --now "+hostAgentSystemdServiceName))
	Expect(err).NotTo(HaveOccurred())
}

// installSystemdAgentBinary copies the binary of the agent into the host.
func (h *byoHosts) installSystemdAgentBinary(ctx context.Context, containerName string) {
	Expect(copyToContainer(ctx, h.dockerClient, cpConfig{
		sourcePath: h.agentBinary,
		destPath:   hostAgentSystemdBinaryPath,
		container:  containerName,
	})).To(Succeed())
	_, _, err := execInContainer(ctx, h.dockerClient, containerName, []string{"chmod", "0755", hostAgentSystemdBinaryPath})
	Expect(err).NotTo(HaveOccurred())
}

// UpgradeSystemdAgent replaces the binary of the agent on hostName with
// agentBinary and restarts byoh-hostagent.service, as the package does.
func (h *byoHosts) UpgradeSystemdAgent(ctx context.Context, hostName string) {
	_, _, err := execInContainer(ctx, h.dockerClient, hostName, []string{systemctlCmd, "stop", hostAgentSystemdServiceName})
	Expect(err).NotTo(HaveOccurred())
	h.installSystemdAgentBinary(ctx, hostName)
	_, _, err = execInContainer(ctx, h.dockerClient, hostName, []string{systemctlCmd, "start", hostAgentSystemdServiceName})
	Expect(err).NotTo(HaveOccurred())
}

// ReRegisterSystemdAgent stops byoh-hostagent.service on hostName, removes the
// previous host kubeconfig, installs a fresh BootstrapKubeconfig targeting
// targetProxy, and starts byoh-hostagent.service again.
func (h *byoHosts) ReRegisterSystemdAgent(ctx context.Context, targetProxy framework.ClusterProxy, namespace, hostName string) {
	bootstrapData := generateBootstrapKubeconfigForCluster(ctx, targetProxy, namespace, hostName)

	_, _, err := execInContainer(ctx, h.dockerClient, hostName, []string{systemctlCmd, "stop", hostAgentSystemdServiceName})
	Expect(err).NotTo(HaveOccurred())

	_, _, err = execInContainer(ctx, h.dockerClient, hostName, []string{"rm", "-f", hostAgentConfigPath})
	Expect(err).NotTo(HaveOccurred())

	Expect(copyBytesToContainer(ctx, h.dockerClient, hostName, hostAgentSystemdBootstrapPath, []byte(bootstrapData), execFileModePrivate)).To(Succeed())

	_, _, err = execInContainer(ctx, h.dockerClient, hostName, []string{systemctlCmd, "start", hostAgentSystemdServiceName})
	Expect(err).NotTo(HaveOccurred())
}

// LoadImageIntoHosts imports imageName from the host Docker daemon into
// containerd (k8s.io namespace) on each of the given host containers.
func (h *byoHosts) LoadImageIntoHosts(ctx context.Context, imageName string, hostNames []string) {
	for _, hostName := range hostNames {
		Byf("Loading image %s into host container %s", imageName, hostName)
		Expect(loadDockerImageIntoContainer(ctx, h.dockerClient, hostName, imageName)).To(Succeed())
	}
}

// DumpSystemdAgentLogs prints journald logs of byoh-hostagent.service for each
// host container to aid failure debugging.
func (h *byoHosts) DumpSystemdAgentLogs(ctx context.Context) {
	if h == nil {
		return
	}
	for _, hostName := range h.hostContainers {
		out, stderr, err := execInContainer(ctx, h.dockerClient, hostName, []string{"journalctl", "-u", hostAgentSystemdServiceName, "--no-pager"})
		if err != nil {
			Showf("failed to read %s journal from %s: %v (stderr=%s)", hostAgentSystemdServiceName, hostName, err, stderr)
			continue
		}
		Showf("######################Start: %s journal on %s##################", hostAgentSystemdServiceName, hostName)
		Showf("%s", out)
		Showf("######################End: %s journal on %s##################", hostAgentSystemdServiceName, hostName)
	}
}

// labelByoHostOnCluster waits for ByoAdmission to create the ByoHost on
// clusterProxy and sets its role label.
func labelByoHostOnCluster(ctx context.Context, clusterProxy framework.ClusterProxy, namespace string, host byoHost) {
	mgmtClient := clusterProxy.GetClient()
	key := k8stypes.NamespacedName{Namespace: namespace, Name: host.Name}
	Eventually(func() error {
		byoHost := &infrastructurev1beta1.ByoHost{}
		if err := mgmtClient.Get(ctx, key, byoHost); err != nil {
			return err
		}
		patchHelper, err := v1beta1patch.NewHelper(byoHost, mgmtClient)
		if err != nil {
			return err
		}
		if byoHost.Labels == nil {
			byoHost.Labels = map[string]string{}
		}
		byoHost.Labels["role"] = string(host.Role)
		return patchHelper.Patch(ctx, byoHost)
	}, "2m", "1s").Should(Succeed(), "failed to label ByoHost %s", key)
}

// kindContainers returns the container IDs belonging to the given kind cluster.
func kindContainers(ctx context.Context, dockerClient *client.Client, kindClusterName string) []string {
	listOpt := container.ListOptions{Filters: filters.NewArgs()}
	listOpt.Filters.Add("label", "io.x-k8s.kind.cluster="+kindClusterName)
	containers, err := dockerClient.ContainerList(ctx, listOpt)
	Expect(err).NotTo(HaveOccurred())
	Expect(containers).NotTo(BeEmpty(), "no containers found for kind cluster %s", kindClusterName)

	ids := make([]string, 0, len(containers))
	for i := range containers {
		ids = append(ids, containers[i].ID)
	}
	return ids
}

// captureHostNodeState records Node metadata, kubelet start timestamp, and
// kubelet client certificate symlink target for hostName.
func captureHostNodeState(ctx context.Context, dockerClient *client.Client, workloadClient ctrlclient.Client, hostName string) hostNodeState {
	node := &corev1.Node{}
	Expect(workloadClient.Get(ctx, k8stypes.NamespacedName{Name: hostName}, node)).To(Succeed())
	Expect(node.Spec.ProviderID).NotTo(BeEmpty(), "Node %s has empty spec.providerID", hostName)

	kubeletStart, _, err := execInContainer(ctx, dockerClient, hostName, []string{systemctlCmd, "show", "-p", "ActiveEnterTimestamp", "--value", "kubelet"})
	Expect(err).NotTo(HaveOccurred())
	kubeletStart = strings.TrimSpace(kubeletStart)
	Expect(kubeletStart).NotTo(BeEmpty(), "kubelet ActiveEnterTimestamp is empty on %s", hostName)

	certTarget, _, err := execInContainer(ctx, dockerClient, hostName, []string{"readlink", "-f", kubeletClientCertLinkPath})
	Expect(err).NotTo(HaveOccurred())
	certTarget = strings.TrimSpace(certTarget)
	Expect(certTarget).NotTo(BeEmpty(), "kubelet-client-current.pem target is empty on %s", hostName)

	return hostNodeState{
		NodeUID:                     node.UID,
		NodeCreationTimestamp:       node.CreationTimestamp,
		ProviderID:                  node.Spec.ProviderID,
		KubeletActiveEnterTimestamp: kubeletStart,
		KubeletClientCertTarget:     certTarget,
	}
}

// getEtcdMemberIDs queries etcd inside the control-plane host container via
// crictl and returns a map of member name to member ID.
func getEtcdMemberIDs(ctx context.Context, dockerClient *client.Client, controlPlaneHostName string) map[string]string {
	script := `set -eu
etcd_id="$(crictl ps --name '^etcd$' --state running -q | head -n 1)"
test -n "$etcd_id"
crictl exec "$etcd_id" etcdctl \
  --endpoints=https://127.0.0.1:2379 \
  --cacert=/etc/kubernetes/pki/etcd/ca.crt \
  --cert=/etc/kubernetes/pki/etcd/healthcheck-client.crt \
  --key=/etc/kubernetes/pki/etcd/healthcheck-client.key \
  member list -w simple`
	out, _, err := execInContainer(ctx, dockerClient, controlPlaneHostName, shellCommand(script))
	Expect(err).NotTo(HaveOccurred())

	members := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Split(line, ",")
		Expect(len(fields)).To(BeNumerically(">=", 3), "unexpected etcd member list line: %q", line) //nolint:mnd
		memberID := strings.TrimSpace(fields[0])
		memberName := strings.TrimSpace(fields[2])
		Expect(memberID).NotTo(BeEmpty())
		Expect(memberName).NotTo(BeEmpty())
		members[memberName] = memberID
	}
	Expect(members).NotTo(BeEmpty(), "no etcd members found on %s", controlPlaneHostName)
	return members
}

// containerUTCTimestamp returns the current UTC timestamp inside containerName
// formatted for journalctl --since.
func containerUTCTimestamp(ctx context.Context, dockerClient *client.Client, containerName string) string {
	out, _, err := execInContainer(ctx, dockerClient, containerName, []string{"date", "-u", "+%Y-%m-%d %H:%M:%S UTC"})
	Expect(err).NotTo(HaveOccurred())
	return strings.TrimSpace(out)
}

// agentJournalSince returns journald logs of byoh-hostagent.service since the
// given timestamp.
func agentJournalSince(ctx context.Context, dockerClient *client.Client, containerName, since string) string {
	out, _, err := execInContainer(ctx, dockerClient, containerName, []string{"journalctl", "-u", hostAgentSystemdServiceName, "--since", since, "--no-pager"})
	Expect(err).NotTo(HaveOccurred())
	return out
}

// writeMismatchedKubeletFiles writes a kubelet.conf with a freshly generated
// self-signed CA certificate (different from any real cluster CA) and a dummy
// kubelet-client-current.pem into containerName to test HostAlreadyProvisioned
// rejection on CA mismatch.
func writeMismatchedKubeletFiles(ctx context.Context, dockerClient *client.Client, containerName string) error {
	privKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fmt.Errorf("generating mismatched CA key: %w", err)
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "mismatched-cluster-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour), //nolint:mnd
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	derBytes, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &privKey.PublicKey, privKey)
	if err != nil {
		return fmt.Errorf("creating mismatched CA cert: %w", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: derBytes})

	cfg := clientcmdapi.NewConfig()
	cfg.Clusters["mismatched"] = &clientcmdapi.Cluster{
		Server:                   "https://127.0.0.1:6443",
		CertificateAuthorityData: caPEM,
	}
	cfg.AuthInfos["system:node:"+containerName] = &clientcmdapi.AuthInfo{}
	cfg.Contexts["default"] = &clientcmdapi.Context{
		Cluster:  "mismatched",
		AuthInfo: "system:node:" + containerName,
	}
	cfg.CurrentContext = "default"

	kubeconfigBytes, err := clientcmd.Write(*cfg)
	if err != nil {
		return fmt.Errorf("marshaling mismatched kubelet.conf: %w", err)
	}

	if _, _, err := execInContainer(ctx, dockerClient, containerName, []string{
		"mkdir", "-p", filepath.Dir(kubeletConfPath), filepath.Dir(kubeletClientCertLinkPath),
	}); err != nil {
		return err
	}
	if err := copyBytesToContainer(ctx, dockerClient, containerName, kubeletConfPath, kubeconfigBytes, execFileModePrivate); err != nil {
		return err
	}
	return copyBytesToContainer(ctx, dockerClient, containerName, kubeletClientCertLinkPath, caPEM, execFileModePrivate)
}
