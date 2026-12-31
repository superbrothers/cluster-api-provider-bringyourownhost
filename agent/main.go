// Copyright 2021 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/go-logr/logr"
	pflag "github.com/spf13/pflag"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/agent/cloudinit"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/agent/reconciler"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/agent/registration"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/agent/version"
	infrastructurev1beta1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/common/bootstraptoken"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/feature"
	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	klog "k8s.io/klog/v2"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// labelFlags is a flag that holds a map of label key values.
// One or more key value pairs can be passed using the same flag
// The following example sets labelFlags with two items:
//
//	-label "key1=value1" -label "key2=value2"
type labelFlags map[string]string

// String implements flag.Value interface
func (l *labelFlags) String() string {
	var result []string
	for key, value := range *l {
		result = append(result, fmt.Sprintf("%s=%s", key, value))
	}
	return strings.Join(result, ",")
}

// Set implements flag.Value interface
//
//nolint:mnd
func (l *labelFlags) Set(value string) error {
	// account for comma-separated key-value pairs in a single invocation
	if len(strings.Split(value, ",")) > 1 {
		for _, s := range strings.Split(value, ",") {
			if s == "" {
				continue
			}
			parts := strings.SplitN(s, "=", 2)
			if len(parts) < 2 {
				return fmt.Errorf("invalid argument value. expect key=value, got %s", value)
			}
			k := strings.TrimSpace(parts[0])
			v := strings.TrimSpace(parts[1])
			(*l)[k] = v
		}
		return nil
	} else {
		// account for only one key-value pair in a single invocation
		parts := strings.SplitN(value, "=", 2)
		if len(parts) < 2 {
			return fmt.Errorf("invalid argument value. expect key=value, got %s", value)
		}
		k := strings.TrimSpace(parts[0])
		v := strings.TrimSpace(parts[1])
		(*l)[k] = v
		return nil
	}
}

func setupflags() {
	klog.InitFlags(nil)
	// clear any discard loggers set by dependecies
	klog.ClearLogger()

	flag.StringVar(&namespace, "namespace", "default", "Namespace in the management cluster where you would like to register this host")
	flag.Int64Var(&certExpiryDuration, "certExpiryDuration", registration.ExpirationSeconds, "Duration (in seconds) for the expiration of the host certificates")
	flag.Var(&labels, "label", "deprecated and ignored: ByoHost is created by ByoAdmission and labels are managed by administrators")
	flag.StringVar(&metricsbindaddress, "metricsbindaddress", "127.0.0.1:8080", "metricsbindaddress is the TCP address that the controller should bind to for serving prometheus metrics over HTTP without authentication. It can be set to \"0\" to disable the metrics serving")
	flag.BoolVar(&skipInstallation, "skip-installation", false, "If you want to skip installation of the kubernetes component binaries")
	flag.BoolVar(&printVersion, "version", false, "Print the version of the agent")
	flag.StringVar(&bootstrapKubeConfig, "bootstrap-kubeconfig", "", "Provide bootstrap kubeconfig for bootstrap token workflow")

	pflag.CommandLine.AddGoFlagSet(flag.CommandLine)
	hiddenFlags := []string{"log-flush-frequency", "alsologtostderr", "log-backtrace-at", "log-dir", "logtostderr", "stderrthreshold", "vmodule", "azure-container-registry-config",
		"log_backtrace_at", "log_dir", "log_file", "log_file_max_size", "add_dir_header", "skip_headers", "skip_log_headers", "one_output", "kubeconfig",
		"alsologtostderrthreshold", "legacy_stderr_threshold_behavior"}
	for _, hiddenFlag := range hiddenFlags {
		_ = pflag.CommandLine.MarkHidden(hiddenFlag)
	}
	feature.MutableGates.AddFlag(pflag.CommandLine)
}

func setupTemplateParser() *cloudinit.TemplateParser {
	var templateParser *cloudinit.TemplateParser
	if registration.LocalHostRegistrar.ByoHostInfo.DefaultNetworkInterfaceName == "" {
		templateParser = nil
	} else {
		templateParser = &cloudinit.TemplateParser{
			Template: registration.HostInfo{
				DefaultNetworkInterfaceName: registration.LocalHostRegistrar.ByoHostInfo.DefaultNetworkInterfaceName,
			},
		}
	}
	return templateParser
}

var (
	namespace           string
	scheme              *runtime.Scheme
	labels              = make(labelFlags)
	metricsbindaddress  string
	skipInstallation    bool
	printVersion        bool
	bootstrapKubeConfig string
	certExpiryDuration  int64
)

// TODO - fix logging
func main() {
	setupflags()
	pflag.Parse()
	if printVersion {
		info := version.Get()
		fmt.Printf("byoh-hostagent version: %#v\n", info)
		return
	}
	scheme = runtime.NewScheme()
	_ = infrastructurev1beta1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = clusterv1.AddToScheme(scheme)
	_ = certv1.AddToScheme(scheme)

	logger := klog.Background()
	ctrl.SetLogger(logger)
	hostName, err := os.Hostname()
	if err != nil {
		logger.Error(err, "could not determine hostname")
		return
	}

	_, err = os.Stat(registration.GetBYOHConfigPath())
	// Enable bootstrap flow if --bootstrap-kubeconfig is provided
	// and config doesn't already exists in ~/.byoh/
	if bootstrapKubeConfig != "" && errors.Is(err, os.ErrNotExist) {
		if err = handleBootstrapFlow(logger, namespace, hostName); err != nil {
			logger.Error(err, "bootstrap flow failed")
			os.Exit(1)
		}
	}
	// Handle restart flow or if the ~/.byoh/config already exists
	config := getConfig(logger)
	ctx := ctrl.SetupSignalHandler()
	startRenewal, certInfo, renewalErr := prepareCertificateRenewal(ctx, logger, config, namespace, hostName)
	if renewalErr != nil {
		logger.Error(renewalErr, "certificate renewal failed to initialize")
		os.Exit(1)
	}
	if len(labels) > 0 {
		logger.Info("the --label flag is deprecated and ignored; ByoHost is created by ByoAdmission and labels must be set by administrators")
	}
	k8sClient := getClient(logger, config)
	registration.LocalHostRegistrar = &registration.HostRegistrar{
		K8sClient: k8sClient,
		CertInfo:  certInfo,
	}
	err = registration.LocalHostRegistrar.Register(hostName, namespace)
	if err != nil {
		logger.Error(err, "error registering host %s registration in namespace %s", hostName, namespace)
		return
	}
	startRenewal()

	mgr, err := ctrl.NewManager(config, ctrl.Options{
		Scheme: scheme,
		Cache: cache.Options{
			DefaultNamespaces: map[string]cache.Config{namespace: {}},
			// this enables filtered watch of ByoHost based on the host name
			// only ByoHost running for this host will be cached
			ByObject: map[client.Object]cache.ByObject{
				&infrastructurev1beta1.ByoHost{}: {
					// Namespaces must be set here: when it is left empty, the
					// cache uses the settings of DefaultNamespaces for this
					// object and drops the field selector below.
					Namespaces: map[string]cache.Config{namespace: {}},
					Field:      fields.SelectorFromSet(fields.Set{"metadata.name": hostName}),
				},
			},
		},
		Metrics: metricsserver.Options{BindAddress: metricsbindaddress},
	})
	if err != nil {
		logger.Error(err, "unable to start manager")
		return
	}

	if skipInstallation {
		logger.Info("skip-installation flag set, skipping installer initialisation")
	}
	hostReconciler := &reconciler.HostReconciler{
		Client:                  k8sClient,
		CmdRunner:               cloudinit.CmdRunner{},
		FileWriter:              cloudinit.FileWriter{},
		TemplateParser:          setupTemplateParser(),
		Recorder:                mgr.GetEventRecorder("hostagent-controller"),
		SkipK8sInstallation:     skipInstallation,
		UninstallScriptPath:     reconciler.DefaultUninstallScriptPath,
		EtcdDataDir:             reconciler.DefaultEtcdDataDir,
		ProvisionedHostDetector: reconciler.DefaultProvisionedHostDetector(),
	}
	if err = hostReconciler.SetupWithManager(context.TODO(), mgr); err != nil {
		logger.Error(err, "unable to create controller")
		return
	}
	if err := mgr.Start(ctx); err != nil {
		logger.Error(err, "problem running manager")
		return
	}
}

// handleBootstrapFlow gets the certificate of the host, for its ByoHost of the
// namespace and the host name, with the bootstrap kubeconfig.
func handleBootstrapFlow(logger logr.Logger, namespace, hostName string) error {
	logger.Info("initiated bootstrap kubeconfig flow")
	bootstrapClientConfig, registrationID, err := registration.LoadBootstrapConfig(bootstrapKubeConfig)
	if err != nil {
		return fmt.Errorf("client config load failed: %v", err)
	}
	byohCSR, err := registration.NewByohCSR(bootstrapClientConfig, logger, certExpiryDuration, registrationID)
	if err != nil {
		return fmt.Errorf("ByohCSR intialization failed: %v", err)
	}
	err = byohCSR.BootstrapKubeconfig(namespace, hostName)
	if err != nil {
		return fmt.Errorf("kubeconfig generation failed: %v", err)
	}
	return nil
}

// prepareCertificateRenewal validates the host's current certificate, extracts
// its observability metadata for ByoHost.status.agentInfo, and prepares the
// certificate renewal manager when the client config authenticates with the
// certificate that the agent keeps in its store. The returned start function
// starts both the certificate renewal manager and the live status reporter.
func prepareCertificateRenewal(ctx context.Context, logger logr.Logger, config *rest.Config, namespace, hostName string) (func(), *registration.CertificateInfo, error) {
	store, err := registration.NewCertificateStore(logger)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to open the certificate store: %w", err)
	}
	if !registration.UsesCertificateStore(config, store) {
		logger.Info("The kubeconfig does not use the certificate of the host that the agent keeps, so the agent does not renew it",
			"kubeconfig", registration.GetBYOHConfigPath(), "certificate", store.CurrentPath())
		certInfo, infoErr := registration.CertificateInfoFromRESTConfig(config, namespace, hostName)
		if infoErr != nil {
			logger.Info("Skipping certificate metadata reporting for non-store kubeconfig", "reason", infoErr.Error())
			return func() {}, nil, nil
		}
		if certInfo.RegistrationID == "" {
			logger.Info("Running with a legacy host certificate without a registration ID", "notAfter", certInfo.NotAfter)
		}
		return func() {}, certInfo, nil
	}
	current, err := store.Current()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to load the certificate of the host: %w", err)
	}
	// The identity cannot change with a renewal: ByoAdmission approves only the
	// CSR of a host for itself. Without this check, the agent would request a
	// certificate of the new identity again and again.
	certInfo, err := registration.CertificateInfoFromTLS(current, namespace, hostName)
	if err != nil {
		return nil, nil, err
	}
	renewalRegistrationID := certInfo.RegistrationID
	if renewalRegistrationID == "" {
		// Existing certificate uses the legacy CN without a registration ID.
		// Generate a new registration ID for the renewal template; client-go's
		// certificate.Manager detects the CN mismatch and immediately triggers
		// a migration renewal CSR.
		renewalRegistrationID, err = bootstraptoken.GenerateRegistrationID()
		if err != nil {
			return nil, nil, fmt.Errorf("failed to generate registration ID for certificate migration: %w", err)
		}
		logger.Info("Legacy host certificate detected; triggering immediate migration renewal",
			"registrationID", renewalRegistrationID, "notAfter", certInfo.NotAfter)
	}
	reporter := registration.NewCertificateStatusReporter(namespace, hostName, newFreshClientFunc(config), logger)
	notifyingStore := &registration.NotifyingCertificateStore{
		Store:    store,
		OnUpdate: reporter.Notify,
	}
	manager, err := registration.NewCertificateManager(ctx, config, notifyingStore, namespace, hostName, renewalRegistrationID, certExpiryDuration)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create the certificate manager: %w", err)
	}
	start := func() {
		reporter.Start(ctx)
		manager.Start()
		logger.Info("Started the renewal of the certificate of the host", "certificate", store.CurrentPath(), "notAfter", certInfo.NotAfter)
	}
	return start, certInfo, nil
}

// newFreshClientFunc returns a factory that creates a fresh controller-runtime
// client from a copy of config so that newly written client certificates on
// disk are loaded immediately without waiting for transport cache refresh.
func newFreshClientFunc(config *rest.Config) func() (client.Client, func(), error) {
	return func() (client.Client, func(), error) {
		copied := rest.CopyConfig(config)
		httpClient, err := rest.HTTPClientFor(copied)
		if err != nil {
			return nil, nil, err
		}
		k8sClient, err := client.New(copied, client.Options{Scheme: scheme, HTTPClient: httpClient})
		if err != nil {
			httpClient.CloseIdleConnections()
			return nil, nil, err
		}
		return k8sClient, httpClient.CloseIdleConnections, nil
	}
}

func getConfig(logger logr.Logger) *rest.Config {
	config, err := registration.LoadRESTClientConfig(registration.GetBYOHConfigPath())
	if err != nil {
		logger.Error(err, "client config load failed")
		os.Exit(1)
	}
	return config
}

func getClient(logger logr.Logger, config *rest.Config) client.Client {
	k8sClient, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		logger.Error(err, "k8s client creation failed")
		os.Exit(1)
	}

	return k8sClient
}
