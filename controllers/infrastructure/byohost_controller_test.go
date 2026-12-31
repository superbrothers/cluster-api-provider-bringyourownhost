// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package controllers_test

import (
	"context"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	infrastructurev1beta1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var _ = Describe("Controllers/ByoHostController", func() {
	var (
		k8sClientUncached client.Client
		namespace         string
		hostName          string
		byoHost           *infrastructurev1beta1.ByoHost
		rbKey             types.NamespacedName
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		k8sClientUncached, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())

		namespace = "byohost-ctrl-" + util.RandomString(6)
		Expect(k8sClientUncached.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: namespace},
		})).To(Succeed())

		hostName = "host-" + util.RandomString(6)
		rbKey = types.NamespacedName{Namespace: namespace, Name: "byohost-editor-" + hostName}

		byoHost = &infrastructurev1beta1.ByoHost{
			ObjectMeta: metav1.ObjectMeta{
				Name:      hostName,
				Namespace: namespace,
			},
		}
		Expect(k8sClientUncached.Create(ctx, byoHost)).To(Succeed())
		WaitForObjectsToBePopulatedInCache(byoHost)
		DeferCleanup(func() {
			current := &infrastructurev1beta1.ByoHost{}
			if err := k8sClientUncached.Get(ctx, client.ObjectKeyFromObject(byoHost), current); err == nil {
				if len(current.Finalizers) > 0 {
					current.Finalizers = nil
					Expect(k8sClientUncached.Update(ctx, current)).To(Succeed())
				}
				Expect(client.IgnoreNotFound(k8sClientUncached.Delete(ctx, current))).To(Succeed())
			}
		})
	})

	newHostEditorRoleBinding := func() *rbacv1.RoleBinding {
		return &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:      rbKey.Name,
				Namespace: rbKey.Namespace,
			},
			RoleRef: rbacv1.RoleRef{
				APIGroup: rbacv1.GroupName,
				Kind:     "ClusterRole",
				Name:     "byoh-byohost-editor-role",
			},
			Subjects: []rbacv1.Subject{{
				APIGroup: rbacv1.GroupName,
				Kind:     rbacv1.UserKind,
				Name:     infrastructurev1beta1.HostUsername(namespace, hostName),
			}},
		}
	}

	It("should set a controller OwnerReference to the ByoHost on its editor RoleBinding and be idempotent", func() {
		rb := newHostEditorRoleBinding()
		Expect(k8sClientUncached.Create(ctx, rb)).To(Succeed())
		WaitForObjectsToBePopulatedInCache(rb)

		_, err := byoHostReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(byoHost)})
		Expect(err).NotTo(HaveOccurred())

		updated := &rbacv1.RoleBinding{}
		Expect(k8sClientUncached.Get(ctx, rbKey, updated)).To(Succeed())
		Expect(updated.OwnerReferences).To(HaveLen(1))
		Expect(updated.OwnerReferences[0].APIVersion).To(Equal(infrastructurev1beta1.GroupVersion.String()))
		Expect(updated.OwnerReferences[0].Kind).To(Equal("ByoHost"))
		Expect(updated.OwnerReferences[0].Name).To(Equal(byoHost.Name))
		Expect(updated.OwnerReferences[0].UID).To(Equal(byoHost.UID))
		Expect(ptr.Deref(updated.OwnerReferences[0].Controller, false)).To(BeTrue())
		Expect(ptr.Deref(updated.OwnerReferences[0].BlockOwnerDeletion, false)).To(BeTrue())

		// Wait for the cache to observe the OwnerReference, then reconcile a
		// second time and verify nothing changes.
		WaitForObjectToBeUpdatedInCache(updated, func(object client.Object) bool {
			return metav1.IsControlledBy(object, byoHost)
		})
		rv := updated.ResourceVersion

		_, err = byoHostReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(byoHost)})
		Expect(err).NotTo(HaveOccurred())

		afterSecond := &rbacv1.RoleBinding{}
		Expect(k8sClientUncached.Get(ctx, rbKey, afterSecond)).To(Succeed())
		Expect(afterSecond.ResourceVersion).To(Equal(rv))
	})

	It("should adopt the editor RoleBinding with a registration ID subject when spec.registrationID is set", func() {
		const registrationID = "0123456789abcdef"
		byoHost.Spec.RegistrationID = registrationID
		Expect(k8sClientUncached.Update(ctx, byoHost)).To(Succeed())
		WaitForObjectToBeUpdatedInCache(byoHost, func(object client.Object) bool {
			return object.(*infrastructurev1beta1.ByoHost).Spec.RegistrationID == registrationID
		})

		rb := newHostEditorRoleBinding()
		rb.Subjects[0].Name = infrastructurev1beta1.HostUsernameWithRegistrationID(namespace, hostName, registrationID)
		Expect(k8sClientUncached.Create(ctx, rb)).To(Succeed())
		WaitForObjectsToBePopulatedInCache(rb)

		_, err := byoHostReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(byoHost)})
		Expect(err).NotTo(HaveOccurred())

		updated := &rbacv1.RoleBinding{}
		Expect(k8sClientUncached.Get(ctx, rbKey, updated)).To(Succeed())
		Expect(metav1.IsControlledBy(updated, byoHost)).To(BeTrue())
	})

	It("should update the owned editor RoleBinding subject and revoke old RBAC when spec.registrationID is rotated", func() {
		// Ensure byoh-byohost-editor-role ClusterRole exists for RBAC checks.
		roleYAML, err := os.ReadFile(filepath.Join("..", "..", "config", "rbac", "byohost_editor_role.yaml"))
		Expect(err).NotTo(HaveOccurred())
		obj, _, err := scheme.Codecs.UniversalDeserializer().Decode(roleYAML, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		clusterRole, ok := obj.(*rbacv1.ClusterRole)
		Expect(ok).To(BeTrue())
		clusterRole.Name = "byoh-byohost-editor-role"
		if err = k8sClientUncached.Create(ctx, clusterRole); err != nil {
			Expect(apierrors.IsAlreadyExists(err)).To(BeTrue(), "%v", err)
		} else {
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClientUncached.Delete(ctx, clusterRole))).To(Succeed())
			})
		}

		const (
			oldRegID = "0123456789abcdef"
			newRegID = "fedcba9876543210"
		)
		oldUser := infrastructurev1beta1.HostUsernameWithRegistrationID(namespace, hostName, oldRegID)
		newUser := infrastructurev1beta1.HostUsernameWithRegistrationID(namespace, hostName, newRegID)

		byoHost.Spec.RegistrationID = oldRegID
		Expect(k8sClientUncached.Update(ctx, byoHost)).To(Succeed())
		WaitForObjectToBeUpdatedInCache(byoHost, func(object client.Object) bool {
			return object.(*infrastructurev1beta1.ByoHost).Spec.RegistrationID == oldRegID
		})

		rb := newHostEditorRoleBinding()
		rb.Subjects[0].Name = oldUser
		Expect(k8sClientUncached.Create(ctx, rb)).To(Succeed())
		WaitForObjectsToBePopulatedInCache(rb)

		// First reconcile adopts the RoleBinding for oldRegID.
		_, err = byoHostReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(byoHost)})
		Expect(err).NotTo(HaveOccurred())
		WaitForObjectToBeUpdatedInCache(rb, func(object client.Object) bool {
			return metav1.IsControlledBy(object, byoHost)
		})

		oldCfg := rest.CopyConfig(cfg)
		oldCfg.Impersonate = rest.ImpersonationConfig{
			UserName: oldUser,
			Groups:   []string{infrastructurev1beta1.HostsGroup, "system:authenticated"},
		}
		oldHostClient, err := client.New(oldCfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())

		newCfg := rest.CopyConfig(cfg)
		newCfg.Impersonate = rest.ImpersonationConfig{
			UserName: newUser,
			Groups:   []string{infrastructurev1beta1.HostsGroup, "system:authenticated"},
		}
		newHostClient, err := client.New(newCfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())

		// Before rotation, oldUser can read and update status; newUser is forbidden.
		got := &infrastructurev1beta1.ByoHost{}
		Expect(oldHostClient.Get(ctx, client.ObjectKeyFromObject(byoHost), got)).To(Succeed())
		Expect(apierrors.IsForbidden(newHostClient.Get(ctx, client.ObjectKeyFromObject(byoHost), &infrastructurev1beta1.ByoHost{}))).To(BeTrue())

		// Rotate spec.registrationID on ByoHost and reconcile.
		Expect(k8sClientUncached.Get(ctx, client.ObjectKeyFromObject(byoHost), byoHost)).To(Succeed())
		byoHost.Spec.RegistrationID = newRegID
		Expect(k8sClientUncached.Update(ctx, byoHost)).To(Succeed())
		WaitForObjectToBeUpdatedInCache(byoHost, func(object client.Object) bool {
			return object.(*infrastructurev1beta1.ByoHost).Spec.RegistrationID == newRegID
		})

		_, err = byoHostReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(byoHost)})
		Expect(err).NotTo(HaveOccurred())

		updatedRB := &rbacv1.RoleBinding{}
		Expect(k8sClientUncached.Get(ctx, rbKey, updatedRB)).To(Succeed())
		Expect(updatedRB.Subjects).To(ConsistOf(rbacv1.Subject{
			APIGroup: rbacv1.GroupName,
			Kind:     rbacv1.UserKind,
			Name:     newUser,
		}))

		// After rotation, oldUser gets 403 Forbidden and newUser succeeds.
		Expect(apierrors.IsForbidden(oldHostClient.Get(ctx, client.ObjectKeyFromObject(byoHost), &infrastructurev1beta1.ByoHost{}))).To(BeTrue())
		Expect(newHostClient.Get(ctx, client.ObjectKeyFromObject(byoHost), got)).To(Succeed())
		got.Status.HostInfo.Architecture = "amd64"
		Expect(newHostClient.Status().Update(ctx, got)).To(Succeed())
	})

	It("should succeed without creating a RoleBinding when none exists", func() {
		_, err := byoHostReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(byoHost)})
		Expect(err).NotTo(HaveOccurred())

		Expect(apierrors.IsNotFound(k8sClientUncached.Get(ctx, rbKey, &rbacv1.RoleBinding{}))).To(BeTrue())
	})

	It("should skip adopting a RoleBinding with an unexpected roleRef or subjects", func() {
		rb := newHostEditorRoleBinding()
		rb.RoleRef.Name = "some-other-role"
		Expect(k8sClientUncached.Create(ctx, rb)).To(Succeed())
		WaitForObjectsToBePopulatedInCache(rb)

		_, err := byoHostReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(byoHost)})
		Expect(err).NotTo(HaveOccurred())

		fetched := &rbacv1.RoleBinding{}
		Expect(k8sClientUncached.Get(ctx, rbKey, fetched)).To(Succeed())
		Expect(fetched.OwnerReferences).To(BeEmpty())
	})

	It("should return an error and not overwrite a RoleBinding already controlled by another resource", func() {
		rb := newHostEditorRoleBinding()
		rb.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: infrastructurev1beta1.GroupVersion.String(),
			Kind:       "ByoMachine",
			Name:       "other-machine",
			UID:        types.UID("other-uid"),
			Controller: ptr.To(true),
		}}
		Expect(k8sClientUncached.Create(ctx, rb)).To(Succeed())
		WaitForObjectsToBePopulatedInCache(rb)

		_, err := byoHostReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(byoHost)})
		Expect(err).To(HaveOccurred())

		fetched := &rbacv1.RoleBinding{}
		Expect(k8sClientUncached.Get(ctx, rbKey, fetched)).To(Succeed())
		Expect(fetched.OwnerReferences).To(Equal(rb.OwnerReferences))
	})

	It("should not adopt a RoleBinding while the ByoHost is being deleted", func() {
		byoHost.Finalizers = []string{"test.byoh.infrastructure.cluster.x-k8s.io/keep"}
		Expect(k8sClientUncached.Update(ctx, byoHost)).To(Succeed())
		Expect(k8sClientUncached.Delete(ctx, byoHost)).To(Succeed())
		WaitForObjectToBeUpdatedInCache(byoHost, func(object client.Object) bool {
			return !object.GetDeletionTimestamp().IsZero()
		})

		rb := newHostEditorRoleBinding()
		Expect(k8sClientUncached.Create(ctx, rb)).To(Succeed())
		WaitForObjectsToBePopulatedInCache(rb)

		_, err := byoHostReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(byoHost)})
		Expect(err).NotTo(HaveOccurred())

		fetched := &rbacv1.RoleBinding{}
		Expect(k8sClientUncached.Get(ctx, rbKey, fetched)).To(Succeed())
		Expect(fetched.OwnerReferences).To(BeEmpty())
	})
})
