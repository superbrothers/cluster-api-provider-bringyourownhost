// Copyright 2021 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

// nolint: nolintlint,testpackage
package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	dockertypes "github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gexec"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/agent/registration"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/agent/version"
	infrastructurev1beta1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/test/builder"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/test/e2e"
	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apimachineryruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	restclient "k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	klog "k8s.io/klog/v2"
	v1beta1conditions "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/conditions"
	v1beta1patch "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/patch"
)

var _ = Describe("Agent", func() {

	Context("When the host is unable to register with the API server", func() {
		var (
			ns               *corev1.Namespace
			ctx              context.Context
			err              error
			hostName         string
			runner           *e2e.ByoHostRunner
			byoHostContainer *container.CreateResponse
		)

		BeforeEach(func() {
			ns = builder.Namespace("testns").Build()
			ctx = context.TODO()
			Expect(k8sClient.Create(context.TODO(), ns)).NotTo(HaveOccurred(), "failed to create test namespace")

			hostName, err = os.Hostname()
			Expect(err).NotTo(HaveOccurred())
			runner = setupTestInfra(ctx, hostName, getKubeConfig().Name(), ns)

			byoHostContainer, err = runner.SetupByoDockerHost()
			Expect(err).NotTo(HaveOccurred())

		})

		AfterEach(func() {
			cleanup(runner.Context, byoHostContainer, ns, agentLogFile)
		})

		It("should not error out if the host already exists", func() {
			// not using the builder method here
			// because builder makes use of GenerateName that generates random names
			// For the below byoHost we need the name to be deterministic
			byoHost := &infrastructurev1beta1.ByoHost{
				TypeMeta: metav1.TypeMeta{
					Kind:       "ByoHost",
					APIVersion: "infrastructure.cluster.x-k8s.io/v1beta1",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      hostName,
					Namespace: ns.Name,
				},
				Spec: infrastructurev1beta1.ByoHostSpec{},
			}
			Expect(k8sClient.Create(context.TODO(), byoHost)).NotTo(HaveOccurred())

			output, _, err := runner.ExecByoDockerHost(byoHostContainer)
			Expect(err).NotTo(HaveOccurred())

			defer output.Close()
			f := e2e.WriteDockerLog(output, agentLogFile)
			defer func() {
				deferredErr := f.Close()
				if deferredErr != nil {
					e2e.Showf("error closing file %s: %v", agentLogFile, deferredErr)
				}
			}()
			Consistently(func() (done bool) {
				_, err := os.Stat(agentLogFile)
				if err == nil {
					data, err := os.ReadFile(agentLogFile)
					if err == nil && strings.Contains(string(data), "\"error\"") {
						return true
					}
				}
				return false
			}).Should(BeFalse())
		})
	})

	Context("When the host agent is able to connect to API Server", func() {

		var (
			ns               *corev1.Namespace
			ctx              context.Context
			hostName         string
			runner           *e2e.ByoHostRunner
			byoHostContainer *container.CreateResponse
			output           dockertypes.HijackedResponse
		)

		BeforeEach(func() {
			ns = builder.Namespace("testns").Build()
			Expect(k8sClient.Create(context.TODO(), ns)).NotTo(HaveOccurred(), "failed to create test namespace")
			ctx = context.TODO()
			var err error
			hostName, err = os.Hostname()
			Expect(err).NotTo(HaveOccurred())

			// Pre-create the ByoHost as ByoAdmission does when approving the
			// initial CSR.
			byoHost := &infrastructurev1beta1.ByoHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      hostName,
					Namespace: ns.Name,
					Labels:    map[string]string{"site": "apac"},
				},
			}
			Expect(k8sClient.Create(ctx, byoHost)).NotTo(HaveOccurred())

			runner = setupTestInfra(ctx, hostName, getKubeConfig().Name(), ns)

			byoHostContainer, err = runner.SetupByoDockerHost()
			Expect(err).NotTo(HaveOccurred())

			output, _, err = runner.ExecByoDockerHost(byoHostContainer)
			Expect(err).NotTo(HaveOccurred())

			// wait until the agent process starts inside the byoh host container
			Eventually(func() bool {
				containerTop, _ := runner.DockerClient.ContainerTop(ctx, byoHostContainer.ID, []string{})
				for _, proc := range containerTop.Processes {
					if strings.Contains(proc[len(containerTop.Titles)-1], "agent") {
						return true
					}

				}
				return false
			}, 60).Should(BeTrue())
		})

		AfterEach(func() {
			cleanup(runner.Context, byoHostContainer, ns, agentLogFile)
		})

		It("should register the BYOHost with the management cluster", func() {
			byoHostLookupKey := types.NamespacedName{Name: hostName, Namespace: ns.Name}
			createdByoHost := &infrastructurev1beta1.ByoHost{}
			Eventually(func() *infrastructurev1beta1.ByoHost {
				err := k8sClient.Get(context.TODO(), byoHostLookupKey, createdByoHost)
				if err != nil {
					return nil
				}
				return createdByoHost
			}).ShouldNot(BeNil())
		})

		It("should preserve the labels on the existing BYOHost", func() {
			byoHostLookupKey := types.NamespacedName{Name: hostName, Namespace: ns.Name}
			createdByoHost := &infrastructurev1beta1.ByoHost{}
			Eventually(func() map[string]string {
				err := k8sClient.Get(context.TODO(), byoHostLookupKey, createdByoHost)
				if err != nil {
					return nil
				}
				return createdByoHost.ObjectMeta.Labels
			}).Should(Equal(map[string]string{"site": "apac"}))
		})

		It("should skip bootstrap kubeconfig flow in default mode", func() {
			defer output.Close()
			f := e2e.WriteDockerLog(output, agentLogFile)
			defer func() {
				deferredErr := f.Close()
				if deferredErr != nil {
					e2e.Showf("error closing file %s: %v", agentLogFile, deferredErr)
				}
			}()

			Consistently(func() (done bool) {
				_, err := os.Stat(agentLogFile)
				if err == nil {
					data, err := os.ReadFile(agentLogFile)
					if err == nil && !strings.Contains(string(data), "initiated bootstrap kubeconfig flow") {
						return true
					}
				}
				return false
			}, time.Second*2).Should(BeTrue())
		})

		It("should only reconcile ByoHost resource that the agent created", func() {
			byoHost := builder.ByoHost(ns.Name, "random-second-host").Build()
			Expect(k8sClient.Create(context.TODO(), byoHost)).NotTo(HaveOccurred(), "failed to create byohost")

			defer output.Close()

			f := e2e.WriteDockerLog(output, agentLogFile)
			defer func() {
				deferredErr := f.Close()
				if deferredErr != nil {
					e2e.Showf("error closing file %s: %v", agentLogFile, deferredErr)
				}
			}()
			Consistently(func() (done bool) {
				_, err := os.Stat(agentLogFile)
				if err == nil {
					data, err := os.ReadFile(agentLogFile)
					if err == nil && strings.Contains(string(data), byoHost.Name) {
						return true
					}
				}
				return false
			}, 10, 1).ShouldNot(BeTrue())
		})

		Context("when the ByoHost is attached, and the bootstrap & installation secrets are assigned", func() {
			var (
				byoMachine *infrastructurev1beta1.ByoMachine
				namespace  types.NamespacedName
			)
			BeforeEach(func() {
				byoMachine = builder.ByoMachine(ns.Name, defaultByoMachineName).Build()
				Expect(k8sClient.Create(ctx, byoMachine)).Should(Succeed())
				byoHost := &infrastructurev1beta1.ByoHost{}
				namespace = types.NamespacedName{Name: hostName, Namespace: ns.Name}
				Eventually(func() (err error) {
					err = k8sClient.Get(ctx, namespace, byoHost)
					return err
				}).Should(BeNil())

				patchHelper, _ := v1beta1patch.NewHelper(byoHost, k8sClient)
				byoHost.Spec.ByoMachineRef = &infrastructurev1beta1.ByoMachineReference{
					Name: byoMachine.Name,
					UID:  byoMachine.UID,
				}

				fakeBootstrapSecret := builder.Secret(ns.Name, fakeBootstrapSecret).Build()
				err := k8sClient.Create(ctx, fakeBootstrapSecret)
				Expect(err).ToNot(HaveOccurred())
				byoHost.Spec.BootstrapSecret = &infrastructurev1beta1.SecretReference{
					Name: fakeBootstrapSecret.Name,
				}

				fakeInstallationSecret := builder.Secret(ns.Name, fakeInstallationSecret).WithData("echo install-k8s").Build()
				err = k8sClient.Create(ctx, fakeInstallationSecret)
				Expect(err).ToNot(HaveOccurred())

				byoHost.Spec.InstallationSecret = &infrastructurev1beta1.SecretReference{
					Name: fakeInstallationSecret.Name,
				}

				Expect(patchHelper.Patch(ctx, byoHost, v1beta1patch.WithStatusObservedGeneration{})).NotTo(HaveOccurred())
			})

			It("should run the script to install k8s components", func() {
				defer output.Close()
				f := e2e.WriteDockerLog(output, agentLogFile)
				defer func() {
					deferredErr := f.Close()
					if deferredErr != nil {
						e2e.Showf("error closing file %s: %v", agentLogFile, deferredErr)
					}
				}()
				updatedByoHost := &infrastructurev1beta1.ByoHost{}
				Eventually(func() (condition corev1.ConditionStatus) {
					err := k8sClient.Get(ctx, namespace, updatedByoHost)
					if err == nil {
						kubeInstallStatus := v1beta1conditions.Get(updatedByoHost, infrastructurev1beta1.K8sComponentsInstallationSucceeded)
						if kubeInstallStatus != nil {
							return kubeInstallStatus.Status
						}
					}
					return corev1.ConditionFalse
				}, 100).Should(Equal(corev1.ConditionTrue)) // installing K8s components is a lengthy operation, setting the timeout to 100s
			})
		})
	})

	Context("When host agent is executed with --version flag", func() {
		var (
			tmpHostAgentBinary string
		)
		BeforeEach(func() {
			date, err := exec.Command("date").Output()
			Expect(err).NotTo(HaveOccurred())

			version.GitMajor = "1"
			version.GitMinor = "2"
			version.GitVersion = "v1.2.3"
			version.GitCommit = "abc"
			version.GitTreeState = "clean"
			version.BuildDate = string(date)

			ldflags := fmt.Sprintf("-X 'github.com/superbrothers/cluster-api-provider-bringyourownhost/agent/version.GitMajor=%s'"+
				"-X 'github.com/superbrothers/cluster-api-provider-bringyourownhost/agent/version.GitMinor=%s'"+
				"-X 'github.com/superbrothers/cluster-api-provider-bringyourownhost/agent/version.GitVersion=%s'"+
				"-X 'github.com/superbrothers/cluster-api-provider-bringyourownhost/agent/version.GitCommit=%s'"+
				"-X 'github.com/superbrothers/cluster-api-provider-bringyourownhost/agent/version.GitTreeState=%s'"+
				"-X 'github.com/superbrothers/cluster-api-provider-bringyourownhost/agent/version.BuildDate=%s'",
				version.GitMajor, version.GitMinor, version.GitVersion, version.GitCommit, version.GitTreeState, version.BuildDate)

			tmpHostAgentBinary, err = gexec.Build("github.com/superbrothers/cluster-api-provider-bringyourownhost/agent", "-ldflags", ldflags)
			Expect(err).NotTo(HaveOccurred())
		})

		AfterEach(func() {
			version.GitMajor = ""
			version.GitMinor = ""
			version.GitVersion = ""
			version.GitCommit = ""
			version.GitTreeState = ""
			version.BuildDate = ""
			tmpHostAgentBinary = ""
		})

		It("Shows the appropriate version of the agent", func() {
			expectedStruct := version.Info{
				Major:        "1",
				Minor:        "2",
				GitVersion:   "v1.2.3",
				GitCommit:    "abc",
				GitTreeState: "clean",
				BuildDate:    version.BuildDate,
				GoVersion:    runtime.Version(),
				Compiler:     runtime.Compiler,
				Platform:     fmt.Sprintf("%s/%s", runtime.GOOS, runtime.GOARCH),
			}
			expected := fmt.Sprintf("byoh-hostagent version: %#v\n", expectedStruct)
			out, err := exec.Command(tmpHostAgentBinary, "--version").Output()
			Expect(err).NotTo(HaveOccurred())
			output := string(out)
			Expect(output).Should(Equal(expected))
		})
	})

	Context("When --version flag is created using 'version.sh' script", func() {
		var (
			tmpHostAgentBinary string
			// versionVars has the values that hack/version.sh passes to the
			// version package, such as GitVersion.
			versionVars map[string]string
			tagged      bool
		)
		BeforeEach(func() {
			root, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
			Expect(err).NotTo(HaveOccurred())
			ldflags, err := exec.Command(strings.TrimSuffix(string(root), "\n") + "/hack/version.sh").Output()
			Expect(err).NotTo(HaveOccurred())

			// The script prints -X 'github.com/.../agent/version.<Name>=<value>'.
			versionVars = map[string]string{}
			for _, m := range regexp.MustCompile(`/agent/version\.(\w+)=([^']*)'`).FindAllStringSubmatch(string(ldflags), -1) {
				versionVars[m[1]] = m[2]
			}
			Expect(versionVars).To(HaveKey("GitVersion"))

			// The script versions a tree without a release tag as v0.0.0.
			tagged = exec.Command("git", "describe", "--tags", "--match", "v[0-9]*").Run() == nil

			tmpHostAgentBinary, err = gexec.Build("github.com/superbrothers/cluster-api-provider-bringyourownhost/agent", "-ldflags", string(ldflags))
			Expect(err).NotTo(HaveOccurred())
		})

		AfterEach(func() {
			tmpHostAgentBinary = ""
			versionVars = nil
		})

		It("should match local generated git values", func() {
			out, err := exec.Command(tmpHostAgentBinary, "--version").Output()
			Expect(err).NotTo(HaveOccurred())

			Expect(out).Should(ContainSubstring(fmt.Sprintf("Major:%q", versionVars["GitMajor"])))
			Expect(out).Should(ContainSubstring(fmt.Sprintf("Minor:%q", versionVars["GitMinor"])))
			Expect(out).Should(ContainSubstring(fmt.Sprintf("GitVersion:%q", versionVars["GitVersion"])))
			Expect(out).Should(ContainSubstring(fmt.Sprintf("GitCommit:%q", versionVars["GitCommit"])))
			Expect(out).Should(ContainSubstring(fmt.Sprintf("GitTreeState:%q", versionVars["GitTreeState"])))

			if tagged {
				Expect(versionVars["GitVersion"]).To(HavePrefix(fmt.Sprintf("v%s.%s.", versionVars["GitMajor"], versionVars["GitMinor"])))
			} else {
				Expect(versionVars["GitVersion"]).To(MatchRegexp(`^v0\.0\.0-[0-9a-f]{14}(-dirty)?$`))
				Expect(versionVars["GitMajor"]).To(Equal("0"))
				Expect(versionVars["GitMinor"]).To(Equal("0"))
			}
		})
	})

	Context("When the host agent is executed with --skip-installation flag", func() {
		var (
			ns               *corev1.Namespace
			ctx              context.Context
			err              error
			hostName         string
			runner           *e2e.ByoHostRunner
			byoHostContainer *container.CreateResponse
		)

		BeforeEach(func() {
			ns = builder.Namespace("testns").Build()
			ctx = context.TODO()
			Expect(k8sClient.Create(context.TODO(), ns)).NotTo(HaveOccurred(), "failed to create test namespace")

			hostName, err = os.Hostname()
			Expect(err).NotTo(HaveOccurred())

			byoHost := &infrastructurev1beta1.ByoHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      hostName,
					Namespace: ns.Name,
				},
			}
			Expect(k8sClient.Create(ctx, byoHost)).NotTo(HaveOccurred())

			runner = setupTestInfra(ctx, hostName, getKubeConfig().Name(), ns)

			byoHostContainer, err = runner.SetupByoDockerHost()
			Expect(err).NotTo(HaveOccurred())

		})

		AfterEach(func() {
			cleanup(runner.Context, byoHostContainer, ns, agentLogFile)
		})

		It("should skip installation of k8s components", func() {
			runner.CommandArgs["--skip-installation"] = ""
			output, _, err := runner.ExecByoDockerHost(byoHostContainer)
			Expect(err).NotTo(HaveOccurred())

			defer output.Close()
			f := e2e.WriteDockerLog(output, agentLogFile)
			defer func() {
				deferredErr := f.Close()
				if deferredErr != nil {
					e2e.Showf("error closing file %s: %v", agentLogFile, deferredErr)
				}
			}()
			Eventually(func() (done bool) {
				_, err := os.Stat(agentLogFile)
				if err == nil {
					data, err := os.ReadFile(agentLogFile)
					if err == nil && strings.Contains(string(data), "\"skip-installation flag set, skipping installer initialisation\"") {
						return true
					}
				}
				return false
			}, 30).Should(BeTrue())
		})
	})

	Context("When the host agent is executed with --bootstrap-kubeconfig", func() {

		var (
			ns                    *corev1.Namespace
			ctx                   context.Context
			hostName              string
			runner                *e2e.ByoHostRunner
			byoHostContainer      *container.CreateResponse
			output                dockertypes.HijackedResponse
			bootstrapKubeConfFile string
		)

		// csrOfHost returns the CSR with which the agent registers the host in
		// the namespace. The API server generates its name.
		csrOfHost := func(namespace string) (*certv1.CertificateSigningRequest, error) {
			csrList, err := clientSet.CertificatesV1().CertificateSigningRequests().List(ctx, metav1.ListOptions{})
			if err != nil {
				return nil, err
			}
			for i := range csrList.Items {
				if strings.HasPrefix(csrList.Items[i].Name, infrastructurev1beta1.HostCSRGenerateName(namespace, hostName)) {
					return &csrList.Items[i], nil
				}
			}
			return nil, fmt.Errorf("no CSR of the host %s in %s", hostName, namespace)
		}

		BeforeEach(func() {
			ns = builder.Namespace("testns").Build()
			ctx = context.TODO()
			Expect(k8sClient.Create(ctx, ns)).NotTo(HaveOccurred(), "failed to create test namespace")

			var err error
			hostName, err = os.Hostname()
			Expect(err).NotTo(HaveOccurred())

			// Add the registration ID context extension to the bootstrap kubeconfig
			// so the agent can generate an ID-suffixed initial CSR.
			loadedCfg, err := clientcmd.LoadFromFile(getKubeConfig().Name())
			Expect(err).NotTo(HaveOccurred())
			curCtx := loadedCfg.Contexts[loadedCfg.CurrentContext]
			Expect(curCtx).NotTo(BeNil())
			if curCtx.Extensions == nil {
				curCtx.Extensions = map[string]apimachineryruntime.Object{}
			}
			curCtx.Extensions[infrastructurev1beta1.BootstrapKubeconfigRegistrationExtension] = &apimachineryruntime.Unknown{
				Raw:         []byte(`{"registrationID":"0123456789abcdef"}`),
				ContentType: apimachineryruntime.ContentTypeJSON,
			}
			tmpBootstrapFile, err := os.CreateTemp("", "bootstrap-kubeconfig-regid-")
			Expect(err).NotTo(HaveOccurred())
			bootstrapKubeConfFile = tmpBootstrapFile.Name()
			Expect(tmpBootstrapFile.Close()).To(Succeed())
			Expect(clientcmd.WriteToFile(*loadedCfg, bootstrapKubeConfFile)).To(Succeed())

			runner = setupTestInfra(ctx, hostName, bootstrapKubeConfFile, ns)
			runner.CommandArgs["--bootstrap-kubeconfig"] = "/root/config"
			byoHostContainer, err = runner.SetupByoDockerHost()
			Expect(err).NotTo(HaveOccurred())

			// Clean for any CSR present
			var csrList certv1.CertificateSigningRequestList
			Expect(k8sClient.List(ctx, &csrList)).ShouldNot(HaveOccurred())
			for _, csr := range csrList.Items {
				Expect(k8sClient.Delete(ctx, &csr)).ShouldNot(HaveOccurred())
			}
		})

		JustAfterEach(func() {
			if CurrentGinkgoTestDescription().Failed {
				e2e.ShowFileContent(agentLogFile)
			}
		})

		AfterEach(func() {
			cleanup(runner.Context, byoHostContainer, ns, agentLogFile)
			Expect(os.Remove(bootstrapKubeConfFile)).To(Succeed())
		})

		It("should enable the bootstrap kubeconfig flow if the ~/.byoh/config does not exist", func() {
			// start agent
			var err error
			output, _, err = runner.ExecByoDockerHost(byoHostContainer)
			Expect(err).NotTo(HaveOccurred())
			defer output.Close()
			f := e2e.WriteDockerLog(output, agentLogFile)
			defer func() {
				deferredErr := f.Close()
				if deferredErr != nil {
					e2e.Showf("error closing file %s: %v", agentLogFile, deferredErr)
				}
			}()
			Eventually(func() (done bool) {
				_, err := os.Stat(agentLogFile)
				if err == nil {
					data, err := os.ReadFile(agentLogFile)
					if err == nil && strings.Contains(string(data), "\"initiated bootstrap kubeconfig flow\"") {
						return true
					}
				}
				return false
			}, time.Second*2).Should(BeTrue())
		})
		It("should skip bootstrap kubeconfig flow if the ~/.byoh/config exists", func() {
			cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
			Expect(err).ShouldNot(HaveOccurred())
			// create the directory to place the kubeconfig
			execCommand, err := cli.ContainerExecCreate(ctx, byoHostContainer.ID, container.ExecOptions{
				AttachStdin:  false,
				AttachStdout: true,
				AttachStderr: true,
				Cmd:          []string{"sh", "-c", "mkdir ${HOME}/.byoh"},
			})
			Expect(err).ShouldNot(HaveOccurred())
			err = cli.ContainerExecStart(ctx, execCommand.ID, container.ExecStartOptions{})
			Expect(err).ShouldNot(HaveOccurred())
			// copy the kubeconfig
			execCommand, err = cli.ContainerExecCreate(ctx, byoHostContainer.ID, container.ExecOptions{
				AttachStdin:  false,
				AttachStdout: true,
				AttachStderr: true,
				Cmd:          []string{"sh", "-c", "cp /root/config ${HOME}/.byoh/"},
			})
			Expect(err).ShouldNot(HaveOccurred())
			err = cli.ContainerExecStart(ctx, execCommand.ID, container.ExecStartOptions{})
			Expect(err).ShouldNot(HaveOccurred())

			// start agent
			output, _, err = runner.ExecByoDockerHost(byoHostContainer)
			Expect(err).NotTo(HaveOccurred())

			defer output.Close()
			f := e2e.WriteDockerLog(output, agentLogFile)
			defer func() {
				deferredErr := f.Close()
				if deferredErr != nil {
					e2e.Showf("error closing file %s: %v", agentLogFile, deferredErr)
				}
			}()
			Consistently(func() (done bool) {
				_, err := os.Stat(agentLogFile)
				if err == nil {
					data, err := os.ReadFile(agentLogFile)
					if err == nil && strings.Contains(string(data), "\"initiated bootstrap kubeconfig flow\"") {
						return false
					}
				}
				return true
			}, time.Second*2).Should(BeTrue())
		})
		It("should not register the BYOHost with the management cluster", func() {
			// start agent
			_, _, err := runner.ExecByoDockerHost(byoHostContainer)
			Expect(err).NotTo(HaveOccurred())
			byoHostLookupKey := types.NamespacedName{Name: hostName, Namespace: ns.Name}
			createdByoHost := &infrastructurev1beta1.ByoHost{}
			Consistently(func() *infrastructurev1beta1.ByoHost {
				err := k8sClient.Get(context.TODO(), byoHostLookupKey, createdByoHost)
				if err != nil {
					return nil
				}
				return createdByoHost
			}).Should(BeNil())
		})
		It("should create ByoHost CSR in the management cluster", func() {
			// start agent
			output, _, err := runner.ExecByoDockerHost(byoHostContainer)
			Expect(err).NotTo(HaveOccurred())
			defer output.Close()
			f := e2e.WriteDockerLog(output, agentLogFile)
			defer func() {
				deferredErr := f.Close()
				if deferredErr != nil {
					e2e.Showf("error closing file %s: %v", agentLogFile, deferredErr)
				}
			}()
			Eventually(func() (string, error) {
				byohCSR, err := csrOfHost(ns.Name)
				if err != nil {
					return "", err
				}
				return byohCSR.Name, nil
			}, 10, 1).Should(HavePrefix(infrastructurev1beta1.HostCSRGenerateName(ns.Name, hostName)))
		})
		It("should wait for the certificate to be issued", func() {
			// start agent
			output, _, err := runner.ExecByoDockerHost(byoHostContainer)
			Expect(err).NotTo(HaveOccurred())
			defer output.Close()
			f := e2e.WriteDockerLog(output, agentLogFile)
			defer func() {
				deferredErr := f.Close()
				if deferredErr != nil {
					e2e.Showf("error closing file %s: %v", agentLogFile, deferredErr)
				}
			}()
			Eventually(func() (done bool) {
				_, err := os.Stat(agentLogFile)
				if err == nil {
					data, err := os.ReadFile(agentLogFile)
					if err == nil && strings.Contains(string(data), "\"waiting for client certificate to be issued\"") {
						return true
					}
				}
				return false
			}, time.Second*4).Should(BeTrue())
		})
		It("should create kubeconfig if the csr is approved", func() {
			// start agent
			output, _, err := runner.ExecByoDockerHost(byoHostContainer)
			Expect(err).NotTo(HaveOccurred())
			defer output.Close()
			fAgent := e2e.WriteDockerLog(output, agentLogFile)
			defer func() {
				deferredErr := fAgent.Close()
				if deferredErr != nil {
					e2e.Showf("error closing file %s: %v", agentLogFile, deferredErr)
				}
			}()

			// Approve CSR
			var byohCSR *certv1.CertificateSigningRequest
			Eventually(func() (done bool) {
				var kerr error
				byohCSR, kerr = csrOfHost(ns.Name)
				if kerr != nil {
					return false
				}
				byohCSR.Status.Conditions = append(byohCSR.Status.Conditions, certv1.CertificateSigningRequestCondition{
					Type:    certv1.CertificateApproved,
					Reason:  "approved",
					Message: "approved",
					Status:  corev1.ConditionTrue,
				})
				byohCSR, err = clientSet.CertificatesV1().CertificateSigningRequests().UpdateApproval(ctx, byohCSR.Name, byohCSR, metav1.UpdateOptions{})
				return err == nil
			}, time.Second*4).Should(BeTrue())
			// Issue Certificate
			byohCSR.Status.Certificate, err = builder.IssueCertificate(byohCSR.Spec.Request, time.Now(), time.Now().Add(time.Hour))
			Expect(err).ShouldNot(HaveOccurred())
			_, err = clientSet.CertificatesV1().CertificateSigningRequests().UpdateStatus(ctx, byohCSR, metav1.UpdateOptions{})
			Expect(err).ShouldNot(HaveOccurred())

			cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
			Expect(err).ShouldNot(HaveOccurred())
			time.Sleep(2 * time.Second)
			response, err := cli.ContainerExecCreate(ctx, byoHostContainer.ID, container.ExecOptions{
				AttachStdin:  false,
				AttachStdout: true,
				AttachStderr: true,
				Cmd:          []string{"cat", "/root/.byoh/config"},
			})
			Expect(err).ShouldNot(HaveOccurred())
			result, err := cli.ContainerExecAttach(ctx, response.ID, container.ExecStartOptions{})
			Expect(err).ShouldNot(HaveOccurred())
			defer result.Close()
			fExec := e2e.WriteDockerLog(result, execLogFile)
			defer func() {
				deferredErr := fExec.Close()
				if deferredErr != nil {
					e2e.Showf("error closing file %s: %v", execLogFile, deferredErr)
				}
			}()
			Eventually(func() (done bool) {
				_, err := os.Stat(execLogFile)
				if err == nil {
					data, err := os.ReadFile(execLogFile)
					if err == nil && strings.Contains(string(data), "name: default-cluster") && strings.Contains(string(data), "client-certificate: /root/.byoh/pki/byoh-client-current.pem") {
						return true
					}
				}
				return false
			}, time.Second*4).Should(BeTrue())
			Expect(os.Remove(execLogFile)).ShouldNot(HaveOccurred())
		})
	})
})

var _ = Describe("Agent Unit Tests", func() {
	Context("When the handleBootstrap func is called", func() {
		var (
			bootstrapKubeConf *os.File
			err               error
		)
		BeforeEach(func() {
			bootstrapKubeConf, err = os.CreateTemp("", "bootstrap-kubeconfig")
			Expect(err).NotTo(HaveOccurred())
			bootstrapKubeConfig = bootstrapKubeConf.Name()
		})
		AfterEach(func() {
			Expect(os.Remove(bootstrapKubeConf.Name())).ShouldNot(HaveOccurred())
		})
		It("should return if bootstrap kubeconfig is not valid", func() {
			testbootstrapKubeconfigInvalid := []byte(`abc`)

			_, err = bootstrapKubeConf.Write(testbootstrapKubeconfigInvalid)
			Expect(err).NotTo(HaveOccurred())
			err = handleBootstrapFlow(klog.Background(), "default", "test-host")
			Expect(err).Should(HaveOccurred())
			Expect(err.Error()).Should(ContainSubstring("client config load failed"))
		})
		It("should fail closed if bootstrap kubeconfig is missing registration ID", func() {
			testbootstrapKubeconfigNoRegID := []byte(`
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
			_, err = bootstrapKubeConf.Write(testbootstrapKubeconfigNoRegID)
			Expect(err).NotTo(HaveOccurred())
			err = handleBootstrapFlow(klog.Background(), "default", "test-host")
			Expect(err).Should(HaveOccurred())
			Expect(err.Error()).Should(ContainSubstring("missing a valid registration ID"))
		})
		It("should return if hostName is not valid", func() {
			testbootstrapKubeconfigValid := []byte(`
apiVersion: v1
kind: Config
clusters:
- cluster:
    certificate-authority-data: LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0tCk1JSUN5RENDQWJDZ0F3SUJBZ0lCQURBTkJna3Foa2lHOXcwQkFRc0ZBREFWTVJNd0VRWURWUVFERXdwcmRXSmwKY201bGRHVnpNQjRYRFRFNU1URXlNREF3TkRrME1sb1hEVEk1TVRFeE56QXdORGswTWxvd0ZURVRNQkVHQTFVRQpBeE1LYTNWaVpYSnVaWFJsY3pDQ0FTSXdEUVlKS29aSWh2Y05BUUVCQlFBRGdnRVBBRENDQVFvQ2dnRUJBTXFRCmN0RUN6QTh5RlN1Vll1cE9VWWdyVG1mUWVLZS85QmFEV2FnYXE3b3c5K0kySXZzZldGdmxyRDhRUXI4c2VhNnEKeGpxN1RWNjdWYjRSeEJhb1lEQSt5STV2SWN1aldVeFVMdW42NGx1M1E2aUMxc2oyVW5tVXBJZGdhelJYWEVrWgp2eEE2RWJBbm94QTArbEJPbjFDWldsMjNJUTRzNzBvMmhaN3dJcC92ZXZCODhSUlJqcXR2Z2M1ZWxzanNibURGCkxTN0wxWnV5ZThjNmdTOTNiUitWalZtU0lmcjFJRXEwNzQ4dElJeVhqQVZDV1BWQ3Z1UDQxTWxmUGMvSlZwWkQKdUQyK3BPNlpZUkVjZEFuT2YyZUQ0L2VMT01La280TDFkU0Z5OUpLTTVQTG5PQzBaazBBWU9kMXZTOERUQWZ4agpYUEVJWThPQllGaGxzeGY0VEU4Q0F3RUFBYU1qTUNFd0RnWURWUjBQQVFIL0JBUURBZ0trTUE4R0ExVWRFd0VCCi93UUZNQU1CQWY4d0RRWUpLb1pJaHZjTkFRRUxCUUFEZ2dFQkFIL09ZcTh6eWwxK3pTVG11b3czeUkvMTVQTDEKZGw4aEI3SUtuWk5XbUMvTFRkbS8rbm9oM1NiMUlkUnY2SGtLZy9HVW4wVU11UlVuZ0xoanUzRU80b3pKUFFjWApxdWF4emdtVEtOV0o2RXJEdlJ2V2hHWDBaY2JkQmZaditkb3d5UnF6ZDVubEo0OWhDK05ydEZGUXE2UDA1QlluCjdTZW1ndXFlWG1Yd0lqMlNhKzFEZVI2bFJtOW84c2hBWWpueVRoVUZxYU1uMThrSTNTQU5KNXZrLzNERnJQRU8KQ0tDOUV6Rmt1Mmt1eGcyZE0xMlBiUkdaUTJvMEs2SEVaZ3JySUtUUE95M29jYjhyOU0wYVNGaGpPVi9OcUdBNApTYXVwWFNXNlhmdklpL1VIb0liVTNwTmNzblVKR25RZlF2aXA5NVhLay9ncWNVcittNTB2eGd1bXh0QT0KLS0tLS1FTkQgQ0VSVElGSUNBVEUtLS0tLQ==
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
			_, err = bootstrapKubeConf.Write(testbootstrapKubeconfigValid)
			Expect(err).NotTo(HaveOccurred())
			err = handleBootstrapFlow(klog.Background(), "default", "")
			Expect(err).Should(HaveOccurred())
			Expect(err.Error()).Should(ContainSubstring("kubeconfig generation failed: hostname is not valid"))
		})
	})
	Context("When prepareCertificateRenewal is called", func() {
		var (
			configDir          string
			origConfigPath     string
			origExpiryDuration int64
		)

		BeforeEach(func() {
			var err error
			configDir, err = os.MkdirTemp("", "agent-renewal")
			Expect(err).NotTo(HaveOccurred())
			origConfigPath = registration.ConfigPath
			registration.ConfigPath = filepath.Join(configDir, "config")
			origExpiryDuration = certExpiryDuration
			certExpiryDuration = registration.ExpirationSeconds
		})

		AfterEach(func() {
			registration.ConfigPath = origConfigPath
			certExpiryDuration = origExpiryDuration
			Expect(os.RemoveAll(configDir)).To(Succeed())
		})

		It("should do nothing when the kubeconfig does not use the certificate store", func() {
			config := &restclient.Config{
				Host: "https://cluster-a.example",
				TLSClientConfig: restclient.TLSClientConfig{
					CertData: []byte("inline-cert"),
					KeyData:  []byte("inline-key"),
				},
			}
			startRenewal, certInfo, err := prepareCertificateRenewal(context.Background(), klog.Background(), config, "default", "my-host")
			Expect(err).NotTo(HaveOccurred())
			Expect(startRenewal).NotTo(BeNil())
			Expect(certInfo).To(BeNil())
			startRenewal()
		})

		It("should return an error when the certificate in the store is for another identity", func() {
			store, err := registration.NewCertificateStore(klog.Background())
			Expect(err).NotTo(HaveOccurred())
			certPEM, keyPEM, err := builder.ClientCertificate(
				infrastructurev1beta1.HostUsername("other-ns", "my-host"),
				[]string{infrastructurev1beta1.HostsGroup},
				time.Now().Add(-time.Hour),
				time.Now().Add(24*time.Hour),
			)
			Expect(err).NotTo(HaveOccurred())
			_, err = store.Update(certPEM, keyPEM)
			Expect(err).NotTo(HaveOccurred())

			config := &restclient.Config{
				Host: "https://cluster-a.example",
				TLSClientConfig: restclient.TLSClientConfig{
					CertFile: store.CurrentPath(),
					KeyFile:  store.CurrentPath(),
				},
			}
			_, _, err = prepareCertificateRenewal(context.Background(), klog.Background(), config, "default", "my-host")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(`the certificate of the host is for "byoh:host:other-ns:my-host", not for "byoh:host:default:my-host"`))
		})

		It("should start renewal when the certificate in the store matches the namespace and hostname", func() {
			store, err := registration.NewCertificateStore(klog.Background())
			Expect(err).NotTo(HaveOccurred())
			certPEM, keyPEM, err := builder.ClientCertificate(
				infrastructurev1beta1.HostUsername("default", "my-host"),
				[]string{infrastructurev1beta1.HostsGroup},
				time.Now().Add(-time.Hour),
				time.Now().Add(24*time.Hour),
			)
			Expect(err).NotTo(HaveOccurred())
			_, err = store.Update(certPEM, keyPEM)
			Expect(err).NotTo(HaveOccurred())

			config := &restclient.Config{
				Host: "https://cluster-a.example",
				TLSClientConfig: restclient.TLSClientConfig{
					CertFile: store.CurrentPath(),
					KeyFile:  store.CurrentPath(),
				},
			}
			ctx, cancel := context.WithCancel(context.Background())
			DeferCleanup(cancel)
			startRenewal, certInfo, err := prepareCertificateRenewal(ctx, klog.Background(), config, "default", "my-host")
			Expect(err).NotTo(HaveOccurred())
			Expect(startRenewal).NotTo(BeNil())
			Expect(certInfo).NotTo(BeNil())
			Expect(certInfo.RegistrationID).To(BeEmpty())
			Expect(certInfo.NotAfter).NotTo(BeZero())
			startRenewal()
		})

		It("should start renewal when the certificate in the store has a valid registration ID", func() {
			store, err := registration.NewCertificateStore(klog.Background())
			Expect(err).NotTo(HaveOccurred())
			certPEM, keyPEM, err := builder.ClientCertificate(
				infrastructurev1beta1.HostUsernameWithRegistrationID("default", "my-host", "0123456789abcdef"),
				[]string{infrastructurev1beta1.HostsGroup},
				time.Now().Add(-time.Hour),
				time.Now().Add(24*time.Hour),
			)
			Expect(err).NotTo(HaveOccurred())
			_, err = store.Update(certPEM, keyPEM)
			Expect(err).NotTo(HaveOccurred())

			config := &restclient.Config{
				Host: "https://cluster-a.example",
				TLSClientConfig: restclient.TLSClientConfig{
					CertFile: store.CurrentPath(),
					KeyFile:  store.CurrentPath(),
				},
			}
			ctx, cancel := context.WithCancel(context.Background())
			DeferCleanup(cancel)
			startRenewal, certInfo, err := prepareCertificateRenewal(ctx, klog.Background(), config, "default", "my-host")
			Expect(err).NotTo(HaveOccurred())
			Expect(startRenewal).NotTo(BeNil())
			Expect(certInfo).NotTo(BeNil())
			Expect(certInfo.RegistrationID).To(Equal("0123456789abcdef"))
			Expect(certInfo.NotAfter).NotTo(BeZero())
			startRenewal()
		})

		It("should return an error when the certificate in the store has an invalid registration ID", func() {
			store, err := registration.NewCertificateStore(klog.Background())
			Expect(err).NotTo(HaveOccurred())
			certPEM, keyPEM, err := builder.ClientCertificate(
				infrastructurev1beta1.HostUsername("default", "my-host")+":BAD",
				[]string{infrastructurev1beta1.HostsGroup},
				time.Now().Add(-time.Hour),
				time.Now().Add(24*time.Hour),
			)
			Expect(err).NotTo(HaveOccurred())
			_, err = store.Update(certPEM, keyPEM)
			Expect(err).NotTo(HaveOccurred())

			config := &restclient.Config{
				Host: "https://cluster-a.example",
				TLSClientConfig: restclient.TLSClientConfig{
					CertFile: store.CurrentPath(),
					KeyFile:  store.CurrentPath(),
				},
			}
			_, _, err = prepareCertificateRenewal(context.Background(), klog.Background(), config, "default", "my-host")
			Expect(err).To(HaveOccurred())
		})
	})
})
