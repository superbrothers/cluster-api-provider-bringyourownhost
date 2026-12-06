# Multitenancy design invariants

This document describes the multitenancy model of Cluster API Provider BYOH and the design invariants that changes to APIs, controllers, and RBAC manifests must preserve.

See [host registration and permissions](host_registration.md) for the full registration flow and identity permissions, and [host lifecycle](host_lifecycle.md) for how hosts are attached to machines and reset.

## Tenant boundary

A Kubernetes **namespace** is the tenant boundary in the management cluster.

- Each host authenticates as `byoh:host:<namespace>:<hostname>` in the group `byoh:hosts` and can only manage its own `ByoHost` and emit events in `<namespace>`.
- `ByoMachine` selects only `ByoHost`s in its own namespace and resolves its `spec.installerRef` only in its own namespace.
- While a `ByoHost` is attached to a `ByoMachine`, the host is granted `get` access only to that `ByoMachine`'s bootstrap and installation `Secret`s in the same namespace via a dedicated `Role` and `RoleBinding` (`byoh-secret-reader-<ByoMachine name>`).
- Two tenants in different namespaces must not be able to read, modify, or interfere with each other's `ByoHost`s, `Secret`s, `Event`s, installer templates, or bootstrap tokens.

## Design invariants

### 1. Do not add `ClusterRoleBinding`s for namespace-scoped resources to host or bootstrap groups

`byoh:hosts` and `system:bootstrappers:byoh` must never be granted permissions on namespace-scoped resources via a `ClusterRoleBinding`.

- The only `ClusterRoleBinding` allowed for these groups in `config/rbac/` is `byoh-csr-creator-clusterrole-binding` (`config/rbac/byoh_csr_creator_clusterrolebinding.yaml`), because `CertificateSigningRequest` is a cluster-scoped resource.
- All namespace-scoped permissions for hosts (such as `byoh-byohost-editor-role` and `byoh-secret-reader-<ByoMachine name>`) must be bound per namespace with a `RoleBinding` targeting the specific host user `byoh:host:<namespace>:<hostname>`.
- The RBAC allowlist test in `controllers/infrastructure/multitenancy_test.go` enforces this invariant against `config/rbac/kustomization.yaml`.

### 2. Use namespace-free reference types for same-namespace CRD references

New CRD fields that reference objects in the same namespace must use dedicated reference types that do **not** have a `Namespace` field, instead of `corev1.ObjectReference` or `corev1.SecretReference`.

- Existing dedicated types:
  - `ByoMachineReference` (`apis/infrastructure/v1beta1/byohost_types.go`)
  - `SecretReference` (`apis/infrastructure/v1beta1/byohost_types.go`, also used by `K8sInstallerConfigStatus`)
  - `InstallerReference` (`apis/infrastructure/v1beta1/byomachine_types.go`)
- Controllers must always look up referenced objects in the referencing resource's own namespace and restrict dynamic references (such as `InstallerReference`) to an explicit GVK allowlist (`K8sInstallerConfigTemplate` in `infrastructure.cluster.x-k8s.io/v1beta1`).

### 3. Clean up resources created in shared namespaces on parent deletion

Any controller that creates a resource in a shared namespace (such as `kube-system`) on behalf of a namespaced resource must guarantee cleanup when the parent resource is deleted, for example by using a finalizer.

- `BootstrapKubeconfigReconciler` creates a `bootstrap.kubernetes.io/token` `Secret` in `kube-system` and registers `BootstrapKubeconfigFinalizer` (`bootstrapkubeconfig.infrastructure.cluster.x-k8s.io`) so deleting a `BootstrapKubeconfig` deletes only its own token `Secret` in `kube-system` without affecting other tenants' tokens.
- Cleanup must tolerate the target resource already being absent (for example, after `ByoAdmission` deletes a used token or the token cleaner removes an expired one) so parent deletion never stalls.

### 4. Do not cache `Secret`s in the controller manager or grant `secrets` `list`/`watch`

The controller manager runs across all tenant namespaces. To minimize the blast radius of the manager process and avoid holding all cluster `Secret`s in memory:

- `managerClientOptions()` in `main.go` disables caching for `&corev1.Secret{}` so controllers read only the specific `Secret`s they need directly from the API server via `get`.
- `config/rbac/role.yaml` (`manager-role`) must not include `list`, `watch`, or `*` verbs on `secrets`, and must not include `*` wildcards on `infrastructure.cluster.x-k8s.io` resources or verbs.
- Both constraints are verified by unit tests (`main_test.go` and `controllers/infrastructure/multitenancy_test.go`).

## Regression tests

`controllers/infrastructure/multitenancy_test.go` verifies these invariants in envtest with two tenant namespaces (`tenant-a` and `tenant-b`):

- A host registered in `tenant-a` (`byoh:host:tenant-a:host1`) receives `Forbidden` for `ByoHost` (`get`, `list`, `watch`, `update`, `patch`), `ByoHost/status` (`get`, `update`, `patch`), `Secret` (`get`, `list`, `watch`), and `events.k8s.io/Event` (`create`) in `tenant-b`.
- A `ByoMachine` in `tenant-a` cannot resolve a `K8sInstallerConfigTemplate` that exists only in `tenant-b` (`NotFound`) and rejects disallowed `installerRef` kinds such as `Secret`.
- Deleting a `BootstrapKubeconfig` in `tenant-a` deletes its `kube-system` bootstrap token `Secret` while leaving `tenant-b`'s token `Secret` intact.
- `config/rbac/kustomization.yaml` contains only the allowlisted `ClusterRoleBinding` for `byoh:hosts` / `system:bootstrappers:byoh`, and `config/rbac/role.yaml` does not grant `secrets` `list`/`watch` or `infrastructure.cluster.x-k8s.io` wildcards.
