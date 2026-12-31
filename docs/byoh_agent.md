# BYOH Agent

BYOH agent is a binary that runs on the hosts and its responsibility include -  
1. Registration - Register the host to the cluster capacity pool
2. Setup - Install / Uninstall Kubernetes components on the host
3. Bootstrap - Convert the host to a Kubernetes node using kubeadm
4. Reset - Reset the host when its Machine is deleted, so that the host can be used again

The agent acts on the spec of its ByoHost, which the controller writes, and reports in the status. See [Host lifecycle](host_lifecycle.md) for the states of a host and the fields that the controller and the agent write.

## Running the agent

Each release has a deb package of the agent for amd64 and arm64, `byoh-hostagent_<version>_<arch>.deb`, which runs the agent as root with the systemd service `byoh-hostagent`. The service passes `--bootstrap-kubeconfig=/etc/byoh-hostagent/bootstrap-kubeconfig` and the flags in `BYOH_HOSTAGENT_ARGS` of `/etc/default/byoh-hostagent`, and restarts the agent whenever it exits. See [Installing the agent on your hosts](getting_started.md#installing-the-agent-on-your-hosts) and [Managing the agent on your hosts](getting_started.md#managing-the-agent-on-your-hosts).

The releases also have the binaries of the agent, `byoh-hostagent-linux-<arch>`, for example for the Docker hosts of the tests.

## Usage of BYOH agent

Below flags are supported by the BYOH agent:-  
```
--bootstrap-kubeconfig string           
```
Path to a bootstrap token kubeconfig to enable the bootstrap flow. See [host registration and permissions](host_registration.md) for the bootstrap flow and what the host can do after it.
```
--certExpiryDuration int
```
Duration in seconds of the certificate that the agent requests for the host (default `7776000`, 90 days). The BYOH controller manager denies a duration longer than its `--max-host-cert-expiration` (90 days by default). See [certificate lifetime and renewal](host_registration.md#certificate-lifetime-and-renewal).
```
--label labelFlags       
```
Deprecated and ignored. `ByoHost` resources are created by `ByoAdmission` during registration, and labels are managed by administrators (for example with `kubectl label byohost <name> role=worker`).
```
--metricsbindaddress string
```
metricsbindaddress is the TCP address that the controller should bind to for serving Prometheus metrics over HTTP without authentication. It can be set to `0` to disable the metrics serving (default `127.0.0.1:8080`). The default serves them only on the loopback of the host; to scrape them from elsewhere, set an address that the scraper can reach, such as `:8080`, and restrict who can connect to it.
```
--namespace string
```
Namespace in the management cluster where you would like to register this host (default "default")
```
--skip-installation
```
If you want to skip the installation of the Kubernetes component binaries. If this flag is used, it will be the user's responsibility to manage Kubernetes components on the host.
```
-v,--v Level
```
the number for the log level verbosity
```
--version
```
Print the version of the agent

## Installation of k8s components

The agent installs the Kubernetes components like kubectl, kubeadm and kubelet that are required during node bootstrap. Users can own the installation of these components and skip the k8s installation by the agent using `--skip-installation` flag. 

### Bootstrapping a k8s node

The agent uses `kubeadm init|join|reset` under the hood to bootstrap and reset a k8s node. When a host already has Kubernetes node or control-plane files (for example, after `clusterctl move`), the agent verifies the cluster CA SPKI SHA-256 hash in `/etc/kubernetes/kubelet.conf` against `spec.bootstrapSecret` before taking action: it adopts the node without re-bootstrapping on a match, and refuses with `HostAlreadyProvisioned` on a mismatch (see [Self-hosted management cluster](self_hosted.md)).

Kubeadm requires **root access** on the host to boostrap a k8s node. Refer [GitHub issue](https://github.com/kubernetes/kubeadm/issues/57) for the discussion. Since, BYOH agent uses kubeadm for node bootstrap, it also requires root access.

The agent writes/removes certain files on the local file system during kubeadm init/join/reset.

`/etc/kubernetes/pki/` -  This directory contains all the certificates and keys used by kubeadm for running the cluster.

`/etc/kubernetes/manifests/` - Contains static pod manifests used by kubelet during bootstrap.

`/etc/kubernetes/` - Contains kubeconfig files with identities for control plane components.

`/run/kubeadm/` - Contains configuration files kubeadm.yaml and kubeadm-join-config.yaml for kubeadm init/join.

`/run/cluster-api/` - Contains a sentinel file `bootstrap-success.complete` created by the bootstrap provider upon successful bootstrapping of a Kubernetes node. This allows infrastructure providers to detect and act on bootstrap failures.

`/var/lib/kubelet/` - Contains configuration files for kubelet

`/var/lib/etcd/` - It is the directory where etcd places its data.

`uninstall.sh` in the working directory of the agent (`/var/lib/byoh-hostagent/` with the deb package) - The uninstall script of the Kubernetes components that the agent has installed, which the agent keeps from the installation until it resets the host.

The above directories contain files that are used for functioning of cluster (created as part of kubeadm init/join). The agent **does not** perform any OS level changes on the host.

BYOH agent also performs below operations to start/stop/check-status of certain processes.

```shell
systemctl is-active
```

```shell
systemd-resolved
```

```shell
systemctl status firewalld
```

```shell
systemctl is-active firewalld
```

```shell
uname (provides details about the current machine and its operating system)
```

```shell
systemctl status kubelet
```

```shell
systemctl stop kubelet
```

```shell
systemctl daemon-reload
```

```shell
systemctl restart kubelet
```