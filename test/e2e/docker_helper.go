// Copyright 2021 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/docker/cli/cli/command"
	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/docker/docker/pkg/system"
	"github.com/moby/go-archive"
	. "github.com/onsi/gomega" //nolint:staticcheck
	"github.com/onsi/gomega/gexec"
	"github.com/pkg/errors"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/cluster-api/test/framework"
)

const (
	// defaultHostImage is the image of the hosts that make
	// prepare-byoh-docker-host-image builds.
	defaultHostImage = "byoh/node:e2e"
	// hostImageEnv is the variable of the image of the hosts. The make
	// targets of the tests set it to the image that they build with the ID of
	// the working tree in its tag.
	hostImageEnv     = "E2E_HOST_IMAGE"
	hostAgentPackage = "github.com/superbrothers/cluster-api-provider-bringyourownhost/agent"
)

// hostImage returns the image of the hosts.
func hostImage() string {
	if image := os.Getenv(hostImageEnv); image != "" {
		return image
	}
	return defaultHostImage
}

// shellCommand returns the command that runs the given shell script.
func shellCommand(script string) []string {
	return []string{"sh", "-c", script}
}

// BuildHostAgentBinary builds a statically linked host agent binary, so that
// it runs inside the BYO host containers regardless of the C library of the
// machine that builds it.
func BuildHostAgentBinary() (string, error) {
	return gexec.BuildWithEnvironment(hostAgentPackage, []string{"CGO_ENABLED=0"})
}

type cpConfig struct {
	followLink bool
	copyUIDGID bool
	sourcePath string
	destPath   string
	container  string
}

// ByoHostRunner runs bring-you-own-host cluster in docker
type ByoHostRunner struct {
	Context        context.Context
	clusterConName string
	ByoHostName    string
	// ContainerName is the name of the container of the host. It is
	// ByoHostName if empty.
	ContainerName           string
	PathToHostAgentBinary   string
	Namespace               string
	DockerClient            *client.Client
	NetworkInterface        string
	bootstrapClusterProxy   framework.ClusterProxy
	CommandArgs             map[string]string
	Port                    string
	KubeconfigFile          string
	BootstrapKubeconfigData string
}

func resolveLocalPath(localPath string) (absPath string, err error) {
	if absPath, err = filepath.Abs(localPath); err != nil {
		return
	}
	return archive.PreserveTrailingDotOrSeparator(absPath, localPath), nil
}

func copyToContainer(ctx context.Context, cli *client.Client, copyConfig cpConfig) (err error) {
	srcPath := copyConfig.sourcePath
	dstPath := copyConfig.destPath

	srcPath, err = resolveLocalPath(srcPath)
	if err != nil {
		return err
	}

	// Prepare destination copy info by stat-ing the container path.
	dstInfo := archive.CopyInfo{Path: dstPath}
	dstStat, err := cli.ContainerStatPath(ctx, copyConfig.container, dstPath)

	// If the destination is a symbolic link, we should evaluate it.
	if err == nil && dstStat.Mode&os.ModeSymlink != 0 {
		linkTarget := dstStat.LinkTarget
		if !system.IsAbs(linkTarget) {
			// Join with the parent directory.
			dstParent, _ := archive.SplitPathDirEntry(dstPath)
			linkTarget = filepath.Join(dstParent, linkTarget)
		}

		dstInfo.Path = linkTarget
		dstStat, _ = cli.ContainerStatPath(ctx, copyConfig.container, linkTarget)
	}

	// Validate the destination path
	if err = command.ValidateOutputPathFileMode(dstStat.Mode); err != nil {
		return errors.Wrapf(err, `destination "%s:%s" must be a directory or a regular file`, copyConfig.container, dstPath)
	}

	// Ignore any error and assume that the parent directory of the destination
	// path exists, in which case the copy may still succeed. If there is any
	// type of conflict (e.g., non-directory overwriting an existing directory
	// or vice versa) the extraction will fail. If the destination simply did
	// not exist, but the parent directory does, the extraction will still
	// succeed.
	if err == nil {
		dstInfo.Exists, dstInfo.IsDir = true, dstStat.Mode.IsDir()
	}

	var (
		content         io.ReadCloser
		resolvedDstPath string
	)

	// Prepare source copy info.
	srcInfo, err := archive.CopyInfoSourcePath(srcPath, copyConfig.followLink)
	if err != nil {
		return err
	}

	srcArchive, err := archive.TarResource(srcInfo)
	if err != nil {
		return err
	}
	defer func() {
		deferredErr := srcArchive.Close()
		if deferredErr != nil {
			Showf("error in closing the src archive %v", deferredErr)
		}
	}()

	// With the stat info about the local source as well as the
	// destination, we have enough information to know whether we need to
	// alter the archive that we upload so that when the server extracts
	// it to the specified directory in the container we get the desired
	// copy behavior.

	// See comments in the implementation of `archive.PrepareArchiveCopy`
	// for exactly what goes into deciding how and whether the source
	// archive needs to be altered for the correct copy behavior when it is
	// extracted. This function also infers from the source and destination
	// info which directory to extract to, which may be the parent of the
	// destination that the user specified.
	dstDir, preparedArchive, err := archive.PrepareArchiveCopy(srcArchive, srcInfo, dstInfo)
	if err != nil {
		return err
	}
	defer func() {
		deferredErr := preparedArchive.Close()
		if deferredErr != nil {
			Showf("error in closing the prepared archive %v", deferredErr)
		}
	}()

	resolvedDstPath = dstDir
	content = preparedArchive

	options := container.CopyToContainerOptions{
		AllowOverwriteDirWithFile: false,
		CopyUIDGID:                copyConfig.copyUIDGID,
	}

	return cli.CopyToContainer(ctx, copyConfig.container, resolvedDstPath, content, options)
}

func (r *ByoHostRunner) createDockerContainer() (container.CreateResponse, error) {
	tmpfs := map[string]string{"/run": "", "/tmp": ""}

	name := r.ContainerName
	if name == "" {
		name = r.ByoHostName
	}
	return r.DockerClient.ContainerCreate(r.Context,
		&container.Config{Hostname: r.ByoHostName,
			Image: hostImage(),
		},
		&container.HostConfig{Privileged: true,
			SecurityOpt: []string{"seccomp=unconfined"},
			Tmpfs:       tmpfs,
			NetworkMode: container.NetworkMode(r.NetworkInterface),
			// kubeadm reads the kernel config from /boot for its preflight
			// check SystemVerification.
			Binds: []string{"/var", "/lib/modules:/lib/modules:ro", "/boot:/boot:ro"},
		},
		&network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{r.NetworkInterface: {}}},
		nil, name)
}

// copyKubeconfig copies the kubeconfig for the agent into the container of the
// host, which config.container has. It writes the kubeconfig to a temporary
// file of its own first, as the tests of other working trees on the same
// machine may do the same at the same time.
func (r *ByoHostRunner) copyKubeconfig(config cpConfig) error {
	dir, err := os.MkdirTemp("", "byoh-e2e-kubeconfig-")
	if err != nil {
		return err
	}
	defer func() {
		if removeErr := os.RemoveAll(dir); removeErr != nil {
			Showf("error removing %s: %v", dir, removeErr)
		}
	}()
	kubeconfigPath := filepath.Join(dir, "kubeconfig")

	if r.NetworkInterface == "host" {
		kubeconfig, err := os.ReadFile(r.KubeconfigFile)
		Expect(err).NotTo(HaveOccurred())

		re := regexp.MustCompile("server:.*")
		kubeconfig = re.ReplaceAll(kubeconfig, []byte("server: https://127.0.0.1:"+r.Port))
		Expect(os.WriteFile(kubeconfigPath, kubeconfig, 0644)).NotTo(HaveOccurred()) //nolint:gosec,mnd

		// If the --bootstrap-kubeconfig is not provided, the tests will use
		// kubeconfig placed in ~/.byoh/config
		if r.CommandArgs["--bootstrap-kubeconfig"] == "" {
			// get the $HOME env variable to set the destination path for kubeconfig
			execCommand, err := r.DockerClient.ContainerExecCreate(r.Context, config.container, container.ExecOptions{
				AttachStdin:  false,
				AttachStdout: true,
				AttachStderr: true,
				Cmd:          shellCommand("echo ${HOME}"),
			})
			Expect(err).ShouldNot(HaveOccurred())
			resp, err := r.DockerClient.ContainerExecAttach(r.Context, execCommand.ID, container.ExecStartOptions{})
			Expect(err).ShouldNot(HaveOccurred())
			defer resp.Close()
			homeDir, err := resp.Reader.ReadString('\n')
			Expect(err).ShouldNot(HaveOccurred())
			homeDir = strings.TrimSuffix(homeDir, "\n")
			// create the directory to place the kubeconfig
			execCommand, err = r.DockerClient.ContainerExecCreate(r.Context, config.container, container.ExecOptions{
				AttachStdin:  false,
				AttachStdout: true,
				AttachStderr: true,
				Cmd:          shellCommand("mkdir ${HOME}/.byoh"),
			})
			Expect(err).ShouldNot(HaveOccurred())
			err = r.DockerClient.ContainerExecStart(r.Context, execCommand.ID, container.ExecStartOptions{})
			Expect(err).ShouldNot(HaveOccurred())

			// SplitAfterN used to remove the unwanted special characters in the homeDir
			config.destPath = strings.SplitAfterN(strings.TrimSpace(homeDir)+"/.byoh/config", "/", 2)[1] //nolint:mnd
		} else {
			config.destPath = r.CommandArgs["--bootstrap-kubeconfig"]
		}
	} else {
		listopt := container.ListOptions{Filters: filters.NewArgs()}
		listopt.Filters.Add("name", r.clusterConName+"-control-plane")
		containers, err := r.DockerClient.ContainerList(r.Context, listopt)
		Expect(err).NotTo(HaveOccurred())
		Expect(len(containers)).To(Equal(1))
		profile, err := r.DockerClient.ContainerInspect(r.Context, containers[0].ID)
		Expect(err).NotTo(HaveOccurred())

		kubeconfig := []byte(r.BootstrapKubeconfigData)

		re := regexp.MustCompile("server:.*")
		kubeconfig = re.ReplaceAll(kubeconfig, []byte("server: https://"+profile.NetworkSettings.Networks[r.NetworkInterface].IPAddress+":6443"))
		config.destPath = r.CommandArgs["--bootstrap-kubeconfig"]

		bootstrapKubeconfigFileData, err := clientcmd.Load(kubeconfig)
		Expect(err).NotTo(HaveOccurred())

		err = clientcmd.WriteToFile(*bootstrapKubeconfigFileData, kubeconfigPath)
		Expect(err).ShouldNot(HaveOccurred())
	}
	config.sourcePath = kubeconfigPath
	return copyToContainer(r.Context, r.DockerClient, config)
}

// SetupByoDockerHost sets up the byohost docker container
func (r *ByoHostRunner) SetupByoDockerHost() (*container.CreateResponse, error) {
	var byohost container.CreateResponse
	var err error

	byohost, err = r.createDockerContainer()

	Expect(err).NotTo(HaveOccurred())
	Expect(r.DockerClient.ContainerStart(r.Context, byohost.ID, container.StartOptions{})).NotTo(HaveOccurred())
	r.waitForSystemd(byohost.ID)

	config := cpConfig{
		sourcePath: r.PathToHostAgentBinary,
		destPath:   "/agent",
		container:  byohost.ID,
	}
	Expect(copyToContainer(r.Context, r.DockerClient, config)).NotTo(HaveOccurred())

	err = r.copyKubeconfig(config)
	return &byohost, err
}

// waitForSystemd waits until systemd in the host container finishes booting.
// The agent has to start after that: docker exec places a process in the root
// cgroup of the container until systemd moves itself to init.scope and enables
// the controllers for the slices, and systemd cannot enable them once a process
// runs in the root cgroup. The kubelet then fails, as kubepods.slice has no
// controllers.
func (r *ByoHostRunner) waitForSystemd(containerID string) {
	Eventually(func() (string, error) {
		exec, err := r.DockerClient.ContainerExecCreate(r.Context, containerID, container.ExecOptions{
			AttachStdout: true,
			AttachStderr: true,
			Cmd:          []string{"systemctl", "is-system-running"},
		})
		if err != nil {
			return "", err
		}
		resp, err := r.DockerClient.ContainerExecAttach(r.Context, exec.ID, container.ExecStartOptions{})
		if err != nil {
			return "", err
		}
		defer resp.Close()
		var stdout bytes.Buffer
		if _, err := stdcopy.StdCopy(&stdout, io.Discard, resp.Reader); err != nil {
			return "", err
		}
		return strings.TrimSpace(stdout.String()), nil
	}, "2m", "1s").Should(BeElementOf("running", "degraded"), "systemd in the host container %s did not finish booting", r.ByoHostName)
}

// ExecByoDockerHost runs the exec command in the byohost docker container
func (r *ByoHostRunner) ExecByoDockerHost(byohost *container.CreateResponse) (types.HijackedResponse, string, error) {
	var cmdArgs []string
	cmdArgs = append(cmdArgs, "./agent")
	for flag, arg := range r.CommandArgs {
		cmdArgs = append(cmdArgs, flag, arg)
	}
	rconfig := container.ExecOptions{
		AttachStdout: true,
		AttachStderr: true,
		Cmd:          cmdArgs,
	}

	resp, err := r.DockerClient.ContainerExecCreate(r.Context, byohost.ID, rconfig)
	Expect(err).NotTo(HaveOccurred())

	output, err := r.DockerClient.ContainerExecAttach(r.Context, resp.ID, container.ExecStartOptions{})
	return output, byohost.ID, err
}
