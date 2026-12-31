// Copyright 2022 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	b64 "encoding/base64"
	"time"

	infrastructurev1beta1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/common/bootstraptoken"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdlatest "k8s.io/client-go/tools/clientcmd/api/latest"
	bootstraputil "k8s.io/cluster-bootstrap/token/util"
	v1beta1patch "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/patch"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// BootstrapKubeconfigReconciler reconciles a BootstrapKubeconfig object
type BootstrapKubeconfigReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

const (
	// ttl is the time to live for the generated bootstrap token
	ttl = time.Minute * 30
)

//+kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=bootstrapkubeconfigs,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=bootstrapkubeconfigs/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=bootstrapkubeconfigs/finalizers,verbs=update
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;create;delete

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *BootstrapKubeconfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconcile request received")

	// Fetch the BootstrapKubeconfig instance
	bootstrapKubeconfig := &infrastructurev1beta1.BootstrapKubeconfig{}
	err := r.Client.Get(ctx, req.NamespacedName, bootstrapKubeconfig)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if !bootstrapKubeconfig.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, bootstrapKubeconfig)
	}

	// Add the finalizer before creating the bootstrap token Secret in kube-system
	// so that deletion cleans up the cross-namespace Secret.
	if !controllerutil.ContainsFinalizer(bootstrapKubeconfig, infrastructurev1beta1.BootstrapKubeconfigFinalizer) {
		var helper *v1beta1patch.Helper
		helper, err = v1beta1patch.NewHelper(bootstrapKubeconfig, r.Client)
		if err != nil {
			return ctrl.Result{}, err
		}
		controllerutil.AddFinalizer(bootstrapKubeconfig, infrastructurev1beta1.BootstrapKubeconfigFinalizer)
		err = helper.Patch(ctx, bootstrapKubeconfig)
		if err != nil {
			return ctrl.Result{}, err
		}
	}

	// There already is bootstrap-kubeconfig data associated with this object
	// Do not create secrets again
	if bootstrapKubeconfig.Status.BootstrapKubeconfigData != nil {
		return ctrl.Result{}, nil
	}

	return r.createBootstrapKubeconfig(ctx, bootstrapKubeconfig)
}

func (r *BootstrapKubeconfigReconciler) createBootstrapKubeconfig(ctx context.Context, bootstrapKubeconfig *infrastructurev1beta1.BootstrapKubeconfig) (ctrl.Result, error) {
	tokenStr, err := bootstraputil.GenerateBootstrapToken()
	if err != nil {
		return ctrl.Result{}, err
	}

	registrationID, err := bootstraptoken.GenerateRegistrationID()
	if err != nil {
		return ctrl.Result{}, err
	}

	// The token is bound to the host of the BootstrapKubeconfig, in its
	// namespace, and to the generated registration ID.
	bootstrapKubeconfigSecret, err := bootstraptoken.GenerateSecretFromBootstrapToken(tokenStr, ttl, bootstrapKubeconfig.Namespace, bootstrapKubeconfig.Spec.HostName, registrationID)
	if err != nil {
		return ctrl.Result{}, err
	}

	// create secret
	err = r.Client.Create(ctx, bootstrapKubeconfigSecret)
	if err != nil {
		return ctrl.Result{}, err
	}

	bootstrapKubeconfigData, err := bootstraptoken.GenerateBootstrapKubeconfigFromBootstrapToken(tokenStr, bootstrapKubeconfig, registrationID)
	if err != nil {
		return ctrl.Result{}, err
	}

	caData := bootstrapKubeconfigData.Clusters[infrastructurev1beta1.DefaultClusterName].CertificateAuthorityData
	decodedCAData, err := b64.StdEncoding.DecodeString(string(caData))
	if err != nil {
		return ctrl.Result{}, err
	}

	bootstrapKubeconfigData.Clusters[infrastructurev1beta1.DefaultClusterName].CertificateAuthorityData = decodedCAData
	runtimeEncodedBootstrapKubeConfig, err := runtime.Encode(clientcmdlatest.Codec, bootstrapKubeconfigData)
	if err != nil {
		return ctrl.Result{}, err
	}

	helper, err := v1beta1patch.NewHelper(bootstrapKubeconfig, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}

	bootstrapKubeconfigDataStr := string(runtimeEncodedBootstrapKubeConfig)
	bootstrapKubeconfig.Status.BootstrapKubeconfigData = &bootstrapKubeconfigDataStr

	return ctrl.Result{}, helper.Patch(ctx, bootstrapKubeconfig)
}

func (r *BootstrapKubeconfigReconciler) reconcileDelete(ctx context.Context, bootstrapKubeconfig *infrastructurev1beta1.BootstrapKubeconfig) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	if !controllerutil.ContainsFinalizer(bootstrapKubeconfig, infrastructurev1beta1.BootstrapKubeconfigFinalizer) {
		return ctrl.Result{}, nil
	}

	if bootstrapKubeconfig.Status.BootstrapKubeconfigData != nil {
		secretName, err := bootstrapTokenSecretName(*bootstrapKubeconfig.Status.BootstrapKubeconfigData)
		if err != nil {
			logger.Error(err, "Failed to parse bootstrap token from status.bootstrapKubeconfigData; skipping Secret deletion")
		} else if secretName != "" {
			if deleteErr := r.deleteOwnedBootstrapTokenSecret(ctx, bootstrapKubeconfig, secretName); deleteErr != nil {
				return ctrl.Result{}, deleteErr
			}
		}
	}

	helper, err := v1beta1patch.NewHelper(bootstrapKubeconfig, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	controllerutil.RemoveFinalizer(bootstrapKubeconfig, infrastructurev1beta1.BootstrapKubeconfigFinalizer)
	return ctrl.Result{}, helper.Patch(ctx, bootstrapKubeconfig)
}

func (r *BootstrapKubeconfigReconciler) deleteOwnedBootstrapTokenSecret(ctx context.Context, bootstrapKubeconfig *infrastructurev1beta1.BootstrapKubeconfig, secretName string) error {
	logger := log.FromContext(ctx)
	secret := &corev1.Secret{}
	err := r.Client.Get(ctx, client.ObjectKey{
		Name:      secretName,
		Namespace: metav1.NamespaceSystem,
	}, secret)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	if secret.Annotations[infrastructurev1beta1.BootstrapTokenHostNamespaceAnnotation] != bootstrapKubeconfig.Namespace ||
		secret.Annotations[infrastructurev1beta1.BootstrapTokenHostNameAnnotation] != bootstrapKubeconfig.Spec.HostName {
		logger.Info("Bootstrap token Secret annotations do not match BootstrapKubeconfig; skipping Secret deletion",
			"secret", secretName)
		return nil
	}

	if deleteErr := r.Client.Delete(ctx, secret, client.Preconditions{UID: &secret.UID}); deleteErr != nil && !apierrors.IsNotFound(deleteErr) {
		return deleteErr
	}
	return nil
}

func bootstrapTokenSecretName(kubeconfigData string) (string, error) {
	if kubeconfigData == "" {
		return "", nil
	}
	cfg, err := clientcmd.Load([]byte(kubeconfigData))
	if err != nil {
		return "", err
	}
	authInfo, ok := cfg.AuthInfos[infrastructurev1beta1.DefaultAuth]
	if !ok || authInfo == nil || authInfo.Token == "" {
		return "", nil
	}
	tokenID, _, err := bootstraptoken.GetTokenIDSecretFromBootstrapToken(authInfo.Token)
	if err != nil {
		return "", err
	}
	return bootstraputil.BootstrapTokenSecretName(tokenID), nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *BootstrapKubeconfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&infrastructurev1beta1.BootstrapKubeconfig{}).
		Complete(r)
}
