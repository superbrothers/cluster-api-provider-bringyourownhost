# Host registration and permissions

This document describes how a host joins the management cluster as a ByoHost, what the host and the credentials it uses can do in the management cluster, and how to operate them securely.

The agent runs as root on the host, as it installs the Kubernetes components and runs kubeadm. Whoever controls a host can use everything that the host can access in the management cluster, so read [What each identity can do](#what-each-identity-can-do) and [Operating securely](#operating-securely) before you add hosts that you do not fully trust.

## Overview

```mermaid
sequenceDiagram
    actor Admin as Administrator
    participant API as Management cluster
    participant BYOH as BYOH controller manager
    participant KCM as kube-controller-manager
    participant Agent as Agent on the host
    Admin->>API: Create a BootstrapKubeconfig for <hostname> in <namespace>
    BYOH->>API: Create a bootstrap token bound to the host, and write a bootstrap kubeconfig to a Secret
    Admin->>Agent: Copy the bootstrap kubeconfig to the host
    Agent->>API: Create a CSR byoh-csr-<namespace>.<hostname>-<random> with the bootstrap token
    BYOH->>API: Check the CSR and the bootstrap token, mark the token used, create the RoleBinding and ByoHost, and approve or deny the CSR
    KCM->>API: Sign the approved CSR
    Agent->>Agent: Keep the certificate in ~/.byoh/pki, and write ~/.byoh/config
    Agent->>API: Update the status of the ByoHost <hostname> in <namespace> with the certificate
    BYOH->>API: Delete the bootstrap token
    Agent->>API: Before the certificate expires, renew it with a CSR with the certificate
```

## Registration ID

The registration ID tells the registrations of a host apart. The BYOH controller manager generates a new one, 16 lowercase hexadecimal characters, for each BootstrapKubeconfig, and it becomes a part of the identity of the host, `byoh:host:<namespace>:<hostname>:<registrationID>`.

`spec.registrationID` of the ByoHost has the ID of the current registration, and only the certificate with that ID can update the ByoHost and be renewed. A renewal keeps the ID. Registering the host again changes it, and so revokes the access of the earlier certificates of the host to its ByoHost and Secrets. Once set, `spec.registrationID` cannot be cleared.

A host that was registered before `v0.7.0` has the identity `byoh:host:<namespace>:<hostname>` until its agent is upgraded. See [Upgrading from v0.6 to v0.7](upgrading.md#upgrading-from-v06-to-v07).

## Registering a host

### 1. Create a BootstrapKubeconfig

Create a BootstrapKubeconfig for each host, in the namespace where the host registers its ByoHost (the namespace of `--namespace` of the agent):

```yaml
apiVersion: infrastructure.cluster.x-k8s.io/v1beta1
kind: BootstrapKubeconfig
metadata:
  name: bootstrap-kubeconfig-host1
  namespace: default
spec:
  # The hostname of the host, which becomes the name of its ByoHost. It cannot be changed.
  hostName: host1
  # The address of the API server of the management cluster that the host can reach.
  apiserver: https://192.168.0.10:6443
  # The CA certificates of the API server, PEM encoded and then base64 encoded,
  # as in certificate-authority-data of a kubeconfig.
  certificate-authority-data: LS0tLS1CRUdJTi...
  # Do not set this, as the host then cannot detect a fake API server.
  # insecure-skip-tls-verify: false
```

The BYOH controller manager creates a bootstrap token for the BootstrapKubeconfig only once, while its status is empty, and sets its ID in `status.tokenID`:

- The token is a Secret `bootstrap-token-<token ID>` of the type `bootstrap.kubernetes.io/token` in the namespace `kube-system`.
- It expires 30 minutes after it is created, and it is not created again. When it has expired, create a new BootstrapKubeconfig.
- It is valid for authentication (and for signing, which BYOH does not use), and adds the group `system:bootstrappers:byoh` to the user of the token.
- It is bound to the host: the annotations `byoh.infrastructure.cluster.x-k8s.io/host-namespace` and `byoh.infrastructure.cluster.x-k8s.io/host-name` of the Secret have the namespace of the BootstrapKubeconfig and `spec.hostName`.
- It is bound to a new [registration ID](#registration-id), which is in the annotation `byoh.infrastructure.cluster.x-k8s.io/registration-id` of the Secret.

The controller writes a kubeconfig that authenticates with the token to the key `value` of a Secret in the namespace of the BootstrapKubeconfig. The Secret has the name of the BootstrapKubeconfig, which `status.bootstrapKubeconfigSecret` also has, and is deleted with it. If a Secret with that name already exists, the controller does not overwrite it and logs an error. The server and CA are the ones in the spec, and the extension `byoh.infrastructure.cluster.x-k8s.io/registration` of its context has the registration ID, so give the file to the agent as it is.

```shell
kubectl get secret bootstrap-kubeconfig-host1 -n default -o=jsonpath='{.data.value}' | base64 -d > bootstrap-kubeconfig-host1.conf
```

The token can get the certificate of this host only, and only once (see [3. The CSR is approved](#3-the-csr-is-approved)). Anyone who has the token can still get the certificate of this host before the host does, so copy the bootstrap kubeconfig only to the host that it is for, and start the agent right away.

### 2. Start the agent with the bootstrap kubeconfig

```shell
byoh-hostagent --bootstrap-kubeconfig bootstrap-kubeconfig-host1.conf
```

With the deb package of the agent, put the bootstrap kubeconfig at `/etc/byoh-hostagent/bootstrap-kubeconfig` and start the service `byoh-hostagent`, which passes the file with `--bootstrap-kubeconfig` (see [Installing the agent on your hosts](getting_started.md#installing-the-agent-on-your-hosts)):

```shell
sudo install -m 0600 bootstrap-kubeconfig-host1.conf /etc/byoh-hostagent/bootstrap-kubeconfig
sudo systemctl enable --now byoh-hostagent
```

The agent uses the bootstrap kubeconfig only when `~/.byoh/config` does not exist; see [Restarting the agent](#restarting-the-agent). It then:

1. generates a private key, which it keeps in memory until it gets the certificate;
2. creates a CertificateSigningRequest (CSR) with the bootstrap token, where `<namespace>` is the namespace of `--namespace`:
    - a name that starts with `byoh-csr-<namespace>.<hostname>-`, followed by random characters that the API server adds (a long name is cut short before them), so that nobody can take the name in advance;
    - signer `kubernetes.io/kube-apiserver-client`;
    - usage `client auth`;
    - subject `CN=byoh:host:<namespace>:<hostname>:<registrationID>`, `O=byoh:hosts`, without subject alternative names, where `<registrationID>` is the one in the bootstrap kubeconfig;
    - `expirationSeconds` from `--certExpiryDuration`, in seconds (90 days by default);
3. waits up to one hour for the certificate, and exits with an error if it is not issued; when it starts again, it creates a new CSR;
4. keeps the certificate and the private key in `~/.byoh/pki/byoh-client-<time>.pem` (mode 0600) in the home directory of the user that runs it (`/root/.byoh` with the package), and makes `~/.byoh/pki/byoh-client-current.pem` a symbolic link to it;
5. writes `~/.byoh/config` (mode 0600) with the server and the CA of the bootstrap kubeconfig, and `~/.byoh/pki/byoh-client-current.pem` as the client certificate and the client key.

`<hostname>` is the hostname of the host. It becomes the name of the ByoHost, so it must be a valid name of a Kubernetes object: a lowercase DNS subdomain. It must also be unique in the namespace: a host with the hostname of another host in the same namespace takes over the ByoHost of that host, which then loses access. Hosts in different namespaces have different identities, even with the same hostname. Some images, such as Ubuntu for Raspberry Pi, name every host `ubuntu`, so set the hostname of each host before you start its agent.

### 3. The CSR is approved

The API server records who created the CSR in `spec.username` and `spec.groups`. The requester cannot change them. For a bootstrap token, they are `system:bootstrap:<token ID>` and the groups `system:bootstrappers`, `system:bootstrappers:byoh` and `system:authenticated`. For a host that renews its certificate (see [Certificate lifetime and renewal](#certificate-lifetime-and-renewal)), they are `byoh:host:<namespace>:<hostname>:<registrationID>` and the groups `byoh:hosts` and `system:authenticated`.

The signer `kubernetes.io/kube-apiserver-client` issues a client certificate of any subject that is approved, so the approver has to check the CSR (see [Kubernetes signers](https://kubernetes.io/docs/reference/access-authn-authz/certificate-signing-requests/#kubernetes-signers)). The ByoAdmission controller of the BYOH controller manager watches the CSRs of the requesters in the group `system:bootstrappers:byoh` or `byoh:hosts`, whatever their names are, and approves one only when all of these hold:

- The signer is `kubernetes.io/kube-apiserver-client`.
- The usages are `client auth`, optionally with `digital signature`, or with `digital signature` and `key encipherment`.
- `expirationSeconds` is set, and is not longer than `--max-host-cert-expiration` of the BYOH controller manager (`2160h`, 90 days, by default).
- The request is signed with its key.
- The subject has exactly two attributes: the organization `byoh:hosts` and the common name `byoh:host:<namespace>:<name>:<registrationID>`, where `<namespace>` is a valid name of a namespace (a DNS label), `<name>` is a lowercase DNS subdomain, and `<registrationID>` is 8 to 32 lowercase letters and digits.
- The request has no subject alternative names.
- The requester is one of the following:
  - A bootstrap token of BYOH, which registers a host: its groups include `system:bootstrappers:byoh`, its username starts with `system:bootstrap:`, the Secret of the bootstrap token exists and binds the token to the namespace, the name and the registration ID in the common name, and the token has not been used for another CSR. Before ByoAdmission approves a CSR, it marks the token with the UID of the CSR in the annotation `byoh.infrastructure.cluster.x-k8s.io/csr-uid`, and denies the other CSRs of the token.
  - The host of the common name, which renews its certificate: its username is the common name, its groups include `byoh:hosts`, and the ByoHost `<namespace>/<name>` exists, is not being deleted, and has the same registration ID in `spec.registrationID`. A host cannot get a certificate of another host, and a host whose ByoHost has been deleted cannot renew its certificate.
  - A host that was registered before `v0.7.0`, while `spec.registrationID` of its ByoHost is empty: its username is `byoh:host:<namespace>:<name>`, and the common name is the same, or has a registration ID in addition, which migrates the host.

ByoAdmission denies the other CSRs of these requesters with the reason `ByohCSRInvalid` and a message that tells what failed. It leaves alone the CSRs of the other requesters and of the other signers, and the CSRs that are already approved or denied.

Before approving a valid CSR, ByoAdmission creates the RoleBinding `byohost-editor-<hostname>` in `<namespace>` binding `ClusterRole/byoh-byohost-editor-role` to the user in the common name, or updates its subject when the host has a new registration ID. For a registration with a bootstrap token, ByoAdmission also creates the ByoHost `<hostname>` in `<namespace>` with only `spec.registrationID`. If the ByoHost already exists, for example when the host registers again, ByoAdmission changes only its `spec.registrationID`. It also sets `spec.registrationID` when it approves a CSR that migrates a host. `ByoHostReconciler` sets the ByoHost as the controller owner of the RoleBinding so that Kubernetes garbage collection deletes it when the ByoHost is deleted.

Once the certificate is issued and the ByoHost of the host exists, ByoAdmission deletes the bootstrap token, so that it cannot be used any more. Because ByoAdmission creates the ByoHost before approving the initial CSR, the token is deleted as soon as the certificate is issued; the agent gets the certificate from the watch that it has opened before. A token that ByoAdmission does not delete expires 30 minutes after it is created.

kube-controller-manager signs an approved CSR. The certificate is valid for `expirationSeconds`, up to the `--cluster-signing-duration` of kube-controller-manager (one year by default).

With the certificate, the API server authenticates the host as the user `byoh:host:<namespace>:<hostname>:<registrationID>` in the group `byoh:hosts`.

#### Approving CSRs manually

Set `MANUAL_CSR_APPROVAL` to `enable` to disable ByoAdmission, for example with the clusterctl variable when you install the provider:

```shell
MANUAL_CSR_APPROVAL=enable clusterctl init --infrastructure byoh
```

Then check each CSR as ByoAdmission does before you approve it. A host registers with a CSR named `byoh-csr-<namespace>.<hostname>-<random>`, and renews its certificate with a CSR named `csr-<random>` of the requester `byoh:host:<namespace>:<hostname>:<registrationID>`:

```shell
kubectl get csr
# The requester: a bootstrap token of BYOH that you created for this host, or the host of the common name.
kubectl get csr <name> -o jsonpath='{.spec.username}{"\n"}{.spec.groups}{"\n"}{.spec.signerName}{"\n"}{.spec.usages}{"\n"}{.spec.expirationSeconds}{"\n"}'
# The subject: only O=byoh:hosts and CN=byoh:host:<namespace>:<hostname>:<registrationID>, with the namespace where
# you register this host, and no subject alternative names.
kubectl get csr <name> -o jsonpath='{.spec.request}' | base64 -d | openssl req -noout -text
# For a registration with a bootstrap token: the token ID is the part of the username after system:bootstrap:.
# Its annotations must have the namespace, the hostname and the registration ID of the common name.
kubectl -n kube-system get secret bootstrap-token-<token ID> -o jsonpath='{.metadata.annotations}{"\n"}'
# For an initial registration, create the per-host RoleBinding and ByoHost before approving the CSR:
kubectl -n <namespace> create rolebinding byohost-editor-<hostname> \
  --clusterrole=byoh-byohost-editor-role \
  --user=byoh:host:<namespace>:<hostname>:<registrationID>
kubectl apply -f - <<EOF
apiVersion: infrastructure.cluster.x-k8s.io/v1beta1
kind: ByoHost
metadata:
  name: <hostname>
  namespace: <namespace>
spec:
  registrationID: <registrationID>
EOF
kubectl certificate approve <name>
```

When `MANUAL_CSR_APPROVAL=enable`, the administrator is responsible for creating the `ByoHost` before (or when) approving the initial CSR because the agent does not have permission to create `ByoHost` resources. For a renewal CSR, verify that the `ByoHost` still exists and that its `spec.registrationID` is the one in the requester and the common name before approving it.

When the ByoHost already exists and the CSR has a new registration ID, set the ID instead of creating the RoleBinding and the ByoHost, and then approve the CSR. The controller manager updates the RoleBinding. This is the case when a host registers again, and when an agent upgraded to `v0.7.0` migrates its host: its CSR is named `csr-<random>`, its requester is `byoh:host:<namespace>:<hostname>`, and `spec.registrationID` of the ByoHost is empty.

```shell
kubectl -n <namespace> patch byohost <hostname> --type merge -p '{"spec":{"registrationID":"<registrationID>"}}'
kubectl certificate approve <name>
```

The agent waits up to 15 minutes for the certificate of a renewal, and then creates another CSR. Approve the latest one.

Deny a CSR that you do not expect with `kubectl certificate deny`. Without ByoAdmission, nothing marks the tokens used or deletes them, so approve only one CSR for each token, and delete the token once the host has registered:

```shell
kubectl -n kube-system delete secret bootstrap-token-<token ID>
```

### 4. The agent updates the ByoHost status

With the certificate, the agent gets the existing ByoHost named `<hostname>` in the namespace of `--namespace` (`default` by default) and reports the platform of the host and the agent version in its status. The agent cannot create or modify the ByoHost metadata or spec; an administrator sets and updates labels (such as `role=control-plane` or `role=worker`) and annotations on the ByoHost. The `--label` flag of the agent is deprecated and ignored.

A ByoMachine selects only the ByoHosts in its own namespace, so register the host in the namespace of the cluster that uses it. `clusterctl move` also moves only the objects in the namespace of the cluster.

### Restarting the agent

When `~/.byoh/config` exists, the agent uses it and does not use the bootstrap kubeconfig. It reconnects to the existing ByoHost and updates its status.

The identity in the certificate includes the namespace of `--namespace`, so the agent cannot register its host in another namespace with the same certificate: the ByoHost webhook rejects the ByoHost. To change `--namespace` of a registered host, register the host again.

The agent does not start when its certificate is for another namespace or hostname than `--namespace` and the hostname of the host, as it cannot renew the certificate for them.

### Registering a host again

Register the host again when its certificate has expired or has been revoked, or to change `--namespace`. Do not delete its ByoHost: the ByoHost keeps its labels and stays attached to its ByoMachine, the host is not reset, and its node keeps running. Only `spec.registrationID` changes, and the earlier certificates of the host can no longer be used for the ByoHost. When you change `--namespace`, the host gets a new ByoHost in the new namespace instead.

Stop the agent, remove `~/.byoh`, and start the agent with the bootstrap kubeconfig of a new BootstrapKubeconfig for the host, in the namespace of `--namespace`. The bootstrap token of the previous registration cannot be used again. With the package:

```shell
sudo systemctl stop byoh-hostagent
sudo rm -r /root/.byoh
sudo install -m 0600 bootstrap-kubeconfig-host1.conf /etc/byoh-hostagent/bootstrap-kubeconfig
sudo systemctl start byoh-hostagent
```

## What each identity can do

The provider installs the following RBAC (`config/rbac`; the names get the prefix `byoh-`). In addition, all authenticated users have the default roles of Kubernetes for authenticated users.

| Identity | User and groups | Permissions |
|---|---|---|
| Bootstrap token of a BootstrapKubeconfig | `system:bootstrap:<token ID>` in `system:bootstrappers` and `system:bootstrappers:byoh` | CertificateSigningRequests: create, get, list and watch (`byoh-csr-creator-clusterrole`) |
| Host | `byoh:host:<namespace>:<hostname>:<registrationID>` in `byoh:hosts` | ByoHosts in its own namespace: get, list and watch; `byohosts/status`: get, update and patch; events (`events.k8s.io`): create and patch (`RoleBinding` `byohost-editor-<hostname>` referencing `ClusterRole` `byoh-byohost-editor-role`). CertificateSigningRequests: create, get, list and watch (`byoh-csr-creator-clusterrole`). While attached to a ByoMachine: get on only the bootstrap and installation Secrets of that ByoMachine in its namespace (`Role` and `RoleBinding` `byoh-secret-reader-<ByoMachine name>`) |
| BYOH controller manager | the ServiceAccount `byoh-controller-manager` in `byoh-system` | `manager-role`, which includes `get`, `create`, `update`, `patch`, and `delete` (without `list` or `watch`) on Secrets in all namespaces, Roles and RoleBindings in all namespaces, the resources of BYOH, and the approval of the CSRs of the signer `kubernetes.io/kube-apiserver-client` |

ByoAdmission creates the ByoHost when approving the initial CSR, and an agent writes only the status of its own ByoHost (see [Host lifecycle](host_lifecycle.md#who-writes-each-field)). The ByoHost webhook checks the creation, the update and the deletion of ByoHosts, and the update of their status:

- A member of `byoh:hosts` can update the status of only the ByoHost of the namespace and the name in its username `byoh:host:<namespace>:<name>:<registrationID>`, and only while the registration ID is the one in `spec.registrationID` of the ByoHost. The agent of a host cannot update the status of a ByoHost of its name in another namespace.
- It cannot create ByoHosts, update a ByoHost other than its status, or delete ByoHosts. RBAC does not allow them either.
- The requests of the other users, such as the controller manager and the administrators, are left to RBAC.
- Nobody can clear `spec.registrationID` of a ByoHost once it is set.
- Nobody can delete a ByoHost while it is attached to a ByoMachine (`spec.byoMachineRef`). See [When a host is not reset](host_lifecycle.md#when-a-host-is-not-reset) for a host that is not reset.

The `ValidatingAdmissionPolicy` `byoh-restrict-csr-creation` restricts CSR creation by members of `system:bootstrappers:byoh` and `byoh:hosts` to the signer `kubernetes.io/kube-apiserver-client` and `client auth` usages (`client auth`, optionally with `digital signature` and `key encipherment`), so they cannot create CSRs for other signers. It also requires a positive `expirationSeconds`. Requests from other users are not affected. `byoh-csr-creator-clusterrole` still grants cluster-wide `get`, `list` and `watch` on CSRs because client-go's `csr.WaitForCertificate` and `certificate.NewManager` wait for issuance via list-and-watch and Kubernetes RBAC cannot scope those verbs by requester; CSR objects contain only the public certificate request, issued certificate and metadata (no private keys), and kube-controller-manager garbage-collects approved or denied CSRs after about an hour.

## Certificate lifetime and renewal

The certificate of a host is valid for `--certExpiryDuration` seconds of the agent (90 days by default), up to the `--cluster-signing-duration` of kube-controller-manager. ByoAdmission denies a CSR for longer than `--max-host-cert-expiration` of the BYOH controller manager (90 days by default), so to use a longer `--certExpiryDuration`, raise `--max-host-cert-expiration` first.

The column `CERTNOTAFTER` of `kubectl get byohosts -o wide` shows when the current certificate of each agent expires. The agent reports it when it starts and when it renews the certificate.

The agent renews the certificate with the certificate itself, as the kubelet does, with the certificate manager of client-go:

1. At a random time between 70% and 90% of the validity of the certificate, the agent generates a new private key, and creates a CSR named `csr-<random>` with the same subject, signer, usages and `expirationSeconds` as the registration. The requester is the host itself.
2. ByoAdmission approves it (see [The CSR is approved](#3-the-csr-is-approved)), and kube-controller-manager signs it.
3. The agent keeps the new certificate and its private key in a new file `~/.byoh/pki/byoh-client-<time>.pem`, and points `byoh-client-current.pem` to it. It leaves the old files.
4. The running agent uses the new certificate without a restart: it reads the file again when it connects to the API server and every 5 minutes, and then closes the connections that use the old certificate.

When a renewal fails, the agent tries again, at first with a backoff and then every 32 seconds, and waits up to 15 minutes for each CSR. The agent renews the certificate only when `~/.byoh/config` refers to `~/.byoh/pki/byoh-client-current.pem`, as the agent writes it at the registration.

When the certificate has expired, for example after the host was off for a long time, the agent cannot renew it. [Register the host again](#registering-a-host-again).

## Operating securely

- Create a BootstrapKubeconfig for each host just before you start its agent, and copy its bootstrap kubeconfig only to that host. Remove the file from the host after the registration (`sudo rm /etc/byoh-hostagent/bootstrap-kubeconfig` with the package). The agent renews the certificate with the certificate itself, not with the bootstrap kubeconfig.
- Let only the administrators create BootstrapKubeconfigs and read the Secrets with the bootstrap kubeconfigs. Whoever can create a BootstrapKubeconfig in a namespace can get the certificate of a host of any name in that namespace, including the name of a registered host, whose ByoHost the new host then takes over. This is how a host registers again.
- Keep `~/.byoh` on the host readable only by root. `~/.byoh/pki` has the private keys of the host.
- Delete the BootstrapKubeconfigs that you no longer need. This also deletes the Secret with the bootstrap kubeconfig, and the bootstrap token Secret in `kube-system` if it still exists, which revokes the token before it expires. ByoAdmission deletes a token once its host has registered with it, and a token that has not been used stays until it expires or its BootstrapKubeconfig is deleted. An expired token can no longer be used, and the token cleaner of kube-controller-manager deletes it if it is enabled (kubeadm enables it). You can also revoke a token directly by deleting its Secret. `status.tokenID` of the BootstrapKubeconfig has the token ID:

  ```shell
  kubectl -n kube-system delete secret bootstrap-token-<token ID>
  ```

- Kubernetes cannot revoke a client certificate. To revoke what the certificate of a host can access while you keep the host, see [Revoking the certificate of a host](#revoking-the-certificate-of-a-host). When you remove a host, delete its ByoHost after its Machine is deleted, and remove the kubeconfig and the private key of the host from it (`sudo apt purge byoh-hostagent` with the package removes `/root/.byoh`). Deleting the ByoHost also garbage-collects its `byohost-editor-<hostname>` RoleBinding, which removes its ByoHost and event permissions in its namespace. Because hosts cannot create ByoHosts and ByoAdmission denies renewal CSRs when the ByoHost does not exist, a removed host cannot recreate its ByoHost or renew its certificate. Its existing certificate still stays valid until it expires with the group-level CSR permissions (`byoh-csr-creator-clusterrole`), so a shorter `--certExpiryDuration` shortens this window.

### Revoking the certificate of a host

To revoke the certificate of a host without deleting its ByoHost, for example when its private key may have leaked, change `spec.registrationID` to a new value of 8 to 32 lowercase letters and digits:

```shell
kubectl -n <namespace> patch byohost <hostname> --type merge -p "{\"spec\":{\"registrationID\":\"$(openssl rand -hex 8)\"}}"
```

- The controller manager changes the subjects of the RoleBindings `byohost-editor-<hostname>` and `byoh-secret-reader-<ByoMachine name>` to the new identity, the ByoHost webhook rejects the status updates of the old identity, and ByoAdmission denies its renewals. This also works for a host without a registration ID.
- The controller manager does not update `byoh-secret-reader-<ByoMachine name>` while the Cluster or the ByoMachine is paused or the ByoMachine is being deleted. In that case, delete the RoleBinding yourself. Check the subjects with:

  ```shell
  kubectl -n <namespace> get rolebindings -o wide
  ```

- The node keeps running, but the agent can no longer reach its ByoHost, so the host cannot be provisioned or reset until it is registered again.
- A watch that the old certificate has already opened continues until the API server closes it. Until it expires, the old certificate can also still create and read CSRs, as every member of `byoh:hosts` can.

Then [register the host again](#registering-a-host-again), which sets another registration ID. When the host only needs a new certificate and the old one does not have to stop working right away, registering it again is enough.

### Isolating a compromised host without disrupting other hosts

If a single host is suspected of being compromised, you can isolate it from the management cluster without removing permissions from `byoh:hosts` or rotating the cluster CA:

1. If the ByoHost is attached to a ByoMachine (`spec.byoMachineRef`), detach it first (see [When a host is not reset](host_lifecycle.md#when-a-host-is-not-reset)), and delete the per-machine secret-reader Role and RoleBinding so the host loses read access to bootstrap and installation Secrets immediately:

   ```shell
   kubectl -n <namespace> delete rolebinding byoh-secret-reader-<ByoMachine name> --ignore-not-found
   kubectl -n <namespace> delete role byoh-secret-reader-<ByoMachine name> --ignore-not-found
   ```

2. Delete the `ByoHost` and its per-host editor `RoleBinding` (garbage collection also removes the RoleBinding once the ByoHost is deleted, but deleting it explicitly takes effect immediately):

   ```shell
   kubectl -n <namespace> delete rolebinding byohost-editor-<hostname> --ignore-not-found
   kubectl -n <namespace> delete byohost <hostname>
   ```

   Once deleted:
   - The host can no longer read or update any `ByoHost` or create `Event` resources in `<namespace>`.
   - The host cannot recreate its `ByoHost` (neither RBAC nor the ByoHost webhook allows `byoh:hosts` to create `ByoHost` resources).
   - `ByoAdmission` denies any certificate renewal CSR from `byoh:host:<namespace>:<hostname>:<registrationID>` because the `ByoHost` no longer exists.

3. If you also want to block the compromised host from submitting denied CSRs until its current certificate expires, add a `ValidatingAdmissionPolicy` (or equivalent admission control) that rejects `CertificateSigningRequest` creation when `request.userInfo.username == 'byoh:host:<namespace>:<hostname>:<registrationID>'`, without affecting other hosts in `byoh:hosts`.

- Check the CSRs with `kubectl get csr`. The condition of a denied CSR tells why:

  ```shell
  kubectl get csr <name> -o jsonpath='{.status.conditions}'
  ```

  After you fix the cause, restart the agent, which creates a new CSR. kube-controller-manager deletes a denied CSR one hour later.
