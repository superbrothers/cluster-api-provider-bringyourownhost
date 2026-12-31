// Copyright 2021 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package builder

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"net"
	"net/url"

	infrastructurev1beta1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"
	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
)

// Kinds and API versions of the objects that the builders build
const (
	kindByoMachine              = "ByoMachine"
	kindMachine                 = "Machine"
	kindByoCluster              = "ByoCluster"
	kindCluster                 = "Cluster"
	corev1APIVersion            = "v1"
	defaultCSRExpirationSeconds = 90 * 24 * 60 * 60
)

// ByoMachineBuilder holds the variables and objects required to build an infrastructurev1beta1.ByoMachine
type ByoMachineBuilder struct {
	namespace    string
	name         string
	clusterLabel string
	machine      *clusterv1.Machine
	selector     map[string]string
}

// ByoMachine returns a ByoMachineBuilder with the given name and namespace
func ByoMachine(namespace, name string) *ByoMachineBuilder {
	return &ByoMachineBuilder{
		namespace: namespace,
		name:      name,
	}
}

// WithOwnerMachine adds the passed Owner Machine to the ByoMachineBuilder
func (b *ByoMachineBuilder) WithOwnerMachine(machine *clusterv1.Machine) *ByoMachineBuilder {
	b.machine = machine
	return b
}

// WithClusterLabel adds the passed cluster label to the ByoMachineBuilder
func (b *ByoMachineBuilder) WithClusterLabel(clusterName string) *ByoMachineBuilder {
	b.clusterLabel = clusterName
	return b
}

// WithLabelSelector adds the passed cluster label to the ByoMachineBuilder
func (b *ByoMachineBuilder) WithLabelSelector(selector map[string]string) *ByoMachineBuilder {
	b.selector = selector
	return b
}

// Build returns a ByoMachine with the attributes added to the ByoMachineBuilder
func (b *ByoMachineBuilder) Build() *infrastructurev1beta1.ByoMachine {
	byoMachine := &infrastructurev1beta1.ByoMachine{
		TypeMeta: metav1.TypeMeta{
			Kind:       kindByoMachine,
			APIVersion: infrastructurev1beta1.GroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: b.name,
			Namespace:    b.namespace,
		},
		Spec: infrastructurev1beta1.ByoMachineSpec{},
	}
	if b.machine != nil {
		byoMachine.ObjectMeta.OwnerReferences = []metav1.OwnerReference{
			{
				Kind:       kindMachine,
				Name:       b.machine.Name,
				APIVersion: clusterv1.GroupVersion.String(),
				UID:        b.machine.UID,
			},
		}
	}
	if b.clusterLabel != "" {
		byoMachine.ObjectMeta.Labels = map[string]string{
			clusterv1.ClusterNameLabel: b.clusterLabel,
		}
	}
	if b.selector != nil {
		byoMachine.Spec.Selector = &metav1.LabelSelector{MatchLabels: b.selector}
	}

	return byoMachine
}

// ByoHostBuilder holds the variables and objects required to build an infrastructurev1beta1.ByoHost
type ByoHostBuilder struct {
	namespace string
	name      string
	labels    map[string]string
}

// ByoHost returns a ByoHostBuilder with the given name and namespace
func ByoHost(namespace, name string) *ByoHostBuilder {
	return &ByoHostBuilder{
		namespace: namespace,
		name:      name,
	}
}

// WithLabels adds the passed labels to the ByoHostBuilder
func (b *ByoHostBuilder) WithLabels(labels map[string]string) *ByoHostBuilder {
	b.labels = labels
	return b
}

// Build returns a ByoHost with the attributes added to the ByoHostBuilder
func (b *ByoHostBuilder) Build() *infrastructurev1beta1.ByoHost {
	byoHost := &infrastructurev1beta1.ByoHost{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ByoHost",
			APIVersion: infrastructurev1beta1.GroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: b.name,
			Namespace:    b.namespace,
		},
		Spec: infrastructurev1beta1.ByoHostSpec{},
	}
	if b.labels != nil {
		byoHost.Labels = b.labels
	}

	return byoHost
}

// MachineBuilder holds the variables and objects required to build a clusterv1.Machine
type MachineBuilder struct {
	namespace           string
	name                string
	cluster             string
	version             string
	bootstrapDataSecret string
}

// ByoClusterBuilder holds the variables and objects required to build an infrastructurev1beta1.ByoCluster
type ByoClusterBuilder struct {
	namespace string
	name      string
	cluster   *clusterv1.Cluster
}

// ByoCluster returns a ByoClusterBuilder with the given name and namespace
func ByoCluster(namespace, name string) *ByoClusterBuilder {
	return &ByoClusterBuilder{
		namespace: namespace,
		name:      name,
	}
}

// WithOwnerCluster adds the passed Owner Cluster to the ByoClusterBuilder
func (c *ByoClusterBuilder) WithOwnerCluster(cluster *clusterv1.Cluster) *ByoClusterBuilder {
	c.cluster = cluster
	return c
}

// Build returns a Cluster with the attributes added to the ByoClusterBuilder
func (c *ByoClusterBuilder) Build() *infrastructurev1beta1.ByoCluster {
	cluster := &infrastructurev1beta1.ByoCluster{
		TypeMeta: metav1.TypeMeta{
			Kind:       kindByoCluster,
			APIVersion: clusterv1.GroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      c.name,
			Namespace: c.namespace,
		},
		Spec: infrastructurev1beta1.ByoClusterSpec{},
	}

	if c.cluster != nil {
		cluster.ObjectMeta.OwnerReferences = []metav1.OwnerReference{
			{
				Kind:       kindCluster,
				Name:       c.cluster.Name,
				APIVersion: clusterv1.GroupVersion.String(),
				UID:        c.cluster.UID,
			},
		}
	}

	return cluster
}

// Machine returns a MachineBuilder with the given name and namespace
func Machine(namespace, name string) *MachineBuilder {
	return &MachineBuilder{
		namespace: namespace,
		name:      name,
	}
}

// WithClusterName adds the passed Cluster to the MachineBuilder
func (m *MachineBuilder) WithClusterName(cluster string) *MachineBuilder {
	m.cluster = cluster
	return m
}

// WithClusterVersion adds the passed cluster version to the MachineBuilder
func (m *MachineBuilder) WithClusterVersion(version string) *MachineBuilder {
	m.version = version
	return m
}

// WithBootstrapDataSecret adds the passed bootstrap secret to the MachineBuilder
func (m *MachineBuilder) WithBootstrapDataSecret(secret string) *MachineBuilder {
	m.bootstrapDataSecret = secret
	return m
}

// Build returns a Machine with the attributes added to the MachineBuilder
func (m *MachineBuilder) Build() *clusterv1.Machine {
	machine := &clusterv1.Machine{
		TypeMeta: metav1.TypeMeta{
			Kind:       kindMachine,
			APIVersion: clusterv1.GroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: m.name,
			Namespace:    m.namespace,
		},
		Spec: clusterv1.MachineSpec{
			ClusterName: m.cluster,
			// The Machine CRD requires an infrastructure reference. Tests
			// don't resolve it, so it points at a ByoMachine of the same name.
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: infrastructurev1beta1.GroupVersion.Group,
				Kind:     kindByoMachine,
				Name:     m.name,
			},
		},
	}
	// The Machine CRD rejects an empty version, so set it only when given.
	if m.version != "" {
		machine.Spec.Version = m.version
	}
	// The Machine CRD requires bootstrap settings, so the Machine refers to
	// a KubeadmConfig, and gets the data secret when one is given.
	machine.Spec.Bootstrap = clusterv1.Bootstrap{
		ConfigRef: clusterv1.ContractVersionedObjectReference{
			APIGroup: "bootstrap.cluster.x-k8s.io",
			Kind:     "KubeadmConfig",
			Name:     m.name,
		},
	}
	if m.bootstrapDataSecret != "" {
		machine.Spec.Bootstrap.DataSecretName = &m.bootstrapDataSecret
	}

	return machine
}

// ClusterBuilder holds the variables and objects required to build a clusterv1.Cluster
type ClusterBuilder struct {
	namespace  string
	name       string
	paused     bool
	byoCluster *infrastructurev1beta1.ByoCluster
}

// Cluster returns a ClusterBuilder with the given name and namespace
func Cluster(namespace, name string) *ClusterBuilder {
	return &ClusterBuilder{
		namespace: namespace,
		name:      name,
	}
}

// WithPausedField adds the passed paused value to the ClusterBuilder
func (c *ClusterBuilder) WithPausedField(paused bool) *ClusterBuilder {
	c.paused = paused
	return c
}

// WithInfrastructureRef adds the passed byoCluster value to the ClusterBuilder
func (c *ClusterBuilder) WithInfrastructureRef(byoCluster *infrastructurev1beta1.ByoCluster) *ClusterBuilder {
	c.byoCluster = byoCluster
	return c
}

// Build returns a Cluster with the attributes added to the ClusterBuilder
func (c *ClusterBuilder) Build() *clusterv1.Cluster {
	cluster := &clusterv1.Cluster{
		TypeMeta: metav1.TypeMeta{
			Kind:       kindCluster,
			APIVersion: clusterv1.GroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      c.name,
			Namespace: c.namespace,
		},
		// The Cluster CRD rejects an empty spec, so paused is always set.
		Spec: clusterv1.ClusterSpec{
			Paused: ptr.To(c.paused),
		},
	}

	if c.byoCluster != nil {
		cluster.Spec.InfrastructureRef = clusterv1.ContractVersionedObjectReference{
			APIGroup: infrastructurev1beta1.GroupVersion.Group,
			Kind:     kindByoCluster,
			Name:     c.byoCluster.Name,
		}
	}

	return cluster
}

// SecretBuilder holds the variables and objects required to build a corev1.Secret
type SecretBuilder struct {
	namespace string
	name      string
	data      map[string][]byte
}

// Secret returns a SecretBuilder with the given name and namespace
func Secret(namespace, name string) *SecretBuilder {
	return &SecretBuilder{
		namespace: namespace,
		name:      name,
	}
}

// WithData adds the passed data to the SecretBuilder
func (s *SecretBuilder) WithData(value string) *SecretBuilder {
	s.data = map[string][]byte{
		"value": []byte(value),
	}
	return s
}

// WithKeyData adds the passed key and data to  the SecretBuilder
func (s *SecretBuilder) WithKeyData(key, data string) *SecretBuilder {
	if s.data == nil {
		s.data = make(map[string][]byte)
	}
	s.data[key] = []byte(data)
	return s
}

// Build returns a Secret with the attributes added to the SecretBuilder
func (s *SecretBuilder) Build() *corev1.Secret {
	secret := &corev1.Secret{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Secret",
			APIVersion: corev1APIVersion,
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      s.name,
			Namespace: s.namespace,
		},
		Data: s.data,
	}

	return secret
}

// NodeBuilder holds the variables and objects required to build a corev1.Node
type NodeBuilder struct {
	namespace  string
	name       string
	providerID string
}

// Node returns a NodeBuilder with the given name and namespace
func Node(namespace, name string) *NodeBuilder {
	return &NodeBuilder{
		namespace: namespace,
		name:      name,
	}
}

// WithProviderID adds the passed providerID to the NodeBuilder
func (n *NodeBuilder) WithProviderID(providerID string) *NodeBuilder {
	n.providerID = providerID
	return n
}

// Build returns a Node with the attributes added to the NodeBuilder
func (n *NodeBuilder) Build() *corev1.Node {
	node := &corev1.Node{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Node",
			APIVersion: corev1APIVersion,
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      n.name,
			Namespace: n.namespace,
		},
		Spec: corev1.NodeSpec{
			ProviderID: n.providerID,
		},
		Status: corev1.NodeStatus{},
	}

	return node
}

// NamespaceBuilder holds the variables and objects required to build a corev1.Namespace
type NamespaceBuilder struct {
	name string
}

// Namespace returns a NamespaceBuilder with the given name
func Namespace(name string) *NamespaceBuilder {
	return &NamespaceBuilder{
		name: name,
	}
}

// Build returns a Namespace with the attributes added to the NamespaceBuilder
func (n *NamespaceBuilder) Build() *corev1.Namespace {
	namespace := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{GenerateName: n.name},
	}

	return namespace
}

// CertificateSigningRequestBuilder hold the variables and objects required to build a certv1.CertificateSigningRequest
type CertificateSigningRequestBuilder struct {
	name              string
	cn                string
	orgs              []string
	privKeySize       int
	signerName        string
	usages            []certv1.KeyUsage
	dnsNames          []string
	ipAddresses       []net.IP
	emails            []string
	uris              []*url.URL
	extraNames        []pkix.AttributeTypeAndValue
	username          string
	groups            []string
	expirationSeconds *int32
}

// CertificateSigningRequest returns a CertificateSigningRequestBuilder with the given name, cn, org and privKeySize
func CertificateSigningRequest(name, cn, org string, privKeySize int) *CertificateSigningRequestBuilder {
	return &CertificateSigningRequestBuilder{
		name:              name,
		cn:                cn,
		orgs:              []string{org},
		privKeySize:       privKeySize,
		signerName:        certv1.KubeAPIServerClientSignerName,
		usages:            []certv1.KeyUsage{certv1.UsageClientAuth},
		expirationSeconds: ptr.To[int32](defaultCSRExpirationSeconds),
	}
}

// WithExpirationSeconds sets the expirationSeconds of the CSR
func (csrb *CertificateSigningRequestBuilder) WithExpirationSeconds(seconds *int32) *CertificateSigningRequestBuilder {
	csrb.expirationSeconds = seconds
	return csrb
}

// WithOrganizations sets the organizations of the subject
func (csrb *CertificateSigningRequestBuilder) WithOrganizations(orgs ...string) *CertificateSigningRequestBuilder {
	csrb.orgs = orgs
	return csrb
}

// WithSignerName sets the signer name
func (csrb *CertificateSigningRequestBuilder) WithSignerName(signerName string) *CertificateSigningRequestBuilder {
	csrb.signerName = signerName
	return csrb
}

// WithUsages sets the usages
func (csrb *CertificateSigningRequestBuilder) WithUsages(usages ...certv1.KeyUsage) *CertificateSigningRequestBuilder {
	csrb.usages = usages
	return csrb
}

// WithDNSNames sets the DNS subject alternative names
func (csrb *CertificateSigningRequestBuilder) WithDNSNames(dnsNames ...string) *CertificateSigningRequestBuilder {
	csrb.dnsNames = dnsNames
	return csrb
}

// WithIPAddresses sets the IP subject alternative names
func (csrb *CertificateSigningRequestBuilder) WithIPAddresses(ipAddresses ...net.IP) *CertificateSigningRequestBuilder {
	csrb.ipAddresses = ipAddresses
	return csrb
}

// WithEmailAddresses sets the email subject alternative names
func (csrb *CertificateSigningRequestBuilder) WithEmailAddresses(emails ...string) *CertificateSigningRequestBuilder {
	csrb.emails = emails
	return csrb
}

// WithURIs sets the URI subject alternative names
func (csrb *CertificateSigningRequestBuilder) WithURIs(uris ...*url.URL) *CertificateSigningRequestBuilder {
	csrb.uris = uris
	return csrb
}

// WithExtraNames adds the attributes to the subject. An attribute replaces
// the organization or the common name of the builder that has the same type.
func (csrb *CertificateSigningRequestBuilder) WithExtraNames(extraNames ...pkix.AttributeTypeAndValue) *CertificateSigningRequestBuilder {
	csrb.extraNames = extraNames
	return csrb
}

// WithRequester sets the username and the groups of the requester, which the
// API server sets from the user that creates the CSR
func (csrb *CertificateSigningRequestBuilder) WithRequester(username string, groups ...string) *CertificateSigningRequestBuilder {
	csrb.username = username
	csrb.groups = groups
	return csrb
}

// Build returns a certv1.CertificateSigningRequest with the attributes added to the CertificateSigningRequestBuilder
func (csrb *CertificateSigningRequestBuilder) Build() (*certv1.CertificateSigningRequest, error) {
	privateKey, err := rsa.GenerateKey(rand.Reader, csrb.privKeySize)
	if err != nil {
		return nil, err
	}
	// Generate a new *x509.CertificateRequest template
	csrTemplate := x509.CertificateRequest{
		Subject: pkix.Name{
			Organization: csrb.orgs,
			CommonName:   csrb.cn,
			ExtraNames:   csrb.extraNames,
		},
		DNSNames:       csrb.dnsNames,
		IPAddresses:    csrb.ipAddresses,
		EmailAddresses: csrb.emails,
		URIs:           csrb.uris,
	}

	// Generate the CSR bytes
	csrData, err := x509.CreateCertificateRequest(rand.Reader, &csrTemplate, privateKey)
	if err != nil {
		return nil, err
	}

	csr := &certv1.CertificateSigningRequest{
		ObjectMeta: metav1.ObjectMeta{
			Name:        csrb.name,
			Labels:      map[string]string{},
			Annotations: map[string]string{},
		},
		Spec: certv1.CertificateSigningRequestSpec{
			Request:           pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrData}),
			SignerName:        csrb.signerName,
			Usages:            csrb.usages,
			Username:          csrb.username,
			Groups:            csrb.groups,
			ExpirationSeconds: csrb.expirationSeconds,
		},
	}
	return csr, nil
}

// K8sInstallerConfigBuilder holds the variables and objects required to build an infrastructurev1beta1.K8sInstallerConfig
type K8sInstallerConfigBuilder struct {
	namespace     string
	name          string
	generatedName string
	clusterLabel  string
	byomachine    *infrastructurev1beta1.ByoMachine
	k8sVersion    string
	repository    string
}

// K8sInstallerConfig returns a K8sInstallerConfigBuilder with the given generated name and namespace
func K8sInstallerConfig(namespace, generatedName string) *K8sInstallerConfigBuilder {
	return &K8sInstallerConfigBuilder{
		namespace:     namespace,
		generatedName: generatedName,
	}
}

// WithName adds the name to K8sInstallerConfigBuilder
func (b *K8sInstallerConfigBuilder) WithName(name string) *K8sInstallerConfigBuilder {
	b.name = name
	return b
}

// WithClusterLabel adds the passed cluster label to the K8sInstallerConfigBuilder
func (b *K8sInstallerConfigBuilder) WithClusterLabel(clusterName string) *K8sInstallerConfigBuilder {
	b.clusterLabel = clusterName
	return b
}

// WithOwnerByoMachine adds the passed Owner ByoMachine to the K8sInstallerConfigBuilder
func (b *K8sInstallerConfigBuilder) WithOwnerByoMachine(byomachine *infrastructurev1beta1.ByoMachine) *K8sInstallerConfigBuilder {
	b.byomachine = byomachine
	return b
}

// WithK8sVersion adds the k8s version annotation, which the ByoMachine controller sets, to the K8sInstallerConfigBuilder
func (b *K8sInstallerConfigBuilder) WithK8sVersion(k8sVersion string) *K8sInstallerConfigBuilder {
	b.k8sVersion = k8sVersion
	return b
}

// WithKubernetesRepository adds the passed Kubernetes repository to the K8sInstallerConfigBuilder
func (b *K8sInstallerConfigBuilder) WithKubernetesRepository(repository string) *K8sInstallerConfigBuilder {
	b.repository = repository
	return b
}

// Build returns a K8sInstallerConfig with the attributes added to the K8sInstallerConfigBuilder
func (b *K8sInstallerConfigBuilder) Build() *infrastructurev1beta1.K8sInstallerConfig {
	k8sinstallerconfig := &infrastructurev1beta1.K8sInstallerConfig{
		TypeMeta: metav1.TypeMeta{
			Kind:       "K8sInstallerConfig",
			APIVersion: infrastructurev1beta1.GroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:         b.name,
			GenerateName: b.generatedName,
			Namespace:    b.namespace,
		},
		Spec: infrastructurev1beta1.K8sInstallerConfigSpec{},
	}
	if b.byomachine != nil {
		k8sinstallerconfig.ObjectMeta.OwnerReferences = []metav1.OwnerReference{
			{
				Kind:       kindByoMachine,
				Name:       b.byomachine.Name,
				APIVersion: infrastructurev1beta1.GroupVersion.String(),
				UID:        b.byomachine.UID,
			},
		}
	}
	if b.clusterLabel != "" {
		k8sinstallerconfig.ObjectMeta.Labels = map[string]string{
			clusterv1.ClusterNameLabel: b.clusterLabel,
		}
	}
	if b.k8sVersion != "" {
		k8sinstallerconfig.ObjectMeta.Annotations = map[string]string{
			infrastructurev1beta1.K8sVersionAnnotation: b.k8sVersion,
		}
	}
	k8sinstallerconfig.Spec.KubernetesRepository = b.repository
	return k8sinstallerconfig
}

// K8sInstallerConfigTemplateBuilder holds the variables and objects required to build an infrastructurev1beta1.K8sInstallerConfigTemplate
type K8sInstallerConfigTemplateBuilder struct {
	namespace     string
	generatedName string
	repository    string
}

// K8sInstallerConfigTemplate returns a K8sInstallerConfigTemplateBuilder with the given generated name and namespace
func K8sInstallerConfigTemplate(namespace, name string) *K8sInstallerConfigTemplateBuilder {
	return &K8sInstallerConfigTemplateBuilder{
		namespace:     namespace,
		generatedName: name,
	}
}

// WithKubernetesRepository adds the passed Kubernetes repository to the K8sInstallerConfigTemplateBuilder
func (b *K8sInstallerConfigTemplateBuilder) WithKubernetesRepository(repository string) *K8sInstallerConfigTemplateBuilder {
	b.repository = repository
	return b
}

// Build returns a K8sInstallerConfigTemplate with the attributes added to the K8sInstallerConfigTemplateBuilder
func (b *K8sInstallerConfigTemplateBuilder) Build() *infrastructurev1beta1.K8sInstallerConfigTemplate {
	k8sinstallerconfigtemplate := &infrastructurev1beta1.K8sInstallerConfigTemplate{
		TypeMeta: metav1.TypeMeta{
			Kind:       "K8sInstallerConfigTemplate",
			APIVersion: infrastructurev1beta1.GroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: b.generatedName,
			Namespace:    b.namespace,
		},
		Spec: infrastructurev1beta1.K8sInstallerConfigTemplateSpec{},
	}
	k8sinstallerconfigtemplate.Spec.Template.Spec.KubernetesRepository = b.repository
	return k8sinstallerconfigtemplate
}

// K8sInstallerConfigTemplateBuilder holds the variables and objects required to build an infrastructurev1beta1.K8sInstallerConfigTemplate
type BootstrapKubeconfigBuilder struct {
	namespace     string
	name          string
	server        string
	skipTLSVerify bool
	caData        string
	hostName      string
}

func BootstrapKubeconfig(namespace, name string) *BootstrapKubeconfigBuilder {
	return &BootstrapKubeconfigBuilder{
		namespace: namespace,
		name:      name,
	}
}

// WithServer adds the passed server to the BootstrapKubeconfigBuilder
func (b *BootstrapKubeconfigBuilder) WithServer(server string) *BootstrapKubeconfigBuilder {
	b.server = server
	return b
}

// WithSkipTLSVerify adds the passed skip flag value to the BootstrapKubeconfigBuilder
func (b *BootstrapKubeconfigBuilder) WithSkipTLSVerify(skip bool) *BootstrapKubeconfigBuilder {
	b.skipTLSVerify = skip
	return b
}

// WithCAData adds the passed CA Data to the BootstrapKubeconfigBuilder
func (b *BootstrapKubeconfigBuilder) WithCAData(caData string) *BootstrapKubeconfigBuilder {
	b.caData = caData
	return b
}

// WithHostName adds the host name that the bootstrap token is bound to
func (b *BootstrapKubeconfigBuilder) WithHostName(hostName string) *BootstrapKubeconfigBuilder {
	b.hostName = hostName
	return b
}

// Build returns a BootstrapKubeconfig with the attributes added to the BootstrapKubeconfigBuilder
func (b *BootstrapKubeconfigBuilder) Build() *infrastructurev1beta1.BootstrapKubeconfig {
	bootstrapKubeconfig := &infrastructurev1beta1.BootstrapKubeconfig{
		TypeMeta: metav1.TypeMeta{
			Kind:       "BootstrapKubeconfig",
			APIVersion: infrastructurev1beta1.GroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: b.name,
			Namespace:    b.namespace,
		},
		Spec: infrastructurev1beta1.BootstrapKubeconfigSpec{
			APIServer:                b.server,
			InsecureSkipTLSVerify:    b.skipTLSVerify,
			CertificateAuthorityData: b.caData,
			HostName:                 b.hostName,
		},
		Status: infrastructurev1beta1.BootstrapKubeconfigStatus{},
	}
	return bootstrapKubeconfig
}
