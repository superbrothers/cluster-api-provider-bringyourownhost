// Copyright 2022 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	b64 "encoding/base64"
	"fmt"
	"time"

	infrastructurev1beta1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/common/bootstraptoken"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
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

	// The bootstrap kubeconfig of this object has already been created. Do not
	// create another token.
	if bootstrapKubeconfig.Status.BootstrapKubeconfigSecret != nil {
		return ctrl.Result{}, nil
	}

	return r.createBootstrapKubeconfig(ctx, bootstrapKubeconfig)
}

func (r *BootstrapKubeconfigReconciler) createBootstrapKubeconfig(ctx context.Context, bootstrapKubeconfig *infrastructurev1beta1.BootstrapKubeconfig) (ctrl.Result, error) {
	kubeconfig, err := r.getOrCreateBootstrapKubeconfigSecret(ctx, bootstrapKubeconfig)
	if err != nil {
		return ctrl.Result{}, err
	}

	authInfo := kubeconfig.AuthInfos[infrastructurev1beta1.DefaultAuth]
	if authInfo == nil {
		return ctrl.Result{}, fmt.Errorf("the bootstrap kubeconfig of BootstrapKubeconfig %s/%s has no user %s", bootstrapKubeconfig.Namespace, bootstrapKubeconfig.Name, infrastructurev1beta1.DefaultAuth)
	}
	tokenID, _, err := bootstraptoken.GetTokenIDSecretFromBootstrapToken(authInfo.Token)
	if err != nil {
		// The error of the function has the token.
		return ctrl.Result{}, fmt.Errorf("the token in the bootstrap kubeconfig of BootstrapKubeconfig %s/%s is invalid", bootstrapKubeconfig.Namespace, bootstrapKubeconfig.Name)
	}
	registrationID, err := bootstraptoken.RegistrationIDFromKubeconfig(kubeconfig)
	if err != nil {
		return ctrl.Result{}, err
	}

	// The token is bound to the host of the BootstrapKubeconfig, in its
	// namespace, and to the generated registration ID.
	tokenSecret, err := bootstraptoken.GenerateSecretFromBootstrapToken(authInfo.Token, ttl, bootstrapKubeconfig.Namespace, bootstrapKubeconfig.Spec.HostName, registrationID)
	if err != nil {
		return ctrl.Result{}, err
	}
	// An earlier reconcile may have created it and failed to patch the status.
	if err = r.Client.Create(ctx, tokenSecret); err != nil && !apierrors.IsAlreadyExists(err) {
		return ctrl.Result{}, err
	}

	helper, err := v1beta1patch.NewHelper(bootstrapKubeconfig, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	bootstrapKubeconfig.Status.BootstrapKubeconfigSecret = &infrastructurev1beta1.SecretReference{Name: bootstrapKubeconfig.Name}
	bootstrapKubeconfig.Status.TokenID = tokenID

	return ctrl.Result{}, helper.Patch(ctx, bootstrapKubeconfig)
}

// getOrCreateBootstrapKubeconfigSecret creates the Secret with a bootstrap
// kubeconfig that has a new token and a new registration ID, and returns the
// bootstrap kubeconfig. The Secret has the name of the BootstrapKubeconfig, so
// that a reconcile after a failure uses the same token again.
func (r *BootstrapKubeconfigReconciler) getOrCreateBootstrapKubeconfigSecret(ctx context.Context, bootstrapKubeconfig *infrastructurev1beta1.BootstrapKubeconfig) (*clientcmdapi.Config, error) {
	existing := &corev1.Secret{}
	err := r.Client.Get(ctx, client.ObjectKeyFromObject(bootstrapKubeconfig), existing)
	if err == nil {
		// Do not use a Secret that this BootstrapKubeconfig does not own.
		if !metav1.IsControlledBy(existing, bootstrapKubeconfig) {
			return nil, fmt.Errorf("secret %s/%s already exists and is not controlled by BootstrapKubeconfig %s", existing.Namespace, existing.Name, bootstrapKubeconfig.Name)
		}
		return clientcmd.Load(existing.Data[infrastructurev1beta1.BootstrapKubeconfigSecretKey])
	}
	if !apierrors.IsNotFound(err) {
		return nil, err
	}

	tokenStr, err := bootstraputil.GenerateBootstrapToken()
	if err != nil {
		return nil, err
	}
	registrationID, err := bootstraptoken.GenerateRegistrationID()
	if err != nil {
		return nil, err
	}
	kubeconfig, err := bootstraptoken.GenerateBootstrapKubeconfigFromBootstrapToken(tokenStr, bootstrapKubeconfig, registrationID)
	if err != nil {
		return nil, err
	}

	caData := kubeconfig.Clusters[infrastructurev1beta1.DefaultClusterName].CertificateAuthorityData
	decodedCAData, err := b64.StdEncoding.DecodeString(string(caData))
	if err != nil {
		return nil, err
	}
	kubeconfig.Clusters[infrastructurev1beta1.DefaultClusterName].CertificateAuthorityData = decodedCAData

	encodedKubeconfig, err := runtime.Encode(clientcmdlatest.Codec, kubeconfig)
	if err != nil {
		return nil, err
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      bootstrapKubeconfig.Name,
			Namespace: bootstrapKubeconfig.Namespace,
		},
		Data: map[string][]byte{
			infrastructurev1beta1.BootstrapKubeconfigSecretKey: encodedKubeconfig,
		},
	}
	if err := controllerutil.SetControllerReference(bootstrapKubeconfig, secret, r.Client.Scheme()); err != nil {
		return nil, err
	}
	if err := r.Client.Create(ctx, secret); err != nil {
		return nil, err
	}
	return kubeconfig, nil
}

func (r *BootstrapKubeconfigReconciler) reconcileDelete(ctx context.Context, bootstrapKubeconfig *infrastructurev1beta1.BootstrapKubeconfig) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(bootstrapKubeconfig, infrastructurev1beta1.BootstrapKubeconfigFinalizer) {
		return ctrl.Result{}, nil
	}

	// Do not leave the Secret to the garbage collector, as a BootstrapKubeconfig
	// that is created again with the same name could then find the old one.
	if err := r.deleteOwnedBootstrapKubeconfigSecret(ctx, bootstrapKubeconfig); err != nil {
		return ctrl.Result{}, err
	}

	if tokenID := bootstrapKubeconfig.Status.TokenID; tokenID != "" {
		if err := r.deleteOwnedBootstrapTokenSecret(ctx, bootstrapKubeconfig, bootstraputil.BootstrapTokenSecretName(tokenID)); err != nil {
			return ctrl.Result{}, err
		}
	}

	helper, err := v1beta1patch.NewHelper(bootstrapKubeconfig, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	controllerutil.RemoveFinalizer(bootstrapKubeconfig, infrastructurev1beta1.BootstrapKubeconfigFinalizer)
	return ctrl.Result{}, helper.Patch(ctx, bootstrapKubeconfig)
}

func (r *BootstrapKubeconfigReconciler) deleteOwnedBootstrapKubeconfigSecret(ctx context.Context, bootstrapKubeconfig *infrastructurev1beta1.BootstrapKubeconfig) error {
	secret := &corev1.Secret{}
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(bootstrapKubeconfig), secret); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(secret, bootstrapKubeconfig) {
		return nil
	}
	return client.IgnoreNotFound(r.Client.Delete(ctx, secret, client.Preconditions{UID: &secret.UID}))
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

// SetupWithManager sets up the controller with the Manager.
func (r *BootstrapKubeconfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&infrastructurev1beta1.BootstrapKubeconfig{}).
		Complete(r)
}
