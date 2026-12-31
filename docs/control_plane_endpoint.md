# Control plane endpoint

The control plane endpoint is the address that the nodes, the management cluster and the users reach the API servers of a workload cluster at. BYOH does not provide it: prepare one for your environment, and pass it to the cluster templates in `CONTROL_PLANE_ENDPOINT_IP` and `CONTROL_PLANE_ENDPOINT_PORT` (default `6443`).

This document describes what the endpoint has to do, and an example that keeps it on the control plane hosts with [keepalived](https://www.keepalived.org/).

## Requirements

- The hosts and the management cluster can reach the endpoint.
- It sends the requests only to API servers that are healthy, for example by checking `/readyz`. A rollout of the control plane stops the API server of a host before it resets the host.
- It works before the cluster has a CNI and nodes that are ready. `kubeadm init` uses it as soon as the first API server starts.
- It does not change during the life of the cluster. The endpoint of a cluster cannot be changed after the cluster is created.

| Environment | Endpoint |
|---|---|
| One control plane machine | The IP of the host. A rollout that moves the control plane to another host is not possible |
| A load balancer outside the hosts | The IP of the load balancer, with all the hosts that can become control plane machines as its backends |
| Three or more control plane machines on one subnet, without a load balancer | An IP that the hosts share, as in the example below |

The endpoint is only for the API servers. For the Services of `type: LoadBalancer` in the workload cluster, install an implementation in the cluster separately.

## Example: an IP that the control plane hosts share

keepalived runs as a systemd service on each control plane host and gives the IP to one host whose API server is healthy. When the API server of that host stops, the host gives up the IP, and another host takes it over in a few seconds.

keepalived does not depend on Kubernetes. `kubeadm reset` does not stop it, so a host that BYOH resets does not keep the IP, and the host is ready for the next Machine without setting it up again.

### Prerequisites

- The control plane hosts are on the same subnet, and the network lets them exchange VRRP (IP protocol 112, multicast to `224.0.0.18`). Many cloud networks do not.
- An unused IP in the subnet, which DHCP does not give to other machines.
- A virtual router ID (1-255) that no other VRRP router on the network uses, including the hosts of your other clusters.

### Prepare the hosts

Do this on every host that can become a control plane machine, including the spare hosts, before you create the cluster:

1. Install keepalived, and curl for the health check:

   ```shell
   sudo apt-get update
   sudo apt-get install -y keepalived curl
   ```

2. Copy [examples/control-plane-endpoint.conf](../examples/control-plane-endpoint.conf) to `/etc/keepalived/keepalived.conf` on the host, and change these values. They are the same on all the hosts, except for the name of the interface when it differs:

   | Value | Example | Change to |
   |---|---|---|
   | `interface` | `eth0` | The network interface of the host |
   | `virtual_router_id` | `51` | The virtual router ID |
   | `virtual_ipaddress` | `192.0.2.10/32` | The IP, with `/32` |

3. Let systemd restart keepalived when it crashes. The package does not, and a host whose keepalived is not running keeps the IP even after another host has taken it over. keepalived removes the IP when it starts:

   ```shell
   sudo mkdir -p /etc/systemd/system/keepalived.service.d
   printf '[Service]\nRestart=always\n' | sudo tee /etc/systemd/system/keepalived.service.d/restart.conf
   sudo systemctl daemon-reload
   ```

4. Check the file, and start keepalived. The check prints nothing when the file is valid:

   ```shell
   sudo keepalived --config-test
   sudo systemctl enable keepalived
   sudo systemctl restart keepalived
   ```

No host has the IP until the first API server starts. Then create the cluster with the IP in `CONTROL_PLANE_ENDPOINT_IP`, as in [Create workload cluster](getting_started.md#create-workload-cluster).

### Check the endpoint

One of the control plane hosts has the IP:

```shell
ip -4 address show | grep 192.0.2.10
```

The API server answers at it:

```shell
curl -k https://192.0.2.10:6443/readyz
```

When no host has the IP, see `journalctl -u keepalived` on the hosts. `VRRP_Script(apiserver) failed` means that the API server of the host is not healthy.

### Rollouts

A rollout of the control plane, such as an upgrade of Kubernetes, replaces the machines one by one. The API is unavailable at the endpoint for a few seconds when the machine on the host that has the IP is deleted: Cluster API removes its etcd member first, which stops its API server, and keepalived moves the IP after three failed checks.

### Using a host for something else

BYOH does not remove keepalived. Reinstall the OS before you use a control plane host for another purpose.
