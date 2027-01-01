# Troubleshooting Tips for Kubernetes Cluster API Provider Bring Your Own Host (BYOH)

This section includes tips to help you to troubleshoot common problems that you might encounter when installing Kubernetes Cluster API Provider BYOH.

## No k8s support for OS

### Problem

The default installer does not support the OS or the architecture of the host. The manager logs `failed to create installer instance` with the error `No k8s support for OS`, and the K8sInstallerConfig does not become ready, so the ByoMachine waits for it.

### Solution

Check the OSes and the architectures that the default installer supports in [installer](./installer.md). For the other hosts, install the Kubernetes components on the host manually, run the agent with the `--skip-installation` flag, and do not set `installerRef` in the ByoMachineTemplate.

## A ByoMachine does not get a host

### Problem

A Machine stays in the `Provisioning` phase, and the condition `BYOHostReady` of its ByoMachine is `False` with the reason `BYOHostsUnavailable`. The ByoMachine also has the event `No available ByoHost`.

### Solution

A ByoMachine takes only a ByoHost that is in its namespace, is free, and has the labels in its `spec.selector`. Compare the selector with the hosts:

```shell
kubectl -n <namespace> get byomachine <name> -o jsonpath='{.spec.selector}{"\n"}'
kubectl -n <namespace> get byohosts --show-labels
```

- When a free host does not have the labels, add them, for example with `kubectl -n <namespace> label byohost <name> role=worker`.
- When all the hosts have a `BYOMACHINE`, register another host, or wait until a host is reset. A rollout of the control plane with `maxSurge: 1` needs a spare host (see [Create workload cluster](getting_started.md#create-workload-cluster)).
- When the host is in another namespace, register it again in the namespace of the cluster (see [Registering a host again](host_registration.md#registering-a-host-again)).

The ByoMachine takes a host that becomes available without any other action.

## Github rate-limiting issue during clusterctl init

### Problem

During `clusterctl init -i byoh`, sometimes we might face github rate limit error and unable to pull providers.

### Solution

To fix it set environment variable `GITHUB_TOKEN` and fetch its value from github. To create new `GITHUB_TOKEN` refer [this doc](https://docs.github.com/en/authentication/keeping-your-account-and-data-secure/creating-a-personal-access-token).
