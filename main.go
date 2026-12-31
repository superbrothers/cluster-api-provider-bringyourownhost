// Copyright 2021 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/spf13/pflag"
	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	klog "k8s.io/klog/v2"

	admissionv1beta1 "k8s.io/api/admission/v1beta1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientset "k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	byohcontrollers "github.com/superbrothers/cluster-api-provider-bringyourownhost/controllers/infrastructure"

	infrastructurev1beta1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"

	//+kubebuilder:scaffold:imports
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/controllers/clustercache"
	"sigs.k8s.io/cluster-api/controllers/remote"
	"sigs.k8s.io/cluster-api/util/flags"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
)

var (
	scheme                = runtime.NewScheme()
	setupLog              = ctrl.Log.WithName("setup")
	enableLeaderElection  bool
	probeAddr             string
	requeuePeriod         time.Duration
	maxHostCertExpiration time.Duration
	byoMachineConcurrency int
	managerOptions        = flags.ManagerOptions{}
)

// The metrics server authenticates and authorizes the requests to the diagnostics endpoint.
// +kubebuilder:rbac:groups=authentication.k8s.io,resources=tokenreviews,verbs=create
// +kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create

func init() {
	klog.InitFlags(nil)
	// clear any discard loggers set by dependecies
	klog.ClearLogger()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(infrastructurev1beta1.AddToScheme(scheme))
	//+kubebuilder:scaffold:scheme

	utilruntime.Must(clusterv1.AddToScheme(scheme))
	utilruntime.Must(admissionv1beta1.AddToScheme(scheme))
}

func setFlags() {
	fs := pflag.CommandLine
	// Keep the klog flags, which klog.InitFlags adds to the Go flag set.
	fs.AddGoFlagSet(flag.CommandLine)
	fs.BoolVar(&enableLeaderElection, "enable-leader-election", false,
		"Enable leader election for controller manager. Enabling this will ensure there is only one active controller manager.")
	fs.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	fs.DurationVar(&requeuePeriod, "requeue-period", byohcontrollers.DefaultRequeuePeriod,
		"The interval to check again while a controller waits, such as while a ByoMachine waits for a free ByoHost.")
	fs.DurationVar(&maxHostCertExpiration, "max-host-cert-expiration", byohcontrollers.DefaultMaxHostCertExpiration,
		"Maximum allowed expiration duration for host certificate signing requests.")
	fs.IntVar(&byoMachineConcurrency, "byomachine-concurrency", 1,
		"Number of ByoMachines to process simultaneously")
	flags.AddManagerOptions(fs, &managerOptions)
	pflag.Parse()
}

// managerClientOptions returns client.Options for the controller manager.
// Caching is disabled for Secrets so the manager does not list or watch Secrets
// across the cluster and instead reads them directly from the API server.
func managerClientOptions() client.Options {
	return client.Options{
		Cache: &client.CacheOptions{
			DisableFor: []client.Object{
				&corev1.Secret{},
			},
		},
	}
}

// managerControllerOptions returns config.Controller options for the controller
// manager. RecoverPanic is enabled so an unexpected panic in one reconcile does
// not crash the manager and stop reconciliation for other tenants.
func managerControllerOptions() config.Controller {
	return config.Controller{
		RecoverPanic: ptr.To(true),
	}
}

// TODO:
// main() will have lots of 'if', '&&' and '||' which will
// increase its cyclometric complexity. Ignoring it for now.

// nolint: funlen, gocyclo
func main() {
	setFlags()
	ctrl.SetLogger(klog.Background())

	if requeuePeriod <= 0 {
		setupLog.Error(fmt.Errorf("--requeue-period must be positive, got %s", requeuePeriod), "invalid flag")
		os.Exit(1)
	}
	if maxHostCertExpiration <= 0 {
		setupLog.Error(fmt.Errorf("--max-host-cert-expiration must be positive, got %s", maxHostCertExpiration), "invalid flag")
		os.Exit(1)
	}
	if byoMachineConcurrency < 1 {
		setupLog.Error(fmt.Errorf("--byomachine-concurrency must be 1 or more, got %d", byoMachineConcurrency), "invalid flag")
		os.Exit(1)
	}

	tlsOptions, metricsOptions, err := flags.GetManagerOptions(managerOptions)
	if err != nil {
		setupLog.Error(err, "unable to get manager options")
		os.Exit(1)
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:     scheme,
		Metrics:    *metricsOptions,
		Client:     managerClientOptions(),
		Controller: managerControllerOptions(),
		WebhookServer: webhook.NewServer(webhook.Options{
			Port:    9443,
			TLSOpts: tlsOptions,
		}),
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "controller-leader-election-byoh",
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	ctx := ctrl.SetupSignalHandler()

	clusterCache, err := clustercache.SetupWithManager(ctx, mgr, clustercache.Options{
		SecretClient: mgr.GetClient(),
		Cache:        clustercache.CacheOptions{},
		Client: clustercache.ClientOptions{
			UserAgent: remote.DefaultClusterAPIUserAgent("byoh-controller-manager"),
			Cache: clustercache.ClientCacheOptions{
				DisableFor: []client.Object{
					// Don't cache ConfigMaps & Secrets of workload clusters.
					&corev1.ConfigMap{},
					&corev1.Secret{},
				},
			},
		},
	}, controller.Options{})
	if err != nil {
		setupLog.Error(err, "unable to create cluster cache")
		os.Exit(1)
	}

	if err = (&byohcontrollers.ByoMachineReconciler{
		Client:                  mgr.GetClient(),
		Scheme:                  mgr.GetScheme(),
		ClusterCache:            clusterCache,
		Recorder:                mgr.GetEventRecorder("byomachine-controller"),
		RequeuePeriod:           requeuePeriod,
		MaxConcurrentReconciles: byoMachineConcurrency,
	}).SetupWithManager(ctx, mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ByoMachine")
		os.Exit(1)
	}
	if err = (&byohcontrollers.ByoHostReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ByoHost")
		os.Exit(1)
	}
	if err = (&byohcontrollers.ByoMachineTemplateReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ByoMachineTemplate")
		os.Exit(1)
	}
	if err = (&byohcontrollers.ByoClusterReconciler{
		Client:        mgr.GetClient(),
		Scheme:        mgr.GetScheme(),
		RequeuePeriod: requeuePeriod,
	}).SetupWithManager(ctx, mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ByoCluster")
		os.Exit(1)
	}

	// Set 'MANUAL_CSR_APPROVAL=enable' to disable ByoAdmission controller. Now CSRs should be approved manually.
	if os.Getenv("MANUAL_CSR_APPROVAL") != "enable" {
		if err = (&byohcontrollers.ByoAdmissionReconciler{
			ClientSet:        clientset.NewForConfigOrDie(ctrl.GetConfigOrDie()),
			Client:           mgr.GetClient(),
			MaxCSRExpiration: maxHostCertExpiration,
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "ByoAdmission")
			os.Exit(1)
		}
	}
	if err = (&byohcontrollers.K8sInstallerConfigReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme()}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "K8sInstallerConfig")
		os.Exit(1)
	}

	mgr.GetWebhookServer().Register("/validate-infrastructure-cluster-x-k8s-io-v1beta1-byohost", &webhook.Admission{Handler: infrastructurev1beta1.NewByoHostValidator(mgr.GetScheme())})

	if err = (&byohcontrollers.BootstrapKubeconfigReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "BootstrapKubeconfig")
		os.Exit(1)
	}
	if err = (&infrastructurev1beta1.BootstrapKubeconfig{}).SetupWebhookWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "BootstrapKubeconfig")
		os.Exit(1)
	}
	//+kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}
