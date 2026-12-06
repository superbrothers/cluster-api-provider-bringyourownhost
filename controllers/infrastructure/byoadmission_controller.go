// Copyright 2022 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"fmt"
	"slices"
	"strings"

	infrav1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"
	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	clientset "k8s.io/client-go/kubernetes"
	bootstrapapi "k8s.io/cluster-bootstrap/token/api"
	bootstraputil "k8s.io/cluster-bootstrap/token/util"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	// hostCSRApprovedReason is the reason of the Approved condition.
	hostCSRApprovedReason = "Approved by ByoAdmission Controller"
	// hostCSRInvalidReason is the reason of the Denied condition.
	hostCSRInvalidReason = "ByohCSRInvalid"
	// bootstrapUsernamePrefix is the prefix of the username of a bootstrap
	// token, followed by the token ID.
	bootstrapUsernamePrefix = "system:bootstrap:"
	// maxValueLength is the length to truncate the values of a CSR to in the
	// messages and the logs, as the requester controls them.
	maxValueLength = 64
)

var (
	// oidOrganization and oidCommonName are the types of the attributes of
	// the subject that a CSR of an agent has.
	oidOrganization = asn1.ObjectIdentifier{2, 5, 4, 10}
	oidCommonName   = asn1.ObjectIdentifier{2, 5, 4, 3}
)

// hostCSRUsages are the sets of the usages that a CSR of an agent may request:
// client authentication, with the key usages that the kubelet also requests.
var hostCSRUsages = [][]certv1.KeyUsage{
	{certv1.UsageClientAuth},
	{certv1.UsageDigitalSignature, certv1.UsageClientAuth},
	{certv1.UsageDigitalSignature, certv1.UsageKeyEncipherment, certv1.UsageClientAuth},
}

// ByoAdmissionReconciler reconciles a ByoAdmission object
type ByoAdmissionReconciler struct {
	// ClientSet reads and approves the CSRs, and reads, marks and deletes the
	// Secrets of the bootstrap tokens, from the API server.
	ClientSet clientset.Interface
	// Client reads and creates ByoHosts and manages per-host RoleBindings.
	Client client.Client
}

//+kubebuilder:rbac:groups=certificates.k8s.io,resources=certificatesigningrequests,verbs=create;get;list;watch
//+kubebuilder:rbac:groups=certificates.k8s.io,resources=certificatesigningrequests/approval,verbs=update
//+kubebuilder:rbac:groups=certificates.k8s.io,resources=signers,resourceNames=kubernetes.io/kube-apiserver-client,verbs=approve
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;update;delete
//+kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=byohosts,verbs=get;list;watch;create
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=rolebindings,verbs=get;list;watch;create;update;patch

// Reconcile approves the CSRs of the agents, and denies the other CSRs that
// bootstrap tokens of BYOH or hosts request.
func (r *ByoAdmissionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var err error
	logger := log.FromContext(ctx)
	logger.Info("Reconcile request received", "object", req.NamespacedName)

	// Fetch the CSR from the api-server
	csr, err := r.ClientSet.CertificatesV1().CertificateSigningRequests().Get(ctx, req.NamespacedName.Name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			// The ByoHost watch requests the CSRs of the hosts, which have
			// been deleted after they were issued.
			logger.Info("CertificateSigningRequest not found, won't reconcile")
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, err
	}

	// Check if the CSR is already approved or denied
	if checkCSRCondition(csr.Status.Conditions, certv1.CertificateDenied) {
		logger.Info("CertificateSigningRequest is already denied", "CSR", csr.Name)
		return ctrl.Result{}, nil
	}
	if checkCSRCondition(csr.Status.Conditions, certv1.CertificateApproved) {
		logger.Info("CertificateSigningRequest is already approved", "CSR", csr.Name)
		return ctrl.Result{}, r.deleteUsedBootstrapToken(ctx, csr)
	}

	// Denying a CSR also needs the permission to approve for its signer, which
	// the manager has only for the signer of the agents. Leave the other CSRs
	// to their approvers.
	if csr.Spec.SignerName != certv1.KubeAPIServerClientSignerName {
		logger.Info("Ignoring CertificateSigningRequest for another signer", "CSR", csr.Name, "signerName", truncate(csr.Spec.SignerName))
		return ctrl.Result{}, nil
	}

	condition := certv1.CertificateSigningRequestCondition{
		Type:   certv1.CertificateApproved,
		Status: corev1.ConditionTrue,
		Reason: hostCSRApprovedReason,
	}
	namespace, hostName, invalid, err := r.checkHostCSR(ctx, csr)
	if err != nil {
		return reconcile.Result{}, err
	}
	if invalid != nil {
		condition = certv1.CertificateSigningRequestCondition{
			Type:    certv1.CertificateDenied,
			Status:  corev1.ConditionTrue,
			Reason:  hostCSRInvalidReason,
			Message: invalid.Error(),
		}
	} else {
		// Ensure the host's namespace-scoped RoleBinding before approving the
		// CSR so that the agent has permissions as soon as its certificate is
		// issued.
		err = r.reconcileHostEditorRoleBinding(ctx, namespace, hostName)
		if err != nil {
			return reconcile.Result{}, err
		}
		if isBootstrapTokenOfBYOH(csr.Spec.Username, csr.Spec.Groups) {
			// Create the ByoHost during initial registration (or re-registration
			// after clusterctl move) so that hosts do not need permission to
			// create ByoHosts. Creating it after the RoleBinding lets
			// ByoHostReconciler adopt the RoleBinding right away.
			err = r.ensureByoHost(ctx, namespace, hostName)
			if err != nil {
				return reconcile.Result{}, err
			}
		}
	}
	csr.Status.Conditions = append(csr.Status.Conditions, condition)

	logger.Info("Updating the approval of CSR", "object", req.NamespacedName, "condition", condition.Type, "message", condition.Message)
	_, err = r.ClientSet.CertificatesV1().CertificateSigningRequests().UpdateApproval(ctx, csr.Name, csr, metav1.UpdateOptions{})
	if err != nil {
		return reconcile.Result{}, err
	}

	logger.Info("Updated the approval of CSR", "object", req.NamespacedName, "condition", condition.Type)

	return ctrl.Result{}, nil
}

// checkHostCSR returns the namespace and host name of the CSR along with why
// the CSR is not one that an agent creates to register its host or renew its
// certificate, or an error to try again. When the CSR is requested with a
// bootstrap token of BYOH, it checks that the token is bound to the host and
// marks it used for the CSR. When the CSR is a renewal requested by a host, it
// checks that the ByoHost of the host still exists.
func (r *ByoAdmissionReconciler) checkHostCSR(ctx context.Context, csr *certv1.CertificateSigningRequest) (namespace, hostName string, invalid, err error) {
	namespace, hostName, invalid = validateHostCSR(csr)
	if invalid != nil {
		return "", "", invalid, nil
	}
	if !isBootstrapTokenOfBYOH(csr.Spec.Username, csr.Spec.Groups) {
		invalid, err = r.checkByoHostExists(ctx, namespace, hostName)
		return namespace, hostName, invalid, err
	}
	invalid, err = r.useBootstrapToken(ctx, csr, namespace, hostName)
	return namespace, hostName, invalid, err
}

// checkByoHostExists checks that the ByoHost of the host exists and is not
// being deleted, so that a retired or isolated host whose ByoHost has been
// deleted cannot renew its certificate.
func (r *ByoAdmissionReconciler) checkByoHostExists(ctx context.Context, namespace, hostName string) (invalid, err error) {
	byoHost := &infrav1.ByoHost{}
	key := types.NamespacedName{Namespace: namespace, Name: hostName}
	if err := r.Client.Get(ctx, key, byoHost); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("ByoHost %s not found", key), nil
		}
		return nil, fmt.Errorf("failed to get ByoHost %s: %w", key, err)
	}
	if !byoHost.DeletionTimestamp.IsZero() {
		return fmt.Errorf("ByoHost %s is being deleted", key), nil
	}
	return nil, nil
}

// ensureByoHost creates an empty ByoHost for the host if it does not already
// exist. AlreadyExists is ignored so that re-registering a host (for example
// after clusterctl move or certificate expiration) preserves the existing
// ByoHost.
func (r *ByoAdmissionReconciler) ensureByoHost(ctx context.Context, namespace, hostName string) error {
	byoHost := &infrav1.ByoHost{
		ObjectMeta: metav1.ObjectMeta{
			Name:      hostName,
			Namespace: namespace,
		},
	}
	if err := r.Client.Create(ctx, byoHost); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("failed to create ByoHost %s/%s: %w", namespace, hostName, err)
	}
	return nil
}

// reconcileHostEditorRoleBinding ensures a RoleBinding in the host's namespace
// binding the byohost-editor ClusterRole to the host's user identity. It leaves
// an existing RoleBinding intact when it already matches, updates its subjects
// when needed, and refuses to overwrite a RoleBinding owned by another
// controller or referencing a different role.
func (r *ByoAdmissionReconciler) reconcileHostEditorRoleBinding(ctx context.Context, namespace, hostName string) error {
	name := byoHostEditorRoleBindingName(hostName)
	key := types.NamespacedName{Namespace: namespace, Name: name}
	desiredRoleRef := byoHostEditorRoleRef()
	desiredSubjects := byoHostEditorSubjects(namespace, hostName)

	existing := &rbacv1.RoleBinding{}
	err := r.Client.Get(ctx, key, existing)
	if apierrors.IsNotFound(err) {
		roleBinding := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
			},
			RoleRef:  desiredRoleRef,
			Subjects: desiredSubjects,
		}
		if err = r.Client.Create(ctx, roleBinding); err != nil {
			return fmt.Errorf("failed to create RoleBinding %s: %w", key, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to get RoleBinding %s: %w", key, err)
	}

	if !existing.DeletionTimestamp.IsZero() {
		return fmt.Errorf("RoleBinding %s is being deleted", key)
	}
	if owner := metav1.GetControllerOf(existing); owner != nil && !isControlledByByoHost(existing, hostName) {
		return fmt.Errorf("RoleBinding %s is controlled by %s/%s, not ByoHost/%s", key, owner.Kind, owner.Name, hostName)
	}
	if existing.RoleRef != desiredRoleRef {
		return fmt.Errorf("RoleBinding %s has unexpected roleRef %s/%s, expected %s/%s",
			key, existing.RoleRef.Kind, existing.RoleRef.Name, desiredRoleRef.Kind, desiredRoleRef.Name)
	}
	if slices.Equal(existing.Subjects, desiredSubjects) {
		return nil
	}

	existing.Subjects = desiredSubjects
	if err := r.Client.Update(ctx, existing); err != nil {
		return fmt.Errorf("failed to update RoleBinding %s: %w", key, err)
	}
	return nil
}

// validateHostCSR returns the namespace and the host name in the common name
// of the CSR, or an error that tells why the CSR is not one that an agent
// creates to register its host or renew its certificate. The signer of the
// agents issues a certificate of any subject that the approver approves, so
// the subject and the requester have to be checked here.
func validateHostCSR(csr *certv1.CertificateSigningRequest) (namespace, hostName string, err error) {
	if csr.Spec.SignerName != certv1.KubeAPIServerClientSignerName {
		return "", "", fmt.Errorf("the signer must be %s, not %q", certv1.KubeAPIServerClientSignerName, truncate(csr.Spec.SignerName))
	}
	if !slices.ContainsFunc(hostCSRUsages, func(usages []certv1.KeyUsage) bool {
		return sameUsages(usages, csr.Spec.Usages)
	}) {
		return "", "", fmt.Errorf("the usages must be one of %v, not %s", hostCSRUsages, truncate(fmt.Sprint(csr.Spec.Usages)))
	}
	namespace, hostName, err = validateHostCSRRequest(csr.Spec.Request)
	if err != nil {
		return "", "", err
	}

	// An agent registers its host with a bootstrap token of BYOH, and then
	// renews the certificate of the host with the certificate itself, as the
	// kubelet does: the requester is the host of the common name. A host
	// cannot get a certificate of another host. The name of the CSR is not
	// checked, as the requester chooses it.
	if isBootstrapTokenOfBYOH(csr.Spec.Username, csr.Spec.Groups) {
		return namespace, hostName, nil
	}
	if host := infrav1.HostUsername(namespace, hostName); csr.Spec.Username == host && slices.Contains(csr.Spec.Groups, infrav1.HostsGroup) {
		return namespace, hostName, nil
	}
	return "", "", fmt.Errorf("the requester %q must be a bootstrap token in the group %q, or the host of the common name in the group %q",
		truncate(csr.Spec.Username), infrav1.BootstrapTokenExtraGroups, infrav1.HostsGroup)
}

// isBootstrapTokenOfBYOH returns whether the user of the username and the
// groups is a bootstrap token of BYOH.
func isBootstrapTokenOfBYOH(username string, groups []string) bool {
	return slices.Contains(groups, infrav1.BootstrapTokenExtraGroups) && strings.HasPrefix(username, bootstrapUsernamePrefix)
}

// requestedByAgent returns whether the object is a CSR requested by an agent,
// with a bootstrap token of BYOH or with the certificate of a host. The API
// server sets the requester, so the requester cannot choose it. ByoAdmission
// approves or denies only these CSRs, and leaves the others to their
// approvers.
func requestedByAgent(obj client.Object) bool {
	csr, ok := obj.(*certv1.CertificateSigningRequest)
	if !ok {
		return false
	}
	return slices.Contains(csr.Spec.Groups, infrav1.BootstrapTokenExtraGroups) || slices.Contains(csr.Spec.Groups, infrav1.HostsGroup)
}

// useBootstrapToken checks that the bootstrap token that requested the CSR is
// bound to the host of the namespace and the host name in the common name, and
// has not been used for another CSR, and marks it used for the CSR. It returns
// why the CSR is invalid, or an error to try again.
//
// The token is marked with the UID of the CSR before the CSR is approved, so
// that a second CSR of the token is denied even when the approval of the first
// one fails, and the same CSR is approved again when it is reconciled again.
// The UID tells the CSR from another CSR of the same name created after it is
// deleted. The update fails with a conflict when the Secret has changed since
// it was read, so two CSRs of a token cannot both mark it.
func (r *ByoAdmissionReconciler) useBootstrapToken(ctx context.Context, csr *certv1.CertificateSigningRequest, namespace, hostName string) (invalid, err error) {
	// The API server always sets the UID; check it so that a CSR without one
	// does not match a token without the mark.
	if csr.UID == "" {
		return fmt.Errorf("the CSR has no UID"), nil
	}
	secret, invalid, err := r.getBootstrapTokenSecret(ctx, csr.Spec.Username)
	if invalid != nil || err != nil {
		return invalid, err
	}
	tokenID := string(secret.Data[bootstrapapi.BootstrapTokenIDKey])
	boundNamespace := secret.Annotations[infrav1.BootstrapTokenHostNamespaceAnnotation]
	boundHostName := secret.Annotations[infrav1.BootstrapTokenHostNameAnnotation]
	if boundNamespace == "" || boundHostName == "" {
		return fmt.Errorf("the bootstrap token %s is not bound to a host", tokenID), nil
	}
	if boundNamespace != namespace || boundHostName != hostName {
		return fmt.Errorf("the bootstrap token %s is for the host %s/%s, not %s/%s",
			tokenID, truncate(boundNamespace), truncate(boundHostName), namespace, hostName), nil
	}
	switch usedFor := secret.Annotations[infrav1.BootstrapTokenCSRUIDAnnotation]; usedFor {
	case string(csr.UID):
		return nil, nil
	case "":
	default:
		return fmt.Errorf("the bootstrap token %s has been used for another CSR, whose UID is %s", tokenID, truncate(usedFor)), nil
	}

	secret.Annotations[infrav1.BootstrapTokenCSRUIDAnnotation] = string(csr.UID)
	if _, err := r.ClientSet.CoreV1().Secrets(metav1.NamespaceSystem).Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
		return nil, fmt.Errorf("failed to mark the bootstrap token %s used for the CSR: %w", tokenID, err)
	}
	return nil, nil
}

// getBootstrapTokenSecret returns the Secret of the bootstrap token of the
// username of a requester, or why the requester has no such token, or an
// error to try again.
func (r *ByoAdmissionReconciler) getBootstrapTokenSecret(ctx context.Context, username string) (secret *corev1.Secret, invalid, err error) {
	tokenID, ok := strings.CutPrefix(username, bootstrapUsernamePrefix)
	if !ok || !bootstraputil.IsValidBootstrapTokenID(tokenID) {
		return nil, fmt.Errorf("the requester %q is not a bootstrap token", truncate(username)), nil
	}
	secret, err = r.ClientSet.CoreV1().Secrets(metav1.NamespaceSystem).Get(ctx, bootstraputil.BootstrapTokenSecretName(tokenID), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("the bootstrap token %s of the requester is not found", tokenID), nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get the bootstrap token %s: %w", tokenID, err)
	}
	if secret.Type != bootstrapapi.SecretTypeBootstrapToken || string(secret.Data[bootstrapapi.BootstrapTokenIDKey]) != tokenID {
		return nil, fmt.Errorf("the Secret of the bootstrap token %s is not a bootstrap token", tokenID), nil
	}
	return secret, nil, nil
}

// deleteUsedBootstrapToken deletes the bootstrap token that the approved CSR
// has used, once its certificate is issued and the ByoHost of the host
// exists, so that nobody can use the token any more.
//
// The agent watches the CSR with the token until it gets the certificate, so
// the token is not deleted when the CSR is approved. Because ByoAdmission
// creates the ByoHost before approving the CSR, the token is deleted as soon
// as the certificate is issued; the agent gets the certificate from the watch
// that it has opened before.
func (r *ByoAdmissionReconciler) deleteUsedBootstrapToken(ctx context.Context, csr *certv1.CertificateSigningRequest) error {
	logger := log.FromContext(ctx)
	if len(csr.Status.Certificate) == 0 {
		return nil
	}
	secret, invalid, err := r.getBootstrapTokenSecret(ctx, csr.Spec.Username)
	if err != nil {
		return err
	}
	// The token is not found when it has been deleted, or the requester is
	// not a bootstrap token, for a CSR that someone else has approved.
	if invalid != nil {
		return nil
	}
	if secret.Annotations[infrav1.BootstrapTokenCSRUIDAnnotation] != string(csr.UID) {
		return nil
	}
	host := types.NamespacedName{
		Namespace: secret.Annotations[infrav1.BootstrapTokenHostNamespaceAnnotation],
		Name:      secret.Annotations[infrav1.BootstrapTokenHostNameAnnotation],
	}
	if err = r.Client.Get(ctx, host, &infrav1.ByoHost{}); err != nil {
		// The ByoHost watch reconciles the CSR again when it is created.
		return client.IgnoreNotFound(err)
	}

	logger.Info("Deleting the bootstrap token that the host has used", "CSR", csr.Name, "byohost", host, "secret", secret.Name)
	err = r.ClientSet.CoreV1().Secrets(metav1.NamespaceSystem).Delete(ctx, secret.Name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &secret.UID, ResourceVersion: &secret.ResourceVersion},
	})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// validateHostCSRRequest returns the namespace and the host name in the
// common name of the certificate request of the CSR, or an error that tells
// why the request is not one of a host.
//
// useBootstrapToken checks the namespace and the host name against the
// bootstrap token that requests the certificate.
func validateHostCSRRequest(pemRequest []byte) (namespace, hostName string, err error) {
	block, _ := pem.Decode(pemRequest)
	if block == nil || block.Type != "CERTIFICATE REQUEST" {
		return "", "", fmt.Errorf("the request must be a PEM-encoded CERTIFICATE REQUEST")
	}
	request, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return "", "", fmt.Errorf("failed to parse the request: %w", err)
	}
	if err := request.CheckSignature(); err != nil {
		return "", "", fmt.Errorf("the signature of the request is invalid: %w", err)
	}

	subject := request.Subject
	if !slices.Equal(subject.Organization, []string{infrav1.HostsGroup}) {
		return "", "", fmt.Errorf("the organization must be only %q, not %s", infrav1.HostsGroup, truncate(fmt.Sprintf("%q", subject.Organization)))
	}
	identity, ok := strings.CutPrefix(subject.CommonName, infrav1.HostUsernamePrefix)
	if ok {
		namespace, hostName, ok = strings.Cut(identity, ":")
	}
	if !ok {
		return "", "", fmt.Errorf("the common name must be %s<namespace>:<host name>, not %q", infrav1.HostUsernamePrefix, truncate(subject.CommonName))
	}
	if errs := validation.IsDNS1123Label(namespace); len(errs) > 0 {
		return "", "", fmt.Errorf("the namespace %q in the common name is invalid: %s", truncate(namespace), strings.Join(errs, ", "))
	}
	if errs := validation.IsDNS1123Subdomain(hostName); len(errs) > 0 {
		return "", "", fmt.Errorf("the host name %q in the common name is invalid: %s", truncate(hostName), strings.Join(errs, ", "))
	}
	// The subject must have no other attributes, such as an organizational
	// unit or a user ID, nor a second common name, as the API server or other
	// authenticators of the certificate may read them.
	if !hasOnlyOrganizationAndCommonName(subject.Names) {
		return "", "", fmt.Errorf("the subject must have only one organization and one common name, not %d attributes", len(subject.Names))
	}
	if len(request.DNSNames) > 0 || len(request.IPAddresses) > 0 || len(request.EmailAddresses) > 0 || len(request.URIs) > 0 {
		return "", "", fmt.Errorf("the request must not have subject alternative names")
	}
	return namespace, hostName, nil
}

// hasOnlyOrganizationAndCommonName returns whether the attributes of a subject
// are exactly one organization and one common name.
func hasOnlyOrganizationAndCommonName(names []pkix.AttributeTypeAndValue) bool {
	if len(names) != 2 { //nolint:mnd
		return false
	}
	var organizations, commonNames int
	for _, attribute := range names {
		switch {
		case attribute.Type.Equal(oidOrganization):
			organizations++
		case attribute.Type.Equal(oidCommonName):
			commonNames++
		}
	}
	return organizations == 1 && commonNames == 1
}

// truncate returns the value cut to maxValueLength runes, so that a long value
// in a CSR does not make the messages and the logs too long.
func truncate(value string) string {
	runes := []rune(value)
	if len(runes) <= maxValueLength {
		return value
	}
	return string(runes[:maxValueLength]) + "..."
}

// sameUsages returns whether the two lists have the same usages, in any order.
func sameUsages(a, b []certv1.KeyUsage) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(slices.Compact(a), slices.Compact(b))
}

// Check if the CSR has the given condition.
func checkCSRCondition(conditions []certv1.CertificateSigningRequestCondition, conditionType certv1.RequestConditionType) bool {
	for _, condition := range conditions {
		if condition.Type == conditionType {
			return true
		}
	}
	return false
}

// csrsForByoHost returns the reconcile requests for the approved bootstrap
// CSRs of the given ByoHost, so that ByoAdmission deletes the bootstrap token
// once the ByoHost is created.
func (r *ByoAdmissionReconciler) csrsForByoHost(ctx context.Context, o client.Object) []reconcile.Request {
	logger := log.FromContext(ctx)
	var csrList certv1.CertificateSigningRequestList
	if err := r.Client.List(ctx, &csrList); err != nil {
		logger.Error(err, "failed to list CSRs for ByoHost", "byohost", types.NamespacedName{Namespace: o.GetNamespace(), Name: o.GetName()})
		return nil
	}
	var requests []reconcile.Request
	for i := range csrList.Items {
		csr := &csrList.Items[i]
		if !isBootstrapTokenOfBYOH(csr.Spec.Username, csr.Spec.Groups) {
			continue
		}
		if !checkCSRCondition(csr.Status.Conditions, certv1.CertificateApproved) {
			continue
		}
		namespace, hostName, err := validateHostCSRRequest(csr.Spec.Request)
		if err != nil || namespace != o.GetNamespace() || hostName != o.GetName() {
			continue
		}
		requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Name: csr.Name}})
	}
	return requests
}

// SetupWithManager sets up the controller with the Manager.
func (r *ByoAdmissionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&certv1.CertificateSigningRequest{}, builder.WithPredicates(predicate.NewPredicateFuncs(requestedByAgent))).
		// Reconcile the CSRs of a host when its ByoHost is created, to delete
		// the bootstrap token that the host has used. The updates of the
		// ByoHosts are not needed.
		Watches(&infrav1.ByoHost{}, handler.EnqueueRequestsFromMapFunc(r.csrsForByoHost), builder.WithPredicates(predicate.Funcs{
			CreateFunc:  func(event.CreateEvent) bool { return true },
			UpdateFunc:  func(event.UpdateEvent) bool { return false },
			DeleteFunc:  func(event.DeleteEvent) bool { return false },
			GenericFunc: func(event.GenericEvent) bool { return false },
		})).
		Complete(r)
}
