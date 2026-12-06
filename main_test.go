// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

func TestManagerClientOptions(t *testing.T) {
	opts := managerClientOptions()
	if opts.Cache == nil {
		t.Fatal("managerClientOptions().Cache is nil")
	}

	foundSecret := false
	for _, obj := range opts.Cache.DisableFor {
		if _, ok := obj.(*corev1.Secret); ok {
			foundSecret = true
			break
		}
	}
	if !foundSecret {
		t.Fatal("managerClientOptions().Cache.DisableFor does not include *corev1.Secret")
	}
}

func TestManagerControllerOptions(t *testing.T) {
	opts := managerControllerOptions()
	if opts.RecoverPanic == nil || !*opts.RecoverPanic {
		t.Fatalf("managerControllerOptions().RecoverPanic = %v, want true", opts.RecoverPanic)
	}
}

func TestManagerSecretReadsWithoutListWatchRBAC(t *testing.T) {
	testEnv := &envtest.Environment{}
	adminCfg, err := testEnv.Start()
	if err != nil {
		t.Fatalf("failed to start envtest: %v", err)
	}
	t.Cleanup(func() {
		if stopErr := testEnv.Stop(); stopErr != nil {
			t.Errorf("failed to stop envtest: %v", stopErr)
		}
	})

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	adminClient, err := client.New(adminCfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("failed to create admin client: %v", err)
	}

	const testUserName = "byoh-secret-getter"
	setupSecretGetOnlyRBAC(t, ctx, adminClient, testUserName)

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-secret",
			Namespace: metav1.NamespaceDefault,
		},
		Data: map[string][]byte{"key": []byte("value")},
	}
	if createErr := adminClient.Create(ctx, secret); createErr != nil {
		t.Fatalf("failed to create secret: %v", createErr)
	}

	restrictedUser, err := testEnv.AddUser(envtest.User{Name: testUserName}, nil)
	if err != nil {
		t.Fatalf("failed to add restricted user: %v", err)
	}

	mgr, err := ctrl.NewManager(restrictedUser.Config(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Client:                 managerClientOptions(),
	})
	if err != nil {
		t.Fatalf("failed to create manager: %v", err)
	}

	mgrDone := make(chan error, 1)
	go func() {
		mgrDone <- mgr.Start(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		if startErr := <-mgrDone; startErr != nil {
			t.Errorf("manager exited with error: %v", startErr)
		}
	})

	if !mgr.GetCache().WaitForCacheSync(ctx) {
		t.Fatal("failed to sync manager cache")
	}

	// Verify mgr.GetClient() reads Secrets directly from the API server without
	// starting a Secret informer (which would require list/watch permissions).
	got := &corev1.Secret{}
	if getErr := mgr.GetClient().Get(ctx, client.ObjectKeyFromObject(secret), got); getErr != nil {
		t.Fatalf("expected mgr.GetClient().Get(secret) to succeed without list/watch RBAC, got: %v", getErr)
	}
	if string(got.Data["key"]) != "value" {
		t.Fatalf("got secret data %q, want %q", string(got.Data["key"]), "value")
	}

	// Confirm the restricted user genuinely lacks list permission on Secrets.
	var secretList corev1.SecretList
	if listErr := mgr.GetClient().List(ctx, &secretList); !apierrors.IsForbidden(listErr) {
		t.Fatalf("expected List(secrets) to be Forbidden for restricted user, got: %v", listErr)
	}
}

func setupSecretGetOnlyRBAC(t *testing.T, ctx context.Context, c client.Client, userName string) {
	t.Helper()

	role := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "secret-get-only"},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{""},
				Resources: []string{"secrets"},
				Verbs:     []string{"get"},
			},
		},
	}
	if err := c.Create(ctx, role); err != nil {
		t.Fatalf("failed to create ClusterRole: %v", err)
	}

	binding := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "secret-get-only"},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName,
			Kind:     "ClusterRole",
			Name:     role.Name,
		},
		Subjects: []rbacv1.Subject{
			{
				Kind:     rbacv1.UserKind,
				APIGroup: rbacv1.GroupName,
				Name:     userName,
			},
		},
	}
	if err := c.Create(ctx, binding); err != nil {
		t.Fatalf("failed to create ClusterRoleBinding: %v", err)
	}
}
