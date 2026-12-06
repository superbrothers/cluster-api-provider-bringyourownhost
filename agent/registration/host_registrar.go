// Copyright 2021 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package registration

import (
	"context"
	"fmt"
	"net"
	"os"
	"runtime"
	"strings"

	"github.com/jackpal/gateway"
	"github.com/pkg/errors"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/agent/version"
	infrastructurev1beta1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	klog "k8s.io/klog/v2"
	v1beta1patch "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/patch"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var (
	// LocalHostRegistrar is a HostRegistrar that registers the local host.
	LocalHostRegistrar *HostRegistrar
)

// HostInfo contains information about the host network interface.
type HostInfo struct {
	DefaultNetworkInterfaceName string
}

// HostRegistrar used to register a host.
type HostRegistrar struct {
	K8sClient   client.Client
	ByoHostInfo HostInfo
}

// Register is called on agent startup
// This function registers the byohost as available capacity in the management cluster
// If the CR is already present, we consider this to be a restart / reboot of the agent process
func (hr *HostRegistrar) Register(hostName, namespace string, hostLabels map[string]string) error {
	klog.Info("Registering ByoHost")
	ctx := context.TODO()
	byoHost := &infrastructurev1beta1.ByoHost{}
	err := hr.K8sClient.Get(ctx, types.NamespacedName{Name: hostName, Namespace: namespace}, byoHost)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			klog.Errorf("error getting host %s in namespace %s, err=%v", hostName, namespace, err)
			return err
		}
		byoHost = &infrastructurev1beta1.ByoHost{
			TypeMeta: metav1.TypeMeta{
				Kind:       "ByoHost",
				APIVersion: "infrastructure.cluster.x-k8s.io/v1beta1",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      hostName,
				Namespace: namespace,
				Labels:    hostLabels,
			},
			Spec:   infrastructurev1beta1.ByoHostSpec{},
			Status: infrastructurev1beta1.ByoHostStatus{},
		}
		err = hr.K8sClient.Create(ctx, byoHost)
		if err != nil {
			klog.Errorf("error creating host %s in namespace %s, err=%v", hostName, namespace, err)
			return err
		}
	}

	// run it at startup or reboot
	return hr.UpdateHost(ctx, byoHost)
}

// UpdateHost updates the network interface, the host platform details and the
// agent info in the status of the host
func (hr *HostRegistrar) UpdateHost(ctx context.Context, byoHost *infrastructurev1beta1.ByoHost) error {
	klog.Info("Add Network Info")
	helper, err := v1beta1patch.NewHelper(byoHost, hr.K8sClient)
	if err != nil {
		return err
	}

	byoHost.Status.Network = hr.GetNetworkStatus()

	klog.Info("Attach Host Platform details")
	if byoHost.Status.HostInfo, err = hr.getHostInfo(); err != nil {
		return err
	}

	byoHost.Status.AgentInfo = &infrastructurev1beta1.AgentInfo{
		Version: version.AgentVersion(),
	}

	return helper.Patch(ctx, byoHost)
}

// GetNetworkStatus returns the network interface(s) status for the host
func (hr *HostRegistrar) GetNetworkStatus() []infrastructurev1beta1.NetworkStatus {
	Network := make([]infrastructurev1beta1.NetworkStatus, 0)

	defaultIP, err := gateway.DiscoverInterface()
	if err != nil {
		return Network
	}

	ifaces, err := net.Interfaces()
	if err != nil {
		return Network
	}

	for _, iface := range ifaces {
		netStatus := infrastructurev1beta1.NetworkStatus{}

		if iface.Flags&net.FlagUp > 0 {
			netStatus.Connected = true
		}

		netStatus.MACAddr = iface.HardwareAddr.String()
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}

		netStatus.NetworkInterfaceName = iface.Name
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip.String() == defaultIP.String() {
				netStatus.IsDefault = true
				hr.ByoHostInfo.DefaultNetworkInterfaceName = netStatus.NetworkInterfaceName
			}
			netStatus.IPAddrs = append(netStatus.IPAddrs, addr.String())
		}
		Network = append(Network, netStatus)
	}
	return Network
}

// getHostInfo gets the host platform details.
func (hr *HostRegistrar) getHostInfo() (infrastructurev1beta1.HostInfo, error) {
	hostInfo := infrastructurev1beta1.HostInfo{
		Architecture:    runtime.GOARCH,
		OperatingSystem: runtime.GOOS,
	}

	osRel, err := getOSRelease(os.ReadFile)
	if err != nil {
		return hostInfo, errors.Wrap(err, "failed to get host operating system information")
	}
	hostInfo.OSImage = osRel.prettyName
	hostInfo.OSID = osRel.id
	hostInfo.OSVersionID = osRel.versionID
	return hostInfo, nil
}

const unknownOSImage = "Unknown"

type osRelease struct {
	prettyName string
	id         string
	versionID  string
}

// getOSRelease reads PRETTY_NAME, ID, and VERSION_ID from /etc/os-release,
// falling back to /usr/lib/os-release.
func getOSRelease(readFile func(string) ([]byte, error)) (osRelease, error) {
	data, err := readFile("/etc/os-release")
	if err != nil && os.IsNotExist(err) {
		// /usr/lib/os-release in stateless systems like Clear Linux
		data, err = readFile("/usr/lib/os-release")
	}
	if err != nil {
		return osRelease{}, fmt.Errorf("error opening file: %w", err)
	}
	return parseOSRelease(data), nil
}

// parseOSRelease parses key=value pairs according to the os-release specification.
func parseOSRelease(data []byte) osRelease {
	var info osRelease
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		val = unquoteOSReleaseValue(val)
		switch key {
		case "PRETTY_NAME":
			info.prettyName = val
		case "ID":
			info.id = val
		case "VERSION_ID":
			info.versionID = val
		}
	}
	if info.prettyName == "" {
		info.prettyName = unknownOSImage
	}
	return info
}

// unquoteOSReleaseValue strips surrounding single or double quotes from an
// os-release value and unescapes backslash-escaped characters in double-quoted
// values.
func unquoteOSReleaseValue(val string) string {
	if inner, ok := strings.CutPrefix(val, `"`); ok {
		if inner, ok = strings.CutSuffix(inner, `"`); ok {
			return unescapeDoubleQuoted(inner)
		}
	}
	if inner, ok := strings.CutPrefix(val, `'`); ok {
		if inner, ok = strings.CutSuffix(inner, `'`); ok {
			return inner
		}
	}
	return val
}

func unescapeDoubleQuoted(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
