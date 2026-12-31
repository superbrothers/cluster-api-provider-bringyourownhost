# Upgrading

This document describes how to upgrade the provider and the host agents, which versions work together, and what to do for each minor version that needs more than installing the new release.

## Order and version skew

Upgrade in this order: the CRDs, the BYOH controller manager, and then the agent on each host.

| Manager | Agent | Supported |
|---|---|---|
| `v0.N` | `v0.N` | Yes |
| `v0.N` | `v0.N-1` | Yes, while you upgrade the agents |
| `v0.N` | `v0.N-2` or older | No. Upgrade one minor version at a time |
| `v0.N` | `v0.N+1` or newer | No. Upgrade the manager first |

- The CRDs come first because the API server drops the fields that the installed CRD does not have. A manager that runs with older CRDs loses what it writes to the new fields.
- The manager comes before the agents because it approves the certificates of the hosts. An older manager denies the certificate requests that it does not know.

## Upgrading from v0.6 to v0.7

`v0.7.0` adds a registration ID to the identity of each host (see [Registration ID](host_registration.md#registration-id)). The registered hosts get one automatically when their agents are upgraded to `v0.7.0`. You do not have to register them again, and their nodes keep running.

### Before you upgrade

- **`--certExpiryDuration` of the agents**: The manager denies a CSR for a certificate that is valid for longer than its `--max-host-cert-expiration`, 90 days by default. The default of the `v0.7.0` agent is also 90 days. If you set `--certExpiryDuration` to more than `7776000` (90 days), for example in `BYOH_HOSTAGENT_ARGS` of `/etc/default/byoh-hostagent`, remove or lower it before you upgrade the agent.
- **Removed flags of the agents**: `v0.7.0` removes `--label` and `--feature-gates`, which had no effect in `v0.6`. The `v0.7.0` agent does not start with them, so remove them, for example from `BYOH_HOSTAGENT_ARGS` of `/etc/default/byoh-hostagent`, before you upgrade the agent.
- **When the `v0.6` agents renew their certificates**: A `v0.6` agent requests 365 days unless `--certExpiryDuration` is set, so the `v0.7.0` manager denies its renewal. Upgrade each agent before it starts to renew its certificate, at 70% of the validity (about 255 days after the certificate was issued, for 365 days). If you cannot, set `--certExpiryDuration=7776000` on the `v0.6` agent, whose renewals the manager then approves. To see when the certificate of a host was issued and expires, run on the host:

  ```shell
  sudo openssl x509 -noout -dates -in /root/.byoh/pki/byoh-client-current.pem
  ```

- **BootstrapKubeconfigs**: `v0.7.0` keeps the bootstrap kubeconfig in a Secret instead of `status.bootstrapKubeconfigData`, which is removed. Change the scripts that read it as in [Create a BootstrapKubeconfig](host_registration.md#1-create-a-bootstrapkubeconfig). Delete the existing BootstrapKubeconfigs before you upgrade, as the `v0.7.0` manager creates a new bootstrap token for each one that it finds. This does not affect the registered hosts.
- **New hosts**: The `v0.7.0` manager registers new hosts only with the `v0.7.0` agent and a BootstrapKubeconfig that the `v0.7.0` manager has processed. Do not register hosts during the upgrade, and create the BootstrapKubeconfigs for new hosts after it.
- **Manual CSR approval**: With `MANUAL_CSR_APPROVAL=enable`, you have to set the registration ID of each host when you approve its CSR. See [Approving CSRs manually](host_registration.md#approving-csrs-manually).

### 1. Upgrade the CRDs and the manager

With clusterctl, set the same variables as when you installed the provider, such as `MANUAL_CSR_APPROVAL`, and run:

```shell
clusterctl upgrade apply --infrastructure byoh:v0.7.0
```

clusterctl applies the CRDs in `infrastructure-components.yaml` before the manager. If you apply the CRDs separately from the manager, for example with a GitOps tool, apply the CRDs first, and check that the ByoHost CRD has the new field before you upgrade the manager:

```shell
kubectl explain byohost.spec.registrationID
```

Do not upgrade the agents until the `v0.7.0` manager is running:

```shell
kubectl -n byoh-system rollout status deployment byoh-controller-manager
```

### 2. Upgrade the agents

Upgrade the agent on each host as in [Upgrading the agent](getting_started.md#upgrading-the-agent). Do not upgrade it while its host is being provisioned or deleted. Start with one host, and [check it](#3-check-that-the-hosts-have-migrated) before you upgrade the others.

When the `v0.7.0` agent starts with a certificate without a registration ID:

1. The agent generates a registration ID, and immediately creates a CSR whose common name has it, `byoh:host:<namespace>:<hostname>:<registrationID>`. It creates the CSR with its current certificate.
2. ByoAdmission sets `spec.registrationID` of the ByoHost, updates the RoleBinding of the host to the new identity, and approves the CSR.
3. The agent keeps the new certificate, and reports its registration ID and expiration time in `status.agentInfo`.

The old certificate loses access to the ByoHost in step 2. The running agent can take up to 5 minutes to use the new certificate for all its requests, and may log `Forbidden` errors until then.

### 3. Check that the hosts have migrated

```shell
kubectl get byohosts -A -o wide
```

- `REGISTRATIONID` is `spec.registrationID`. It is empty for a host that has not migrated.
- `CERTNOTAFTER` is when the current certificate of the agent expires, which the agent reports from `v0.7.0`.

`REGISTRATIONID` is set just before the certificate is issued, so also check that the agent uses the certificate with it. A host has migrated when the two IDs are the same:

```shell
kubectl get byohosts -A -o custom-columns='NAMESPACE:.metadata.namespace,NAME:.metadata.name,AGENTVERSION:.status.agentInfo.version,SPEC:.spec.registrationID,AGENT:.status.agentInfo.registrationID'
```

`status.agentInfo` is what the agent reports about itself. Use it to follow the upgrade, not to decide whether to trust a host.

### When a host does not migrate

| `SPEC` | `AGENT` | Cause and what to do |
|---|---|---|
| Empty | Empty | The agent is still `v0.6`, or its CSR is not approved. Upgrade the agent, and check the condition of its CSR with `kubectl get csr` and `kubectl get csr <name> -o jsonpath='{.status.conditions}'`. The agent tries again after you fix the cause. |
| Empty | Empty, and the agent logs `The kubeconfig does not use the certificate of the host that the agent keeps` | The agent does not renew the certificate in this kubeconfig, and so does not migrate it. [Register the host again](host_registration.md#registering-a-host-again). |
| Set | Empty or different | The certificate is not issued yet, or the agent stopped after ByoAdmission had set the ID and before it kept the certificate. If it stays so for more than 15 minutes, [register the host again](host_registration.md#registering-a-host-again). |

Do not set `spec.registrationID` yourself to migrate a host: the certificate that the host has does not match it, and the host loses access. This is how you [revoke the certificate of a host](host_registration.md#revoking-the-certificate-of-a-host).

### Downgrading

After a host has migrated, neither the `v0.6` manager nor the `v0.6` agent accepts its certificate, and `spec.registrationID` cannot be cleared. Do not downgrade them after the first host has migrated.

## Making the registration ID required

| Version | Hosts without a registration ID |
|---|---|
| `v0.7.0` | Work, and migrate when their agents are upgraded. `spec.registrationID` is optional |
| `v0.8.0` | Do not work. The ByoHost webhook requires `spec.registrationID`, and the identity without a registration ID is no longer accepted |
| `v0.9.0` | Same as `v0.8.0`. The schema of the CRD also requires `spec.registrationID` |

Migrate all the hosts with `v0.7` before you upgrade the manager to `v0.8.0`.
