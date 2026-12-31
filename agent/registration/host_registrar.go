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
	CertInfo    *CertificateInfo
}

// Register is called on agent startup.
// It fetches the existing ByoHost (created by ByoAdmission when approving the
// initial CSR, or by an administrator when manual CSR approval is enabled) and
// updates its status with the host's network, platform, and agent details.
func (hr *HostRegistrar) Register(hostName, namespace string) error {
	klog.Info("Registering ByoHost")
	ctx := context.TODO()
	byoHost := &infrastructurev1beta1.ByoHost{}
	err := hr.K8sClient.Get(ctx, types.NamespacedName{Name: hostName, Namespace: namespace}, byoHost)
	if err != nil {
		klog.Errorf("error getting host %s in namespace %s, err=%v", hostName, namespace, err)
		return err
	}

	// run it at startup or reboot
	return hr.UpdateHost(ctx, byoHost)
}

// UpdateHost updates the host platform details and the agent info in the
// status of the host, and records the default network interface name for
// bootstrap templates.
func (hr *HostRegistrar) UpdateHost(ctx context.Context, byoHost *infrastructurev1beta1.ByoHost) error {
	helper, err := v1beta1patch.NewHelper(byoHost, hr.K8sClient)
	if err != nil {
		return err
	}

	hr.ByoHostInfo.DefaultNetworkInterfaceName = discoverDefaultNetworkInterface()

	klog.Info("Attach Host Platform details")
	if byoHost.Status.HostInfo, err = hr.getHostInfo(); err != nil {
		return err
	}

	byoHost.Status.AgentInfo = buildAgentInfo(hr.CertInfo)

	return helper.Patch(ctx, byoHost)
}

func buildAgentInfo(certInfo *CertificateInfo) *infrastructurev1beta1.AgentInfo {
	agentInfo := &infrastructurev1beta1.AgentInfo{
		Version: version.AgentVersion(),
	}
	if certInfo != nil {
		agentInfo.RegistrationID = certInfo.RegistrationID
		if !certInfo.NotAfter.IsZero() {
			notAfter := metav1.NewTime(certInfo.NotAfter.UTC())
			agentInfo.CertificateNotAfter = &notAfter
		}
	}
	return agentInfo
}

// discoverDefaultNetworkInterface returns the name of the network interface
// that holds the default gateway IP, or "" if it cannot be determined.
func discoverDefaultNetworkInterface() string {
	defaultIP, err := gateway.DiscoverInterface()
	if err != nil {
		return ""
	}

	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}

	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip.String() == defaultIP.String() {
				return iface.Name
			}
		}
	}
	return ""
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
