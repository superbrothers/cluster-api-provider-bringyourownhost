# Self-hosted management cluster

This document describes how to pivot a BYOH workload cluster into a self-hosted management cluster with `clusterctl move`, how to re-register the host agents against the target management cluster, and how BYOH preserves running nodes without resetting or re-bootstrapping them.

The same procedure also applies when moving a workload cluster from one management cluster to another.

## Prerequisites

- A running BYOH workload cluster whose control plane and worker nodes are `Ready` (with a CNI installed) and whose `kubeconfig` is available locally (for example `byoh-cluster.kubeconfig`).
- `clusterctl` configured with the BYOH provider repository override in `~/.config/cluster-api/clusterctl.yaml` (see [Initialize the management cluster](getting_started.md#initialize-the-management-cluster-and-install-the-bringyourownhost-provider)).
- The same release of BYOH on both management clusters and on all the hosts. [Upgrade](upgrading.md) the source management cluster and its agents first: each host registers with the target management cluster again, and a manager registers hosts only with the agents that support its registration. For example, a `v0.7.0` manager does not register a host with a `v0.6` agent.
- Network connectivity from every host running `byoh-hostagent` to the target management cluster's API server endpoint (`CONTROL_PLANE_ENDPOINT_IP:CONTROL_PLANE_ENDPOINT_PORT`).
- `kubectl` access to both the source management cluster and the target cluster.

## Overview

```mermaid
sequenceDiagram
    actor Admin as Administrator
    participant Src as Source management cluster
    participant Tgt as Target workload cluster
    participant Agent as Agent on each host
    Admin->>Tgt: clusterctl init --infrastructure byoh
    Admin->>Src: clusterctl move --to-kubeconfig target.kubeconfig
    Src->>Tgt: Copy Cluster, Machine, ByoMachine, ByoHost, K8sInstallerConfigTemplate, Secrets
    Src->>Src: Delete moved objects with delete-for-move (no host reset)
    Admin->>Tgt: Create BootstrapKubeconfig for each host
    Admin->>Agent: Stop agent, remove /root/.byoh, install new bootstrap kubeconfig, start agent
    Agent->>Tgt: Register with CSR; ByoAdmission preserves existing ByoHost
    Tgt->>Tgt: ByoMachine reattaches ByoHost via spec.providerID
    Agent->>Agent: Verify /etc/kubernetes/kubelet.conf CA hash against spec.bootstrapSecret
    Agent->>Tgt: Adopt host (HostAdopted) and mark conditions True
```

## Step 1: Initialize Cluster API and BYOH on the target cluster

Install the Cluster API core, bootstrap, control plane, and BYOH infrastructure providers on the target workload cluster:

```shell
clusterctl init --infrastructure byoh --kubeconfig ./byoh-cluster.kubeconfig
```

Wait until the provider deployments (including `byoh-controller-manager` in `byoh-system`) are available before moving objects. If you set variables for the providers on the source cluster, such as `MANUAL_CSR_APPROVAL=enable`, set the same ones when initializing the target cluster.

## Step 2: Move the cluster objects with `clusterctl move`

Run `clusterctl move` from the source management cluster to the target cluster. If the cluster is not in `default`, pass `--namespace <namespace>`:

```shell
clusterctl move --to-kubeconfig ./byoh-cluster.kubeconfig -n default
```

`clusterctl move` pauses the Cluster on the source cluster, copies the Cluster API and BYOH resources (including `ByoHost` and `K8sInstallerConfigTemplate`) to the target cluster, deletes them from the source cluster with the `clusterctl.cluster.x-k8s.io/delete-for-move` annotation, and unpauses the Cluster on the target cluster.

At this point, the host agents are still connected to the source management cluster (or retrying after their `ByoHost` was deleted there), while the running Kubernetes nodes and workloads on the hosts remain undisturbed.

## Step 3: Re-register each host agent with the target cluster

Because each host authenticates to its management cluster with a client certificate signed by that management cluster's CA, each host must be registered against the target management cluster.

1. Read the API server URL and CA data of the target management cluster:

   ```shell
   APISERVER=$(kubectl --kubeconfig ./byoh-cluster.kubeconfig config view --minify -ojsonpath='{.clusters[0].cluster.server}')
   CA_CERT=$(kubectl --kubeconfig ./byoh-cluster.kubeconfig config view --minify --flatten -ojsonpath='{.clusters[0].cluster.certificate-authority-data}')
   ```

2. Create a `BootstrapKubeconfig` on the target cluster for each host, in the same namespace where the `ByoHost` was moved:

   ```shell
   for HOST in host1 host2; do
   cat <<EOF | kubectl --kubeconfig ./byoh-cluster.kubeconfig apply -f -
   apiVersion: infrastructure.cluster.x-k8s.io/v1beta1
   kind: BootstrapKubeconfig
   metadata:
     name: bootstrap-kubeconfig-${HOST}
     namespace: default
   spec:
     hostName: ${HOST}
     apiserver: "${APISERVER}"
     certificate-authority-data: "${CA_CERT}"
   EOF
   done
   ```

3. Fetch each host's bootstrap kubeconfig from the Secret with the name of its `BootstrapKubeconfig`:

   ```shell
   for HOST in host1 host2; do
     kubectl --kubeconfig ./byoh-cluster.kubeconfig get secret "bootstrap-kubeconfig-${HOST}" -n default \
       -o=jsonpath='{.data.value}' | base64 -d > "bootstrap-kubeconfig-${HOST}.conf"
   done
   ```

4. Copy each bootstrap kubeconfig only to its matching host. On each host, stop `byoh-hostagent`, remove the previous management cluster credentials in `/root/.byoh`, install the new bootstrap kubeconfig, and start the agent again. Stopping the agent does not stop `kubelet` or affect running pods on the host:

   ```shell
   sudo systemctl stop byoh-hostagent
   sudo rm -rf /root/.byoh
   sudo install -m 0600 bootstrap-kubeconfig-host1.conf /etc/byoh-hostagent/bootstrap-kubeconfig
   sudo systemctl start byoh-hostagent
   ```

   If the agent is running as a standalone binary instead of the systemd service, stop the process, remove `~/.byoh`, and start `byoh-hostagent --bootstrap-kubeconfig bootstrap-kubeconfig-host1.conf` (with `--namespace <namespace>` if not `default`).

5. Once the host has registered and its `ByoHost` status is updated on the target cluster, remove the bootstrap kubeconfig file from the host and delete the `BootstrapKubeconfig` resources from the target cluster:

   ```shell
   # On each host:
   sudo rm /etc/byoh-hostagent/bootstrap-kubeconfig

   # On the target management cluster:
   kubectl --kubeconfig ./byoh-cluster.kubeconfig delete bootstrapkubeconfig bootstrap-kubeconfig-host1 bootstrap-kubeconfig-host2 -n default
   ```

## Step 4: Verify the self-hosted management cluster

Check that the cluster, machines, and hosts are healthy on the target management cluster:

```shell
kubectl --kubeconfig ./byoh-cluster.kubeconfig get clusters,machines,byomachines,byohosts -n default
```

Verify that:

- Every `ByoHost` shows its attached `BYOMACHINE` and `AGENTVERSION`.
- Every `ByoHost` has `K8sNodeBootstrapSucceeded=True` and `K8sComponentsInstallationSucceeded=True` (check with `kubectl --kubeconfig ./byoh-cluster.kubeconfig describe byohost <name>`).
- Every `ByoMachine` has `BYOHostReady=True` and `spec.providerID` set, and every `Machine` is in the `Running` phase.
- The source management cluster no longer contains the moved Cluster API and BYOH objects, so you can safely delete the bootstrap management cluster if it is no longer needed.

## How BYOH preserves running nodes during `clusterctl move`

Moving a Cluster API cluster recreates objects with new UIDs and without `status` on the target management cluster, and deletes the original objects from the source management cluster. BYOH coordinates the CRDs, webhooks, controllers, and host agent so that running nodes are neither reset on the source cluster nor re-bootstrapped on the target cluster:

1. **CRD move labels**: The `ByoHost` and `K8sInstallerConfigTemplate` CRDs carry the `clusterctl.cluster.x-k8s.io/move: ""` label so `clusterctl move` includes them in the moved resource graph.
2. **Reset protection on the source cluster (`delete-for-move`)**: Before deleting moved objects from the source cluster, `clusterctl` annotates them with `clusterctl.cluster.x-k8s.io/delete-for-move`.
   - `ByoMachineReconciler` detects this annotation during deletion, skips setting `spec.resetRequested` on the `ByoHost`, deletes the per-machine secret-reader `Role` and `RoleBinding`, and removes the `ByoMachine` finalizer.
   - The `ByoHost` validating webhook normally rejects deletion of a `ByoHost` while `spec.byoMachineRef` is set, but allows deletion when `clusterctl.cluster.x-k8s.io/delete-for-move` is present.
3. **Preserving moved `ByoHost` on re-registration**: When a host submits its initial registration CSR to the target cluster, `ByoAdmission` checks whether `ByoHost/<hostname>` already exists in the namespace. Because `clusterctl move` already created it with its `spec` and labels, `ByoAdmission` keeps the existing `ByoHost` and changes only its `spec.registrationID`, while creating `RoleBinding/byohost-editor-<hostname>` and approving the CSR.
4. **Deterministic reattachment via `providerID`**: On the target cluster, the moved `ByoMachine` has a new UID, while its moved `ByoHost` still holds the old UID in `spec.byoMachineRef.uid`. Because `ByoMachine.spec.providerID` (`byoh://<hostName>/<suffix>`) is preserved, `ByoMachineReconciler` parses `<hostName>` from `spec.providerID`, verifies that `ByoHost.spec.byoMachineRef.name` matches the `ByoMachine`, and updates `spec.byoMachineRef.uid` to the new UID. It never falls back to claiming a different host from the free pool.
5. **Safe adoption without state files (`/etc/kubernetes/kubelet.conf` CA verification)**: Because `clusterctl move` does not copy `status`, the agent initially sees `K8sNodeBootstrapSucceeded` unset on the target cluster. Before installing components or running kubeadm, the agent checks whether the host already has Kubernetes node files (`/etc/kubernetes/kubelet.conf` and `/var/lib/kubelet/pki/kubelet-client-current.pem`) or control-plane marker files (`/etc/kubernetes/manifests/kube-apiserver.yaml`, `/etc/kubernetes/manifests/etcd.yaml`, `/var/lib/etcd/member`).
   - When the host is already provisioned, the agent reads the cluster CA certificate from `/etc/kubernetes/kubelet.conf`, computes its SPKI SHA-256 hash (`sha256:<hex>`), and compares it with the cluster CA hash in the `spec.bootstrapSecret` assigned to the `ByoHost`.
   - If the hashes match, the agent adopts the host without executing the install script or kubeadm, emits a `HostAdopted` event, and marks both `K8sComponentsInstallationSucceeded` and `K8sNodeBootstrapSucceeded` as `True`.
   - If the hashes do not match or cannot be verified, the agent refuses to re-bootstrap or reset the host, emits a `HostAlreadyProvisioned` warning event, and marks `K8sNodeBootstrapSucceeded` as `False` with reason `HostAlreadyProvisioned`.

## Troubleshooting

### `ByoHost` reports `HostAlreadyProvisioned`

If `kubectl describe byohost <name>` shows condition `K8sNodeBootstrapSucceeded=False` with reason `HostAlreadyProvisioned`:

- Check the condition message and the agent logs (`sudo journalctl -u byoh-hostagent`) to see why CA verification failed.
- Common causes:
  - The host was accidentally registered to the wrong management cluster or attached to a `ByoMachine` belonging to a different workload cluster.
  - The host has leftover Kubernetes or control-plane files from an earlier cluster that was not reset before the host was added to the capacity pool.
  - `/etc/kubernetes/kubelet.conf` is missing or unreadable while control-plane marker files still exist on disk.
- Because the agent intentionally refuses to re-bootstrap or reset a host in this state, verify which cluster the node belongs to before taking action. If the host was meant to be free, detach it if needed (see [When a host is not reset](host_lifecycle.md#when-a-host-is-not-reset)) and reset or clean up the host manually before returning it to the pool.

### `ByoMachine` waits for a moved `ByoHost`

If `byoh-controller-manager` logs `Waiting for moved ByoHost referenced by providerID`:

- Verify that `ByoHost/<hostName>` exists in the same namespace on the target cluster and that `spec.byoMachineRef.name` matches the `ByoMachine`.
- Confirm that the `ByoHost` CRD on the source cluster had the `clusterctl.cluster.x-k8s.io/move: ""` label before `clusterctl move` was run.

### Host agent fails to reconnect after moving

- Confirm that `/root/.byoh` (or `~/.byoh`) was removed before starting the agent with the new bootstrap kubeconfig; otherwise the agent continues using the old management cluster's kubeconfig in `/root/.byoh/config`.
- Verify that the `BootstrapKubeconfig` was created in the same namespace as the moved `ByoHost` and that the host can reach the target `apiserver` URL over the network.
- Check `kubectl --kubeconfig ./byoh-cluster.kubeconfig get csr` for any pending or denied CSRs (see [Host registration and permissions](host_registration.md#3-the-csr-is-approved)).
