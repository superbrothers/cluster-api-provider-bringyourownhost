# Multitenancy design invariants

This document describes the multitenancy model of Cluster API Provider BYOH and the design invariants that changes to APIs, controllers, and RBAC manifests must preserve.

See [host registration and permissions](host_registration.md) for the full registration flow and identity permissions, and [host lifecycle](host_lifecycle.md) for how hosts are attached to machines and reset.

## Deployment assumptions and threat model

Cluster API Provider BYOH is designed for private, closed networks rather than direct internet exposure.

- Host agents connect directly to the management cluster `kube-apiserver` without a dedicated API gateway or reverse proxy. Access control and auditing rely on standard Kubernetes mechanisms such as RBAC, `ValidatingAdmissionPolicy`, API Priority and Fairness (APF), and Audit Logging.
- Write access in the management cluster to `ByoHost.spec`, referenced bootstrap/installation `Secret`s, or `K8sInstallerConfig` objects is equivalent to `root` access on the target host, because the host agent executes the bootstrap and installation instructions referenced by those objects as `root`. Restrict write permissions on those resources to trusted administrators and controllers.

## Tenant boundary

A Kubernetes **namespace** is the tenant boundary in the management cluster.

- Each host authenticates as `byoh:host:<namespace>:<hostname>:<registrationID>` in the group `byoh:hosts`. `ByoAdmission` creates the host's `ByoHost` on initial registration and verifies that the `ByoHost` still exists before approving certificate renewal CSRs; the host itself can only read `ByoHost`s in `<namespace>`, update the status of its own `ByoHost`, and emit events in `<namespace>`.
- `ByoMachine` selects only `ByoHost`s in its own namespace and resolves its `spec.installerRef` only in its own namespace.
- While a `ByoHost` is attached to a `ByoMachine`, the host is granted `get` access only to that `ByoMachine`'s bootstrap and installation `Secret`s in the same namespace via a dedicated `Role` and `RoleBinding` (`byoh-secret-reader-<ByoMachine name>`).
- `ValidatingAdmissionPolicy` `byoh-restrict-csr-creation` restricts `CertificateSigningRequest` creation by `byoh:hosts` and `system:bootstrappers:byoh` to the `kubernetes.io/kube-apiserver-client` signer and `client auth` usages.
- Two tenants in different namespaces must not be able to read, modify, or interfere with each other's `ByoHost`s, `Secret`s, `Event`s, installer templates, or bootstrap tokens.

### Operational boundaries and exceptions

- **Host reuse pools (`status.lastReset`)**: Reset completion is reported by the host agent itself via `ByoHost.status.lastReset`. Because the management cluster cannot independently verify host state after reset, automatic host reuse is only appropriate among clusters of the same trust level. Separate namespaces should be used to isolate host reuse pools across different trust levels.
- **Cluster-scoped CSR visibility**: `CertificateSigningRequest` is a cluster-scoped resource in Kubernetes, so RBAC cannot restrict read visibility to a single tenant namespace in a direct-to-`kube-apiserver` architecture. Cross-tenant CSR metadata visibility is an explicit exception to the namespace tenant boundary.

## Design invariants

### 1. Do not add `ClusterRoleBinding`s for namespace-scoped resources to host or bootstrap groups

`byoh:hosts` and `system:bootstrappers:byoh` must never be granted permissions on namespace-scoped resources via a `ClusterRoleBinding`.

- The only `ClusterRoleBinding` allowed for these groups in `config/rbac/` is `byoh-csr-creator-clusterrole-binding` (`config/rbac/byoh_csr_creator_clusterrolebinding.yaml`), because `CertificateSigningRequest` is a cluster-scoped resource.
- All namespace-scoped permissions for hosts (such as `byoh-byohost-editor-role` and `byoh-secret-reader-<ByoMachine name>`) must be bound per namespace with a `RoleBinding` targeting the specific host user `byoh:host:<namespace>:<hostname>:<registrationID>`.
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

- `BootstrapKubeconfigReconciler` creates a `bootstrap.kubernetes.io/token` `Secret` in `kube-system` and registers `BootstrapKubeconfigFinalizer` (`bootstrapkubeconfig.infrastructure.cluster.x-k8s.io`) so deleting a `BootstrapKubeconfig` deletes only its own token `Secret` in `kube-system` without affecting other tenants' tokens. The `Secret` with the bootstrap kubeconfig is in the namespace of the `BootstrapKubeconfig`, which owns it.
- Cleanup must tolerate the target resource already being absent (for example, after `ByoAdmission` deletes a used token or the token cleaner removes an expired one) so parent deletion never stalls.

### 4. Do not cache `Secret`s in the controller manager or grant `secrets` `list`/`watch`

The controller manager runs across all tenant namespaces. To minimize the blast radius of the manager process and avoid holding all cluster `Secret`s in memory:

- `managerClientOptions()` in `main.go` disables caching for `&corev1.Secret{}` so controllers read only the specific `Secret`s they need directly from the API server via `get`.
- `config/rbac/role.yaml` (`manager-role`) must not include `list`, `watch`, or `*` verbs on `secrets`, and must not include `*` wildcards on `infrastructure.cluster.x-k8s.io` resources or verbs.
- Both constraints are verified by unit tests (`main_test.go` and `controllers/infrastructure/multitenancy_test.go`).

### 5. Keep `ByoHost` creation in `ByoAdmission` and restrict host CSR creation

Hosts must not be granted `create` (or `delete` or spec `update`) permission on `ByoHost`, so that deleting a `ByoHost` immediately prevents a removed or compromised host from recreating it or renewing its certificate.

- `ByoAdmission` creates the `ByoHost` (when absent) and the per-host `RoleBinding` (`byohost-editor-<hostname>`) before approving an initial bootstrap CSR, and denies renewal CSRs when the `ByoHost` does not exist or is being deleted.
- Both `config/rbac/byoh_byohost_editor_role.yaml` and `ByoHostValidator` (`apis/infrastructure/v1beta1/byohost_webhook.go`) reject `ByoHost` `create`, non-status `update`, and `delete` requests from `byoh:hosts`.
- `config/rbac/csr_creation_policy.yaml` and `config/rbac/csr_creation_policy_binding.yaml` deploy the `ValidatingAdmissionPolicy` `byoh-restrict-csr-creation` so `byoh:hosts` and `system:bootstrappers:byoh` can only create CSRs with `signerName == 'kubernetes.io/kube-apiserver-client'` and `client auth` usages.

## Regression tests

`controllers/infrastructure/multitenancy_test.go` and `controllers/infrastructure/byoadmission_controller_test.go` verify these invariants in envtest with two tenant namespaces (`tenant-a` and `tenant-b`):

- A host registered in `tenant-a` (`byoh:host:tenant-a:host1`) receives `Forbidden` for `ByoHost` (`create`, `get`, `list`, `watch`, `update`, `patch`), `ByoHost/status` (`get`, `update`, `patch`), `Secret` (`get`, `list`, `watch`), and `events.k8s.io/Event` (`create`) in `tenant-b`, and cannot create `ByoHost`s in `tenant-a` either.
- `ByoAdmission` creates `ByoHost` on initial registration, denies renewal CSRs once the `ByoHost` is deleted, and `ValidatingAdmissionPolicy` `byoh-restrict-csr-creation` rejects CSRs from `byoh:hosts` or `system:bootstrappers:byoh` that use other signers or usages.
- A `ByoMachine` in `tenant-a` cannot resolve a `K8sInstallerConfigTemplate` that exists only in `tenant-b` (`NotFound`) and rejects disallowed `installerRef` kinds such as `Secret`.
- Deleting a `BootstrapKubeconfig` in `tenant-a` deletes its `kube-system` bootstrap token `Secret` while leaving `tenant-b`'s token `Secret` intact.
- `config/rbac/kustomization.yaml` contains only the allowlisted `ClusterRoleBinding` for `byoh:hosts` / `system:bootstrappers:byoh`, and `config/rbac/role.yaml` does not grant `secrets` `list`/`watch` or `infrastructure.cluster.x-k8s.io` wildcards.
