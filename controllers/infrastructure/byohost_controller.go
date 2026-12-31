// Copyright 2021 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"slices"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	infrastructurev1beta1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"
)

const (
	// byoHostEditorRoleBindingPrefix is the prefix of the per-host RoleBinding
	// granting a host access to ByoHosts and Events in its own namespace.
	byoHostEditorRoleBindingPrefix = "byohost-editor-"
	// byoHostEditorClusterRoleName is the name of the ClusterRole installed by
	// config/default (config/rbac/byohost_editor_role.yaml with namePrefix
	// "byoh-").
	byoHostEditorClusterRoleName = "byoh-byohost-editor-role"
)

// byoHostEditorRoleBindingName returns the name of the RoleBinding that grants
// a host access to ByoHosts and Events in its own namespace.
func byoHostEditorRoleBindingName(hostName string) string {
	return byoHostEditorRoleBindingPrefix + hostName
}

// byoHostEditorRoleRef returns the RoleRef for a host's editor RoleBinding.
func byoHostEditorRoleRef() rbacv1.RoleRef {
	return rbacv1.RoleRef{
		APIGroup: rbacv1.GroupName,
		Kind:     "ClusterRole",
		Name:     byoHostEditorClusterRoleName,
	}
}

// byoHostEditorSubjects returns the Subjects for a host's editor RoleBinding.
func byoHostEditorSubjects(namespace, hostName, registrationID string) []rbacv1.Subject {
	return []rbacv1.Subject{{
		APIGroup: rbacv1.GroupName,
		Kind:     rbacv1.UserKind,
		Name:     infrastructurev1beta1.HostUsernameWithRegistrationID(namespace, hostName, registrationID),
	}}
}

// isControlledByByoHost returns whether obj has a controller OwnerReference
// pointing to the ByoHost of the given name.
func isControlledByByoHost(obj metav1.Object, hostName string) bool {
	owner := metav1.GetControllerOf(obj)
	return owner != nil &&
		owner.APIVersion == infrastructurev1beta1.GroupVersion.String() &&
		owner.Kind == "ByoHost" &&
		owner.Name == hostName
}

// ByoHostReconciler reconciles a ByoHost object
type ByoHostReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

//+kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=byohosts,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=byohosts/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=byohosts/finalizers,verbs=update
//+kubebuilder:rbac:groups=certificates.k8s.io,resources=certificatesigningrequests,verbs=create;get;watch
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=rolebindings,verbs=get;list;watch;update;patch

// Reconcile sets the ByoHost as the controller owner of its per-host editor
// RoleBinding so that Kubernetes garbage collection removes the RoleBinding
// when the ByoHost is deleted.
func (r *ByoHostReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	byoHost := &infrastructurev1beta1.ByoHost{}
	if err := r.Get(ctx, req.NamespacedName, byoHost); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Do not adopt children while the ByoHost is being deleted.
	if !byoHost.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	roleBinding := &rbacv1.RoleBinding{}
	rbKey := types.NamespacedName{
		Namespace: byoHost.Namespace,
		Name:      byoHostEditorRoleBindingName(byoHost.Name),
	}
	if err := r.Get(ctx, rbKey, roleBinding); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// Do not adopt a RoleBinding that is already being deleted.
	if !roleBinding.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	desiredSubjects := byoHostEditorSubjects(byoHost.Namespace, byoHost.Name, byoHost.Spec.RegistrationID)

	if metav1.IsControlledBy(roleBinding, byoHost) {
		if roleBinding.RoleRef != byoHostEditorRoleRef() || slices.Equal(roleBinding.Subjects, desiredSubjects) {
			return ctrl.Result{}, nil
		}
		roleBinding.Subjects = desiredSubjects
		if err := r.Update(ctx, roleBinding); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	if roleBinding.RoleRef != byoHostEditorRoleRef() || !slices.Equal(roleBinding.Subjects, desiredSubjects) {
		logger.Info("Skipping adoption of RoleBinding with unexpected roleRef or subjects", "roleBinding", rbKey)
		return ctrl.Result{}, nil
	}

	scheme := r.Scheme
	if scheme == nil {
		scheme = r.Client.Scheme()
	}
	if err := controllerutil.SetControllerReference(byoHost, roleBinding, scheme); err != nil {
		return ctrl.Result{}, err
	}

	if err := r.Update(ctx, roleBinding); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *ByoHostReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&infrastructurev1beta1.ByoHost{}).
		Owns(&rbacv1.RoleBinding{}).
		Complete(r)
}
