# Kubernetes Cluster API Provider Bring Your Own Host (BYOH)

[Cluster API](https://github.com/kubernetes-sigs/cluster-api) brings declarative, Kubernetes-style APIs to cluster creation, configuration, and management.

**Cluster API Provider BYOH** is a Cluster API Infrastructure Provider for already-provisioned Linux hosts (bare metal servers, VMs, or containers). It lets operators manage Kubernetes node provisioning, upgrades, and lifecycle declaratively through Cluster API without tying cluster management to a specific cloud or infrastructure API.

This is a maintained fork of [vmware-tanzu/cluster-api-provider-bringyourownhost](https://github.com/vmware-tanzu/cluster-api-provider-bringyourownhost), which is no longer maintained ([vmware-tanzu/cluster-api-provider-bringyourownhost#894](https://github.com/vmware-tanzu/cluster-api-provider-bringyourownhost/issues/894)).

To try it out, follow [Getting Started](docs/getting_started.md).

## Key Capabilities

### Namespace-scoped multitenancy and least-privilege host identity

A Kubernetes namespace is enforced as the tenant boundary in the management cluster (see [Multitenancy Design Invariants](docs/multitenancy.md) and [Host Registration and Permissions](docs/host_registration.md)):

- **Per-host mTLS identity**: Each host joins with a single-use, host-bound `BootstrapKubeconfig` token and receives a client certificate automatically renewed before expiry.
- **`ByoAdmission`-owned `ByoHost` lifecycle**: `ByoAdmission` creates each `ByoHost` on initial CSR approval and verifies that the `ByoHost` still exists before approving renewal CSRs. Hosts cannot create, delete, or modify the metadata or spec of any `ByoHost`; labels are managed by administrators.
- **Scoped RBAC per host and per `ByoMachine`**: Each host receives namespace-scoped `ByoHost` permissions and, only while attached to a `ByoMachine`, `get` access restricted to that machine's bootstrap and installation `Secret`s.
- **CSR admission guardrails**: A `ValidatingAdmissionPolicy` restricts `CertificateSigningRequest` creation by hosts and bootstrap tokens to Kubernetes API client certificates.
- **Minimal manager blast radius**: The controller manager disables `Secret` caching and does not request `list` or `watch` on `secrets`, reading only the specific `Secret`s needed via direct `get`.

### Self-hosted management clusters (`clusterctl move`)

BYOH supports pivoting a workload cluster into a self-hosted management cluster (or moving clusters between management clusters) without disrupting running nodes (see [Self-Hosted Management Cluster](docs/self_hosted.md)):

- **Move-aware CRDs and deletion protection**: `ByoHost` and `K8sInstallerConfigTemplate` CRDs are included in `clusterctl move`. During move, deletion annotations prevent the source controller from resetting attached hosts and allow the validating webhook to remove moved `ByoHost` objects cleanly.
- **Deterministic reattachment**: On the target management cluster, `ByoMachineReconciler` reattaches each moved `ByoHost` using `ByoMachine.spec.providerID` without falling back to the free host pool.
- **Stateless safe adoption**: Without relying on local agent state files, `byoh-hostagent` detects already-provisioned nodes and verifies the cluster CA hash in `/etc/kubernetes/kubelet.conf` against `spec.bootstrapSecret`—adopting matching nodes without re-bootstrapping, and refusing with `HostAlreadyProvisioned` on mismatch.

### Deterministic OS detection and host packaging

- **Structured OS matching**: Host agents report `ID` and `VERSION_ID` from `/etc/os-release` along with CPU architecture, so the default installer selects packages deterministically rather than matching free-form display strings (see [Installer](docs/installer.md)).
- **Ready-to-run `.deb` packages and systemd service**: Each release provides `byoh-hostagent` `.deb` packages (with a `systemd` unit) and standalone binaries for Ubuntu 24.04 and 26.04 on both `amd64` and `arm64`, paired with a default installer for pinned `containerd` and `runc` releases and Kubernetes packages from `pkgs.k8s.io`.

### Declarative Cluster API lifecycle

- Native Kubernetes manifests and Cluster API `v1beta1` contract (`ClusterClass` and managed topologies supported).
- Single-node and multi-node control plane clusters.
- Clean host reset (`kubeadm reset` and component uninstallation) on Machine deletion or rollout, returning hosts to the capacity pool for reuse.

## Compatibility with Cluster API

- BYOH implements the Cluster API `v1beta1` contract, and is built and tested against Cluster API v1.15.

## Supported OS and architectures

| Operating System | Architecture |
| --- | --- |
| Ubuntu 24.04.\* | amd64, arm64 |
| Ubuntu 26.04.\* | amd64, arm64 |

**NOTE:** The `*` indicates that all point releases are supported.

## Tested Kubernetes versions

The default installer installs the Kubernetes version of the `Machine` from `pkgs.k8s.io` (see [Installer](docs/installer.md)). The following minor releases maintained by the Kubernetes project (https://kubernetes.io/releases/) have been tested:

| Kubernetes | Tested patch release |
| --- | --- |
| v1.38 | v1.38.0 |
| v1.37 | v1.37.2 |
| v1.36 | v1.36.6 |
| v1.35 | v1.35.10 |

**NOTE:** The `installer` workflow tests these versions on hosts of the supported OSes on `amd64` and `arm64`, with the default versions of `containerd` (2.3.9) and `runc` (1.5.4): for each version in turn on the same host, the default installer installs it, `kubeadm init` brings up a control plane, and `kubeadm reset` and the uninstall script remove it (`hack/test-installer.sh`).

## Documentation

| Guide | Description |
| --- | --- |
| [Getting Started](docs/getting_started.md) | Initialize a management cluster, register hosts, and launch a BYOH workload cluster |
| [Control Plane Endpoint](docs/control_plane_endpoint.md) | Requirements for the endpoint, and an example that shares an IP between the control plane hosts |
| [Host Registration and Permissions](docs/host_registration.md) | Bootstrap tokens, CSR approval, mTLS certificate renewal, RBAC, and isolating hosts |
| [Upgrading](docs/upgrading.md) | Upgrade order, supported version skew, and migrating hosts to registration IDs |
| [Host Lifecycle](docs/host_lifecycle.md) | Host states, field ownership, checking conditions, pausing, and recovering stuck resets |
| [Multitenancy Design Invariants](docs/multitenancy.md) | Namespace tenant boundary and RBAC, API, and controller invariants enforced by tests |
| [Self-Hosted Management Cluster](docs/self_hosted.md) | Moving a cluster with `clusterctl move`, re-registering agents, and safe node adoption |
| [BYOH Agent](docs/byoh_agent.md) | Agent responsibilities, flags, filesystem paths, and systemd service |
| [ClusterClass and Managed Topologies](docs/cluster_class.md) | Defining reusable cluster topologies with `ClusterClass` |
| [Installer](docs/installer.md) | Supported OSes, what the installer changes on a host, and mirror options |
| [Troubleshooting Guide](docs/troubleshooting_guide.md) | Common issues and resolutions |
| [Local Development](docs/local_dev.md) | Running end-to-end tests locally with kind and Docker hosts |
| [Release](docs/release.md) | Building, verifying, and publishing releases |

## Architecture and Glossary

- **Host**: A running physical, virtual, or container Linux system with a kernel and base OS.
- **BYO Host (`ByoHost`)**: A Linux host provisioned outside of Cluster API and registered in a management cluster namespace.
- **BYOH Capacity Pool**: The set of free `ByoHost` resources in a namespace available to `ByoMachine`s in the same namespace.
- **Kubernetes Node**: A Kubernetes Node running on a Host (1-to-1 relationship: each host runs zero or one node).
- **Kubernetes Host Components**: Uncontainerized host components required to bootstrap a node (`containerd`, `runc`, `kubelet`, `kubeadm`, `kubectl`, `crictl`), managed by the default installer, or by the administrator of the host with `--skip-installation`.

## Project Status

This project is in an Alpha state and is under active development: APIs, contract fields, and behavior may change without backward compatibility guarantees.

This fork is maintained by [@superbrothers](https://github.com/superbrothers), who runs his own clusters on it. It is built and tested to a standard intended to be usable by others, and will be kept up to date with Cluster API and Kubernetes releases. Contributions are welcome when they fit the supported use cases — Ubuntu 24.04 / 26.04 on amd64 and arm64 with the default installer. For anything outside that scope, please open an issue on the [issue tracker](https://github.com/superbrothers/cluster-api-provider-bringyourownhost/issues) to discuss it first.
