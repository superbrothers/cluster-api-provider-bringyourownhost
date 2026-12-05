// Copyright 2022 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package v1beta1

import (
	"context"
	b64 "encoding/base64"
	"encoding/pem"
	"net/url"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// log is for logging in this package.
var bootstrapkubeconfiglog = logf.Log.WithName("bootstrapkubeconfig-resource")

// APIServerURLScheme is the url scheme for the APIServer
const APIServerURLScheme = "https"

func (r *BootstrapKubeconfig) SetupWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, r).
		WithValidator(&bootstrapKubeconfigValidator{}).
		Complete()
}

//+kubebuilder:webhook:path=/validate-infrastructure-cluster-x-k8s-io-v1beta1-bootstrapkubeconfig,mutating=false,failurePolicy=fail,sideEffects=None,groups=infrastructure.cluster.x-k8s.io,resources=bootstrapkubeconfigs,verbs=create;update,versions=v1beta1,name=vbootstrapkubeconfig.kb.io,admissionReviewVersions=v1

// bootstrapKubeconfigValidator validates BootstrapKubeconfig objects.
type bootstrapKubeconfigValidator struct{}

var _ admission.Validator[*BootstrapKubeconfig] = &bootstrapKubeconfigValidator{}

// ValidateCreate implements admission.Validator so a webhook will be registered for the type
func (*bootstrapKubeconfigValidator) ValidateCreate(_ context.Context, r *BootstrapKubeconfig) (admission.Warnings, error) {
	bootstrapkubeconfiglog.Info("validate create", "name", r.Name)

	return nil, r.validate()
}

// ValidateUpdate implements admission.Validator so a webhook will be registered for the type
func (*bootstrapKubeconfigValidator) ValidateUpdate(_ context.Context, old, r *BootstrapKubeconfig) (admission.Warnings, error) {
	bootstrapkubeconfiglog.Info("validate update", "name", r.Name)

	// The bootstrap token of the BootstrapKubeconfig is bound to the host when
	// it is created.
	if r.Spec.HostName != old.Spec.HostName {
		return nil, field.Forbidden(field.NewPath("spec").Child("hostName"), "the host name cannot be changed, as the bootstrap token is bound to it; create another BootstrapKubeconfig instead")
	}
	return nil, r.validate()
}

// ValidateDelete implements admission.Validator so a webhook will be registered for the type
func (*bootstrapKubeconfigValidator) ValidateDelete(_ context.Context, r *BootstrapKubeconfig) (admission.Warnings, error) {
	bootstrapkubeconfiglog.Info("validate delete", "name", r.Name)

	return nil, nil
}

func (r *BootstrapKubeconfig) validate() error {
	if err := r.validateAPIServer(); err != nil {
		return err
	}
	if err := r.validateHostName(); err != nil {
		return err
	}

	return r.validateCAData()
}

// validateHostName checks that the host name is a valid name of a ByoHost, a
// lowercase DNS subdomain.
func (r *BootstrapKubeconfig) validateHostName() error {
	if errs := validation.IsDNS1123Subdomain(r.Spec.HostName); len(errs) > 0 {
		return field.Invalid(field.NewPath("spec").Child("hostName"), r.Spec.HostName, "the host name must be a valid name of a ByoHost: "+strings.Join(errs, ", "))
	}
	return nil
}

func (r *BootstrapKubeconfig) validateAPIServer() error {
	if r.Spec.APIServer == "" {
		return field.Invalid(field.NewPath("spec").Child("apiserver"), r.Spec.APIServer, "APIServer field cannot be empty")
	}

	parsedURL, err := url.Parse(r.Spec.APIServer)
	if err != nil {
		return field.Invalid(field.NewPath("spec").Child("apiserver"), r.Spec.APIServer, "APIServer URL is not valid")
	}
	if !r.isURLValid(parsedURL) {
		return field.Invalid(field.NewPath("spec").Child("apiserver"), r.Spec.APIServer, "APIServer is not of the format https://hostname:port")
	}
	return nil
}

func (r *BootstrapKubeconfig) validateCAData() error {
	if r.Spec.CertificateAuthorityData == "" {
		return field.Invalid(field.NewPath("spec").Child("caData"), r.Spec.CertificateAuthorityData, "CertificateAuthorityData field cannot be empty")
	}

	decodedCAData, err := b64.StdEncoding.DecodeString(r.Spec.CertificateAuthorityData)
	if err != nil {
		return field.Invalid(field.NewPath("spec").Child("caData"), r.Spec.CertificateAuthorityData, "cannot base64 decode CertificateAuthorityData")
	}

	block, _ := pem.Decode(decodedCAData)
	if block == nil {
		return field.Invalid(field.NewPath("spec").Child("caData"), r.Spec.CertificateAuthorityData, "CertificateAuthorityData is not PEM encoded")
	}

	return nil
}

func (r *BootstrapKubeconfig) isURLValid(parsedURL *url.URL) bool {
	if parsedURL.Host == "" || parsedURL.Scheme != APIServerURLScheme || parsedURL.Port() == "" {
		return false
	}
	return true
}
