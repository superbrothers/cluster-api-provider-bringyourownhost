# Installer

The installer provides the scripts that install and uninstall containerd, runc and the Kubernetes packages on the hosts. A ByoMachineTemplate refers to a `K8sInstallerConfigTemplate` in `spec.template.spec.installerRef`, as the cluster templates do. For each ByoMachine, BYOH creates a `K8sInstallerConfig` from it, and writes the scripts to a Secret that the agent of the host reads.

`K8sInstallerConfigTemplate` is the only kind that `installerRef` accepts. To install the components yourself, for example on an OS that the installer does not support, run the agent with `--skip-installation`, and do not set `installerRef` in the ByoMachineTemplate.

## What the installer does
K8sInstallerConfig selects the installer deterministically from `status.hostInfo.osID` and `status.hostInfo.osVersionID` (read from `ID` and `VERSION_ID` in `/etc/os-release`) and `status.hostInfo.architecture`. It installs Kubernetes on the following OSes, on amd64 and arm64:

- Ubuntu 24.04 (`osID=ubuntu`, `osVersionID=24.04`)
- Ubuntu 26.04 (`osID=ubuntu`, `osVersionID=26.04`)

The install script:

- installs containerd and runc of pinned versions from their releases on GitHub, after it checks their checksums. The versions do not change with the updates of the OS. The script fails when the packages of the OS that conflict with them (`containerd`, `containerd.io`, `docker.io` and `runc`) are installed.
- makes containerd use the systemd cgroup driver with `/etc/containerd/conf.d/99-byoh.toml`. When the host does not have `/etc/containerd/config.toml`, the script generates the default configuration there, which imports `/etc/containerd/conf.d/*.toml`. A `config.toml` of the host must import the directory.
- installs kubelet, kubeadm and kubectl of the version of the Machine from the apt repository of its minor version on pkgs.k8s.io, and holds them. It also installs cri-tools for `crictl`, and generates `/etc/crictl.yaml` to connect it to containerd when the host does not have the file.
- turns off swap and comments out the swap entries in `/etc/fstab`, loads the kernel modules `overlay` and `br_netfilter`, and sets the kernel parameters that Kubernetes needs.

The uninstall script removes the pods that `kubeadm reset` left, and fails when some are left. Then it removes what the install script added: the Kubernetes packages, containerd, runc, their data in `/var/lib/containerd`, the configuration that it generated, and the other files. It also restores the swap entries. A `config.toml` of the host is kept.

The hosts need to reach pkgs.k8s.io, GitHub and the Ubuntu archive. The fields of K8sInstallerConfig change the versions and the places to download from. A mirror must have the same layout as the original: the installer adds `/v<major>.<minor>/deb/` to `kubernetesRepository`, and `/v<version>/<file>` to `containerdReleaseURL` and `runcReleaseURL`.

```yaml
apiVersion: infrastructure.cluster.x-k8s.io/v1beta1
kind: K8sInstallerConfigTemplate
metadata:
  name: ${CLUSTER_NAME}-md-0
spec:
  template:
    spec:
      # The defaults.
      kubernetesRepository: https://pkgs.k8s.io/core:/stable:
      containerdVersion: 2.3.9
      containerdReleaseURL: https://github.com/containerd/containerd/releases/download
      runcVersion: 1.5.4
      runcReleaseURL: https://github.com/opencontainers/runc/releases/download
```

The default version of containerd is an LTS release, and the default version of runc is the one that the containerd release is tested with. `containerdVersion` must be 2.0.0 or later. The releases do not include the systemd unit of containerd, so the script installs the one of the default version from the containerd repository for the other versions too.

The installer does not change the firewall of the hosts. Open the ports that Kubernetes and the CNI plugin use (https://kubernetes.io/docs/reference/networking/ports-and-protocols/).

`hack/test-installer.sh <Ubuntu version>` tests the scripts on a host of Ubuntu in a privileged container, on the architecture of the machine that runs it. For each tested version of Kubernetes in the README in turn, the install script installs it, `kubeadm init` brings up a control plane, and `kubeadm reset` and the uninstall script remove it, leaving nothing that the install script added. The `installer` workflow runs it on amd64 and arm64 for the pull requests that change the installer, and every week.
