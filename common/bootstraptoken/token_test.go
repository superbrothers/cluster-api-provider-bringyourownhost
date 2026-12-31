// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package bootstraptoken_test

import (
	"testing"
	"time"

	infrastructurev1beta1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/common/bootstraptoken"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	clientcmdlatest "k8s.io/client-go/tools/clientcmd/api/latest"
)

func TestGenerateRegistrationID(t *testing.T) {
	id1, err := bootstraptoken.GenerateRegistrationID()
	if err != nil {
		t.Fatalf("GenerateRegistrationID failed: %v", err)
	}
	id2, err := bootstraptoken.GenerateRegistrationID()
	if err != nil {
		t.Fatalf("GenerateRegistrationID failed: %v", err)
	}
	if len(id1) != 16 {
		t.Fatalf("expected registration ID length 16, got %d (%q)", len(id1), id1)
	}
	if !infrastructurev1beta1.IsValidRegistrationID(id1) {
		t.Fatalf("generated registration ID %q is not valid", id1)
	}
	if id1 == id2 {
		t.Fatalf("expected two generated registration IDs to differ, both were %q", id1)
	}
}

func TestGenerateSecretFromBootstrapToken(t *testing.T) {
	const (
		tokenStr       = "abcdef.0123456789abcdef"
		registrationID = "0123456789abcdef"
	)

	secret, err := bootstraptoken.GenerateSecretFromBootstrapToken(tokenStr, time.Minute, "default", "host-1", registrationID)
	if err != nil {
		t.Fatalf("GenerateSecretFromBootstrapToken failed: %v", err)
	}
	if got := secret.Annotations[infrastructurev1beta1.BootstrapTokenRegistrationIDAnnotation]; got != registrationID {
		t.Fatalf("expected registration ID annotation %q, got %q", registrationID, got)
	}

	if _, err := bootstraptoken.GenerateSecretFromBootstrapToken(tokenStr, time.Minute, "default", "host-1", ""); err == nil {
		t.Fatalf("expected error for empty registration ID")
	}
	if _, err := bootstraptoken.GenerateSecretFromBootstrapToken(tokenStr, time.Minute, "default", "host-1", "INVALID!"); err == nil {
		t.Fatalf("expected error for invalid registration ID")
	}
}

func TestBootstrapKubeconfigRegistrationIDRoundTrip(t *testing.T) {
	const (
		tokenStr       = "abcdef.0123456789abcdef"
		registrationID = "0123456789abcdef"
	)

	bk := &infrastructurev1beta1.BootstrapKubeconfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-bk",
			Namespace: "default",
		},
		Spec: infrastructurev1beta1.BootstrapKubeconfigSpec{
			APIServer:                "https://127.0.0.1:6443",
			CertificateAuthorityData: "dGVzdC1jYQ==",
			HostName:                 "host-1",
		},
	}

	cfg, err := bootstraptoken.GenerateBootstrapKubeconfigFromBootstrapToken(tokenStr, bk, registrationID)
	if err != nil {
		t.Fatalf("GenerateBootstrapKubeconfigFromBootstrapToken failed: %v", err)
	}

	encoded, err := runtime.Encode(clientcmdlatest.Codec, cfg)
	if err != nil {
		t.Fatalf("runtime.Encode failed: %v", err)
	}

	loaded, err := clientcmd.Load(encoded)
	if err != nil {
		t.Fatalf("clientcmd.Load failed: %v", err)
	}

	gotID, err := bootstraptoken.RegistrationIDFromKubeconfig(loaded)
	if err != nil {
		t.Fatalf("RegistrationIDFromKubeconfig failed: %v", err)
	}
	if gotID != registrationID {
		t.Fatalf("expected registration ID %q, got %q", registrationID, gotID)
	}

	// Verify the kubeconfig still builds a valid rest.Config via clientcmd.
	restCfg, err := clientcmd.NewNonInteractiveClientConfig(*loaded, loaded.CurrentContext, &clientcmd.ConfigOverrides{}, nil).ClientConfig()
	if err != nil {
		t.Fatalf("ClientConfig failed: %v", err)
	}
	if restCfg.BearerToken != tokenStr {
		t.Fatalf("expected bearer token %q, got %q", tokenStr, restCfg.BearerToken)
	}
}

func TestRegistrationIDFromKubeconfigEdgeCases(t *testing.T) {
	if id, err := bootstraptoken.RegistrationIDFromKubeconfig(nil); err != nil || id != "" {
		t.Fatalf("expected empty id and nil err for nil config, got %q, %v", id, err)
	}

	emptyCfg := clientcmdapi.NewConfig()
	if id, err := bootstraptoken.RegistrationIDFromKubeconfig(emptyCfg); err != nil || id != "" {
		t.Fatalf("expected empty id and nil err for empty config, got %q, %v", id, err)
	}

	badCfg := &clientcmdapi.Config{
		CurrentContext: infrastructurev1beta1.DefaultContext,
		Contexts: map[string]*clientcmdapi.Context{
			infrastructurev1beta1.DefaultContext: {
				Extensions: map[string]runtime.Object{
					infrastructurev1beta1.BootstrapKubeconfigRegistrationExtension: &runtime.Unknown{
						Raw: []byte(`{"registrationID":"SHORT"}`),
					},
				},
			},
		},
	}
	if _, err := bootstraptoken.RegistrationIDFromKubeconfig(badCfg); err == nil {
		t.Fatalf("expected error for invalid registration ID in extension")
	}
}
