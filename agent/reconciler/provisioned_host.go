// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"bufio"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	pkgerrors "github.com/pkg/errors"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/agent/cloudinit"
	apimachineryyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/yaml"
)

const (
	defaultKubeletConfPath       = "/etc/kubernetes/kubelet.conf"
	defaultKubeletClientCertPath = "/var/lib/kubelet/pki/kubelet-client-current.pem"
	defaultKubeAPIServerManifest = "/etc/kubernetes/manifests/kube-apiserver.yaml"
	defaultEtcdManifest          = "/etc/kubernetes/manifests/etcd.yaml"
	defaultEtcdMemberDir         = "/var/lib/etcd/member"
	bootstrapCACertPath          = "/etc/kubernetes/pki/ca.crt"
	bootstrapKubeadmConfigDir    = "/run/kubeadm/"
	kubeadmJoinConfigurationKind = "JoinConfiguration"
	caCertHashPrefix             = "sha256:"
	sha256HexLength              = 64
	pemCertificateBlockType      = "CERTIFICATE"
)

// ProvisionedHostDetector detects whether the local host is already provisioned
// as a Kubernetes node and verifies its cluster identity against a bootstrap
// script using the cluster CA SPKI SHA-256 hash.
type ProvisionedHostDetector struct {
	KubeletConfPath         string
	KubeletClientCertPath   string
	ControlPlaneMarkerPaths []string
}

// DefaultProvisionedHostDetector returns a ProvisionedHostDetector configured
// with the standard kubeadm paths on the host.
func DefaultProvisionedHostDetector() *ProvisionedHostDetector {
	return &ProvisionedHostDetector{
		KubeletConfPath:       defaultKubeletConfPath,
		KubeletClientCertPath: defaultKubeletClientCertPath,
		ControlPlaneMarkerPaths: []string{
			defaultKubeAPIServerManifest,
			defaultEtcdManifest,
			defaultEtcdMemberDir,
		},
	}
}

// NewProvisionedHostDetectorWithRoot returns a ProvisionedHostDetector whose
// paths are rooted under rootDir.
func NewProvisionedHostDetectorWithRoot(rootDir string) *ProvisionedHostDetector {
	return &ProvisionedHostDetector{
		KubeletConfPath:       filepath.Join(rootDir, defaultKubeletConfPath),
		KubeletClientCertPath: filepath.Join(rootDir, defaultKubeletClientCertPath),
		ControlPlaneMarkerPaths: []string{
			filepath.Join(rootDir, defaultKubeAPIServerManifest),
			filepath.Join(rootDir, defaultEtcdManifest),
			filepath.Join(rootDir, defaultEtcdMemberDir),
		},
	}
}

// IsProvisioned reports whether the host already has Kubernetes node files
// (both kubelet.conf and kubelet-client-current.pem) or any control-plane
// marker files.
func (d *ProvisionedHostDetector) IsProvisioned() (bool, error) {
	kubeletConfExists, err := pathExists(d.KubeletConfPath)
	if err != nil {
		return false, pkgerrors.Wrapf(err, "failed to stat %s", d.KubeletConfPath)
	}
	kubeletCertExists, err := pathExists(d.KubeletClientCertPath)
	if err != nil {
		return false, pkgerrors.Wrapf(err, "failed to stat %s", d.KubeletClientCertPath)
	}
	if kubeletConfExists && kubeletCertExists {
		return true, nil
	}

	for _, markerPath := range d.ControlPlaneMarkerPaths {
		exists, markerErr := pathExists(markerPath)
		if markerErr != nil {
			return false, pkgerrors.Wrapf(markerErr, "failed to stat %s", markerPath)
		}
		if exists {
			return true, nil
		}
	}

	return false, nil
}

// VerifyBootstrapCA verifies that the cluster CA in kubelet.conf matches a
// cluster CA hash in the given cloud-init bootstrap script. It returns nil if
// they match, or an error describing why verification failed.
func (d *ProvisionedHostDetector) VerifyBootstrapCA(bootstrapScript string) error {
	hostHashes, err := d.ClusterCACertHashes()
	if err != nil {
		return pkgerrors.Wrap(err, "failed to read cluster CA hash from kubelet.conf")
	}

	bootstrapHashes, err := ExtractBootstrapCACertHashes(bootstrapScript)
	if err != nil {
		return pkgerrors.Wrap(err, "failed to extract cluster CA hash from bootstrap secret")
	}

	for _, h := range hostHashes {
		if slices.Contains(bootstrapHashes, h) {
			return nil
		}
	}

	return fmt.Errorf("host cluster CA hash (%s) does not match bootstrap secret CA hash (%s)",
		strings.Join(hostHashes, ","), strings.Join(bootstrapHashes, ","))
}

// ClusterCACertHashes reads the cluster CA certificate(s) referenced by
// KubeletConfPath and returns their SPKI SHA-256 hashes in kubeadm
// ("sha256:<hex>") format.
func (d *ProvisionedHostDetector) ClusterCACertHashes() ([]string, error) {
	if d.KubeletConfPath == "" {
		return nil, errors.New("kubelet.conf path is empty")
	}
	cfg, err := clientcmd.LoadFromFile(d.KubeletConfPath)
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "failed to load %s", d.KubeletConfPath)
	}

	cluster, err := selectCluster(cfg)
	if err != nil {
		return nil, err
	}

	var caPEM []byte
	switch {
	case len(cluster.CertificateAuthorityData) > 0:
		caPEM = cluster.CertificateAuthorityData
	case cluster.CertificateAuthority != "":
		caPath := cluster.CertificateAuthority
		if !filepath.IsAbs(caPath) {
			caPath = filepath.Join(filepath.Dir(d.KubeletConfPath), caPath)
		}
		caPEM, err = os.ReadFile(caPath)
		if err != nil {
			return nil, pkgerrors.Wrapf(err, "failed to read CA certificate file %s", caPath)
		}
	default:
		return nil, fmt.Errorf("no certificate authority configured in %s", d.KubeletConfPath)
	}

	return spkiSHA256HashesFromPEM(caPEM)
}

// ExtractBootstrapCACertHashes extracts cluster CA SPKI SHA-256 hashes
// ("sha256:<hex>") from a CAPI KubeadmConfig cloud-init bootstrap script.
// It supports both kubeadm join configs (discovery.bootstrapToken.caCertHashes)
// and kubeadm init configs (write_files entry for /etc/kubernetes/pki/ca.crt).
func ExtractBootstrapCACertHashes(bootstrapScript string) ([]string, error) {
	files, err := cloudinit.ParseWriteFiles(bootstrapScript)
	if err != nil {
		return nil, err
	}

	var hashes []string
	for _, f := range files {
		cleanPath := filepath.Clean(f.Path)
		switch {
		case cleanPath == bootstrapCACertPath:
			pemHashes, pemErr := spkiSHA256HashesFromPEM([]byte(f.Content))
			if pemErr != nil {
				return nil, pkgerrors.Wrapf(pemErr, "failed to parse %s in bootstrap secret", bootstrapCACertPath)
			}
			hashes = appendUniqueHashes(hashes, pemHashes)
		case strings.HasPrefix(cleanPath, bootstrapKubeadmConfigDir):
			joinHashes := extractJoinConfigCACertHashes(f.Content)
			hashes = appendUniqueHashes(hashes, joinHashes)
		}
	}

	if len(hashes) == 0 {
		return nil, errors.New("no cluster CA certificate hash found in bootstrap script")
	}
	return hashes, nil
}

type kubeadmJoinConfig struct {
	Kind      string `json:"kind"`
	Discovery struct {
		BootstrapToken *struct {
			CACertHashes []string `json:"caCertHashes"`
		} `json:"bootstrapToken"`
	} `json:"discovery"`
}

func extractJoinConfigCACertHashes(content string) []string {
	reader := apimachineryyaml.NewYAMLReader(bufio.NewReader(strings.NewReader(content)))
	var hashes []string
	for {
		docBytes, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			break
		}

		var cfg kubeadmJoinConfig
		if unmarshalErr := yaml.Unmarshal(docBytes, &cfg); unmarshalErr != nil {
			continue
		}
		if cfg.Kind != "" && cfg.Kind != kubeadmJoinConfigurationKind {
			continue
		}
		if cfg.Discovery.BootstrapToken == nil {
			continue
		}
		for _, raw := range cfg.Discovery.BootstrapToken.CACertHashes {
			if normalized, ok := normalizeCACertHash(raw); ok {
				hashes = appendUniqueHashes(hashes, []string{normalized})
			}
		}
	}
	return hashes
}

func normalizeCACertHash(raw string) (string, bool) {
	normalized := strings.ToLower(strings.TrimSpace(raw))
	if !strings.HasPrefix(normalized, caCertHashPrefix) {
		return "", false
	}
	hexPart := strings.TrimPrefix(normalized, caCertHashPrefix)
	if len(hexPart) != sha256HexLength {
		return "", false
	}
	if _, err := hex.DecodeString(hexPart); err != nil {
		return "", false
	}
	return normalized, true
}

func selectCluster(cfg *clientcmdapi.Config) (*clientcmdapi.Cluster, error) {
	if cfg.CurrentContext != "" {
		if ctx, ok := cfg.Contexts[cfg.CurrentContext]; ok && ctx != nil {
			if cluster, clusterOK := cfg.Clusters[ctx.Cluster]; clusterOK && cluster != nil {
				return cluster, nil
			}
		}
	}
	if len(cfg.Clusters) == 1 {
		for _, cluster := range cfg.Clusters {
			if cluster != nil {
				return cluster, nil
			}
		}
	}
	return nil, errors.New("unable to determine cluster in kubelet.conf")
}

func spkiSHA256HashesFromPEM(pemBytes []byte) ([]string, error) {
	var hashes []string
	rest := pemBytes
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != pemCertificateBlockType {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, pkgerrors.Wrap(err, "failed to parse x509 certificate")
		}
		sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
		hashes = appendUniqueHashes(hashes, []string{caCertHashPrefix + hex.EncodeToString(sum[:])})
	}
	if len(hashes) == 0 {
		return nil, errors.New("no valid x509 certificate found in PEM data")
	}
	return hashes, nil
}

func appendUniqueHashes(dst, src []string) []string {
	for _, h := range src {
		if !slices.Contains(dst, h) {
			dst = append(dst, h)
		}
	}
	return dst
}

func pathExists(path string) (bool, error) {
	if path == "" {
		return false, nil
	}
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}
