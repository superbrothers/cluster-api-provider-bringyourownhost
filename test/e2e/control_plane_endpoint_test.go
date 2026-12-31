// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

// nolint: testpackage
package e2e

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	// controlPlaneEndpointIPVariable is the variable of the cluster templates
	// for the address of the control plane.
	controlPlaneEndpointIPVariable = "CONTROL_PLANE_ENDPOINT_IP"
	// keepalivedConfigPath is the path to the config of keepalived in the hosts.
	keepalivedConfigPath = "/etc/keepalived/keepalived.conf"
	// keepalivedDropInDir is the directory of the drop-ins of the systemd unit
	// of keepalived in the hosts.
	keepalivedDropInDir = "/etc/systemd/system/keepalived.service.d"
	// maxVirtualRouterID is the maximum ID that is also the last octet of an
	// address of a host.
	maxVirtualRouterID = 254
)

// startControlPlaneEndpoint runs keepalived with
// examples/control-plane-endpoint.conf on the control plane hosts, as an
// administrator does when preparing them, and sets the IP that they share to
// CONTROL_PLANE_ENDPOINT_IP for the cluster templates. Pass all the hosts that
// can become control plane machines. The hosts have the IP only while their API
// servers are healthy.
func (h *byoHosts) startControlPlaneEndpoint(ctx context.Context, controlPlaneHosts []string) {
	example, err := os.ReadFile(filepath.Join("..", "..", "examples", "control-plane-endpoint.conf"))
	Expect(err).NotTo(HaveOccurred())
	config := string(example)

	// The ID is random, as the tests of other working trees may run on the same
	// network at the same time.
	virtualRouterID := rand.IntN(maxVirtualRouterID) + 1 //nolint:gosec
	ip := controlPlaneEndpointIP(ctx, h.dockerClient, byoHostNetwork, virtualRouterID)
	for old, value := range map[string]string{
		"virtual_router_id 51": fmt.Sprintf("virtual_router_id %d", virtualRouterID),
		"192.0.2.10/32":        ip + "/32",
	} {
		Expect(strings.Count(config, old)).To(Equal(1), "the example must have %q once", old)
		config = strings.Replace(config, old, value, 1)
	}

	for _, host := range controlPlaneHosts {
		Expect(copyBytesToContainer(ctx, h.dockerClient, host, keepalivedConfigPath, []byte(config), execFileModeReadable)).To(Succeed())
		_, _, err := execInContainer(ctx, h.dockerClient, host, shellCommand("mkdir -p "+keepalivedDropInDir+
			" && printf '[Service]\\nRestart=always\\n' > "+keepalivedDropInDir+"/restart.conf"+
			" && systemctl daemon-reload && systemctl enable --now keepalived"))
		Expect(err).NotTo(HaveOccurred())
	}
	h.controlPlaneHosts = controlPlaneHosts
	h.controlPlaneEndpointIP = ip
	Expect(os.Setenv(controlPlaneEndpointIPVariable, ip)).To(Succeed())
}

// controlPlaneEndpointIP returns the IP for the ID in the last /24 of the IPv4
// subnet of the docker network. Docker gives the addresses to the containers
// from the start of the subnet, so they do not reach it.
func controlPlaneEndpointIP(ctx context.Context, dockerClient *client.Client, networkName string, id int) string {
	inspect, err := dockerClient.NetworkInspect(ctx, networkName, network.InspectOptions{})
	Expect(err).NotTo(HaveOccurred())
	for _, config := range inspect.IPAM.Config {
		_, subnet, err := net.ParseCIDR(config.Subnet)
		Expect(err).NotTo(HaveOccurred())
		ip := subnet.IP.To4()
		if ip == nil {
			continue
		}
		ones, _ := subnet.Mask.Size()
		Expect(ones).To(BeNumerically("<", 24), "the subnet %s of the network %s is too small for the control plane endpoint", subnet, networkName) //nolint:mnd
		for i := range ip {
			ip[i] |= ^subnet.Mask[i]
		}
		ip[3] = byte(id)
		return ip.String()
	}
	Fail(fmt.Sprintf("the network %s has no IPv4 subnet", networkName))
	return ""
}

// controlPlaneEndpointHolders returns the control plane hosts that have the IP
// of the control plane endpoint.
func (h *byoHosts) controlPlaneEndpointHolders(ctx context.Context) ([]string, error) {
	holders := []string{}
	for _, host := range h.controlPlaneHosts {
		out, _, err := execInContainer(ctx, h.dockerClient, host, []string{"ip", "-4", "-oneline", "address", "show"})
		if err != nil {
			return nil, err
		}
		if strings.Contains(out, " "+h.controlPlaneEndpointIP+"/") {
			holders = append(holders, host)
		}
	}
	return holders, nil
}
