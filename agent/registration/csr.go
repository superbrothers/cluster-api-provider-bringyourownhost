// Copyright 2022 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package registration

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-logr/logr"
	infrastructurev1beta1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/common/bootstraptoken"
	certv1 "k8s.io/api/certificates/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clientset "k8s.io/client-go/kubernetes"
	restclient "k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/client-go/util/cert"
	"k8s.io/client-go/util/certificate"
	"k8s.io/client-go/util/certificate/csr"
	"k8s.io/client-go/util/keyutil"
)

const (
	// ExpirationSeconds defines the default expiry time for host certificates
	// (90 days).
	ExpirationSeconds = 86400 * 90
	// ByoAdmission approves only the CSRs of this organization, with the
	// common name infrastructurev1beta1.HostUsernameWithRegistrationID.
	ByohCSROrg        = infrastructurev1beta1.HostsGroup
	DefaultConfigPath = ".byoh/config"
	// CertificateDirName is the directory next to the kubeconfig of the host
	// where the agent keeps the certificates of the host with their private
	// keys.
	CertificateDirName = "pki"
	// CertificatePairName is the prefix of the files of the certificates of
	// the host: each certificate and its private key are in
	// CertificatePairName-<time>.pem, and CertificatePairName-current.pem is
	// a symbolic link to the one in use, which the kubeconfig of the host
	// refers to.
	CertificatePairName = "byoh-client"
)

var (
	ConfigPath string
	// CSRApprovalTimeout defines the time to wait for certificate to
	// be issued. Currently set to 1 hour.
	CSRApprovalTimeout = 3600 * time.Second
)

type ByohCSR struct {
	bootstrapClientConfig *restclient.Config
	bootstrapClient       clientset.Interface
	PrivateKey            []byte
	configPath            string
	logger                logr.Logger
	expiryDuration        time.Duration
	registrationID        string
}

// NewByohCSR returns a ByohCSR instance for initial host registration with the
// given registration ID.
func NewByohCSR(bootstrapClientConfig *restclient.Config, logger logr.Logger, expiryDurationInSeconds int64, registrationID string) (*ByohCSR, error) {
	if !infrastructurev1beta1.IsValidRegistrationID(registrationID) {
		return nil, fmt.Errorf("registration ID %q is not valid", registrationID)
	}
	bootstrapClient, err := clientset.NewForConfig(bootstrapClientConfig)
	if err != nil {
		return nil, err
	}
	return &ByohCSR{
		bootstrapClientConfig: bootstrapClientConfig,
		bootstrapClient:       bootstrapClient,
		configPath:            GetBYOHConfigPath(),
		logger:                logger,
		expiryDuration:        time.Duration(expiryDurationInSeconds) * time.Second,
		registrationID:        registrationID,
	}, nil
}

// BootstrapKubeconfig will create a CertificateSigningRequest for the host
// its running on and once the CSR is approved it will keep the Certificate
// in the certificate store of the host and create a kubeconfig that refers to
// it, which will be used then by the host reconciler. The namespace and the
// host name are those of the ByoHost of the host.
func (bcsr *ByohCSR) BootstrapKubeconfig(namespace, hostName string) error {
	reqName, reqUID, err := bcsr.RequestBYOHClientCert(namespace, hostName)
	if err != nil {
		return err
	}
	bcsr.logger.Info("CSR request created", "name", reqName)
	// wait for certificate to be issued
	ctx, cancel := context.WithTimeout(context.TODO(), CSRApprovalTimeout)
	defer cancel()
	bcsr.logger.Info("waiting for client certificate to be issued")
	certData, err := csr.WaitForCertificate(ctx, bcsr.bootstrapClient, reqName, reqUID)
	if err != nil {
		return err
	}
	store, err := NewCertificateStore(bcsr.logger)
	if err != nil {
		return err
	}
	if _, err = store.Update(certData, bcsr.PrivateKey); err != nil {
		return err
	}
	// Write the kubeconfig after the certificate, as the agent uses the
	// bootstrap kubeconfig only while the kubeconfig does not exist.
	err = writeKubeconfigFromBootstrapping(bcsr.bootstrapClientConfig, bcsr.configPath, store.CurrentPath())
	if err != nil {
		return err
	}
	bcsr.logger.Info("kubeconfig created", "path", bcsr.configPath, "certificate", store.CurrentPath())
	return nil
}

// RequestBYOHClientCert will generate Private Key and then will create a
// CertificateSigningRequest in K8s for the ByoHost of the namespace and the
// host name. Each request has a new private key and a CSR of its own name.
func (bcsr *ByohCSR) RequestBYOHClientCert(namespace, hostname string) (string, types.UID, error) {
	if namespace == "" {
		return "", "", fmt.Errorf("namespace is not valid")
	}
	if hostname == "" {
		return "", "", fmt.Errorf("hostname is not valid")
	}
	if !infrastructurev1beta1.IsValidRegistrationID(bcsr.registrationID) {
		return "", "", fmt.Errorf("registration ID %q is not valid", bcsr.registrationID)
	}
	keyData, err := keyutil.MakeEllipticPrivateKeyPEM()
	if err != nil {
		return "", "", fmt.Errorf("failed to generate a private key: %w", err)
	}
	privateKey, err := keyutil.ParsePrivateKeyPEM(keyData)
	if err != nil {
		return "", "", fmt.Errorf("invalid private key for certificate request: %v", err)
	}
	bcsr.PrivateKey = keyData
	csrData, err := generateCSR(namespace, hostname, bcsr.registrationID, privateKey)
	if err != nil {
		return "", "", fmt.Errorf("error generating csr %s, err=%v", hostname, err)
	}
	certTimeToExpire := bcsr.expiryDuration
	bcsr.logger.Info("certTimeToExpire", "duration", certTimeToExpire)
	request := &certv1.CertificateSigningRequest{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: infrastructurev1beta1.HostCSRGenerateName(namespace, hostname),
		},
		Spec: certv1.CertificateSigningRequestSpec{
			Request:           csrData,
			SignerName:        certv1.KubeAPIServerClientSignerName,
			ExpirationSeconds: csr.DurationToExpirationSeconds(certTimeToExpire),
			Usages:            []certv1.KeyUsage{certv1.UsageClientAuth},
		},
	}
	created, err := bcsr.bootstrapClient.CertificatesV1().CertificateSigningRequests().Create(context.Background(), request, metav1.CreateOptions{})
	if err != nil {
		bcsr.logger.Error(err, "in request certificate")
		return "", "", fmt.Errorf("cannot create certificate signing request: %w", err)
	}
	return created.Name, created.UID, nil
}

// hostCertificateTemplate returns the template of the certificate requests of
// the host of the namespace, host name, and registration ID.
func hostCertificateTemplate(namespace, hostname, registrationID string) *x509.CertificateRequest {
	return &x509.CertificateRequest{
		Subject: pkix.Name{
			CommonName:   infrastructurev1beta1.HostUsernameWithRegistrationID(namespace, hostname, registrationID),
			Organization: []string{ByohCSROrg},
		},
	}
}

func generateCSR(namespace, hostname, registrationID string, privKey interface{}) ([]byte, error) {
	// Generate the CSR bytes
	csrData, err := x509.CreateCertificateRequest(rand.Reader, hostCertificateTemplate(namespace, hostname, registrationID), privKey)
	if err != nil {
		return nil, err
	}
	csrPemBlock := &pem.Block{
		Type:  cert.CertificateRequestBlockType,
		Bytes: csrData,
	}
	return pem.EncodeToMemory(csrPemBlock), nil
}

// ParseHostCertificateCommonName validates that commonName belongs to the host
// of the given namespace and hostName. It accepts both the legacy format
// (byoh:host:<namespace>:<hostName>, returning an empty registrationID) and the
// registration-ID format (byoh:host:<namespace>:<hostName>:<registrationID>).
func ParseHostCertificateCommonName(commonName, namespace, hostName string) (string, error) {
	legacy := infrastructurev1beta1.HostUsername(namespace, hostName)
	if commonName == legacy {
		return "", nil
	}
	if regID, ok := strings.CutPrefix(commonName, legacy+":"); ok && infrastructurev1beta1.IsValidRegistrationID(regID) {
		return regID, nil
	}
	return "", fmt.Errorf("the certificate of the host is for %q, not for %q (or with a valid registration ID) of --namespace and the hostname; register the host again to change them", commonName, legacy)
}

// NewCertificateStore returns the store of the certificates of the host, in
// the directory CertificateDirName next to the kubeconfig of the host.
func NewCertificateStore(logger logr.Logger) (certificate.FileStore, error) {
	dir, err := filepath.Abs(filepath.Join(filepath.Dir(GetBYOHConfigPath()), CertificateDirName))
	if err != nil {
		return nil, err
	}
	return certificate.NewFileStoreWithLogger(logger, CertificatePairName, dir, dir, "", "")
}

// UsesCertificateStore returns whether the client config, which is loaded from
// the kubeconfig of the host, authenticates with the current certificate in
// the store. The agent renews only the certificate of the store, and the
// client reloads it from the file without a restart.
func UsesCertificateStore(config *restclient.Config, store certificate.FileStore) bool {
	return len(config.CertData) == 0 && len(config.KeyData) == 0 &&
		config.CertFile == store.CurrentPath() && config.KeyFile == store.CurrentPath()
}

// NewCertificateManager returns a manager that renews the certificate of the
// host of the namespace, host name, and registration ID in the store, as the
// kubelet does: at a random time between 70% and 90% of the validity of the
// certificate (or immediately when the current certificate's CN differs from
// the template, such as when migrating from a legacy certificate), it creates a
// CSR with a new private key with the client config, which authenticates with
// the certificate of the host, and keeps the issued certificate in the store.
func NewCertificateManager(ctx context.Context, config *restclient.Config, store certificate.Store, namespace, hostName, registrationID string, expiryDurationInSeconds int64) (certificate.Manager, error) {
	if !infrastructurev1beta1.IsValidRegistrationID(registrationID) {
		return nil, fmt.Errorf("registration ID %q is not valid", registrationID)
	}
	expiryDuration := time.Duration(expiryDurationInSeconds) * time.Second
	return certificate.NewManager(&certificate.Config{
		ClientsetFn: func(*tls.Certificate) (clientset.Interface, error) {
			return clientset.NewForConfig(config)
		},
		Template:                     hostCertificateTemplate(namespace, hostName, registrationID),
		SignerName:                   certv1.KubeAPIServerClientSignerName,
		RequestedCertificateLifetime: &expiryDuration,
		Usages:                       []certv1.KeyUsage{certv1.UsageClientAuth},
		CertificateStore:             store,
		Name:                         CertificatePairName,
		Ctx:                          &ctx,
	})
}

// LoadBootstrapConfig loads the bootstrap kubeconfig at kubeconfigPath,
// returning both the flattened *restclient.Config and the required registration
// ID from the kubeconfig context extension.
func LoadBootstrapConfig(kubeconfigPath string) (*restclient.Config, string, error) {
	loader := &clientcmd.ClientConfigLoadingRules{ExplicitPath: kubeconfigPath}
	loadedConfig, err := loader.Load()
	if err != nil {
		return nil, "", err
	}
	restConfig, err := clientcmd.NewNonInteractiveClientConfig(
		*loadedConfig,
		loadedConfig.CurrentContext,
		&clientcmd.ConfigOverrides{},
		loader,
	).ClientConfig()
	if err != nil {
		return nil, "", err
	}
	registrationID, err := bootstraptoken.RegistrationIDFromKubeconfig(loadedConfig)
	if err != nil {
		return nil, "", err
	}
	if !infrastructurev1beta1.IsValidRegistrationID(registrationID) {
		return nil, "", fmt.Errorf("bootstrap kubeconfig is missing a valid registration ID")
	}
	return restConfig, registrationID, nil
}

// LoadRESTClientConfig is to create an instance of *restclient.Config from
// the boostrap kubeconfig path, this then will be used to create bootstrap
// k8s client
func LoadRESTClientConfig(kubeconfigPath string) (*restclient.Config, error) {
	loader := &clientcmd.ClientConfigLoadingRules{ExplicitPath: kubeconfigPath}
	loadedConfig, err := loader.Load()
	if err != nil {
		return nil, err
	}
	// Flatten the loaded data to a particular restclient.Config based on the current context.
	return clientcmd.NewNonInteractiveClientConfig(
		*loadedConfig,
		loadedConfig.CurrentContext,
		&clientcmd.ConfigOverrides{},
		loader,
	).ClientConfig()
}

// writeKubeconfigFromBootstrapping will write the new kubeconfig fetching
// some details from bootstrap client config, with the file of the
// certificate and the private key of the host
func writeKubeconfigFromBootstrapping(bootstrapClientConfig *restclient.Config, kubeconfigPath, certificatePath string) error {
	// Get the CA data from the bootstrap client config.
	caFile, caData := bootstrapClientConfig.CAFile, []byte{}
	if caFile == "" {
		caData = bootstrapClientConfig.CAData
	}

	// Build resulting kubeconfig.
	kubeconfigData := clientcmdapi.Config{
		// Define a cluster stanza based on the bootstrap kubeconfig.
		Clusters: map[string]*clientcmdapi.Cluster{infrastructurev1beta1.DefaultClusterName: {
			Server:                   bootstrapClientConfig.Host,
			InsecureSkipTLSVerify:    bootstrapClientConfig.Insecure,
			CertificateAuthority:     caFile,
			CertificateAuthorityData: caData,
		}},
		// Define auth based on the obtained client cert. The file has both
		// the certificate and the private key, and the renewal of the
		// certificate replaces it.
		AuthInfos: map[string]*clientcmdapi.AuthInfo{infrastructurev1beta1.DefaultAuth: {
			ClientCertificate: certificatePath,
			ClientKey:         certificatePath,
		}},
		// Define a context that connects the auth info and cluster, and set it as the default
		Contexts: map[string]*clientcmdapi.Context{infrastructurev1beta1.DefaultContext: {
			Cluster:   infrastructurev1beta1.DefaultClusterName,
			AuthInfo:  infrastructurev1beta1.DefaultAuth,
			Namespace: "default",
		}},
		CurrentContext: infrastructurev1beta1.DefaultContext,
	}

	// Marshal to disk
	return clientcmd.WriteToFile(kubeconfigData, kubeconfigPath)
}

// GetBYOHConfigPath set the directory for BYOH kubeconfig
func GetBYOHConfigPath() string {
	if ConfigPath != "" {
		return ConfigPath
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return DefaultConfigPath
	}
	return filepath.Join(homeDir, DefaultConfigPath)
}
