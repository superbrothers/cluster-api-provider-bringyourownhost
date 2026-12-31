// Copyright 2021 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package v1beta1_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	byohv1beta1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clusterctlv1 "sigs.k8s.io/cluster-api/cmd/clusterctl/api/v1alpha3"
	v1beta1patch "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/patch"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func newByoHost(name string) *byohv1beta1.ByoHost {
	return &byohv1beta1.ByoHost{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ByoHost",
			APIVersion: "infrastructure.cluster.x-k8s.io/v1beta1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
		},
		Spec: byohv1beta1.ByoHostSpec{},
	}
}

// deleteByoHost deletes a ByoHost as an administrator, after detaching it from
// its ByoMachine.
func deleteByoHost(byoHost *byohv1beta1.ByoHost) {
	current := &byohv1beta1.ByoHost{}
	err := k8sClient.Get(ctx, client.ObjectKeyFromObject(byoHost), current)
	if apierrors.IsNotFound(err) {
		return
	}
	Expect(err).NotTo(HaveOccurred())
	if current.Spec.ByoMachineRef != nil {
		ph, err := v1beta1patch.NewHelper(current, k8sClient)
		Expect(err).NotTo(HaveOccurred())
		current.Spec = byohv1beta1.ByoHostSpec{RegistrationID: current.Spec.RegistrationID}
		Expect(ph.Patch(ctx, current)).To(Succeed())
	}
	Expect(k8sClient.Delete(ctx, current)).To(Succeed())
}

// attach attaches a ByoHost to the ByoMachine byomachine1 as an
// administrator, in the way the controller does.
func attach(byoHost *byohv1beta1.ByoHost) {
	ph, err := v1beta1patch.NewHelper(byoHost, k8sClient)
	Expect(err).NotTo(HaveOccurred())
	byoHost.Spec.ByoMachineRef = &byohv1beta1.ByoMachineReference{Name: "byomachine1", UID: "uid-of-byomachine1"}
	byoHost.Spec.BootstrapSecret = &byohv1beta1.SecretReference{Name: "byomachine1"}
	Expect(ph.Patch(ctx, byoHost)).To(Succeed())
}

// grantToHost3 lets the agent of host3 use the verbs on ByoHosts with RBAC,
// beyond the RBAC of the agents, so that a test checks the webhook alone.
func grantToHost3(verbs ...string) {
	role := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "test-byohost-host3-"},
		Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{"infrastructure.cluster.x-k8s.io"},
			Resources: []string{"byohosts"},
			Verbs:     verbs,
		}},
	}
	Expect(k8sClient.Create(ctx, role)).To(Succeed())
	DeferCleanup(func() { Expect(k8sClient.Delete(ctx, role)).To(Succeed()) })
	binding := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "test-byohost-host3-"},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: role.Name},
		Subjects:   []rbacv1.Subject{{APIGroup: "rbac.authorization.k8s.io", Kind: "User", Name: "byoh:host:default:host3"}},
	}
	Expect(k8sClient.Create(ctx, binding)).To(Succeed())
	DeferCleanup(func() { Expect(k8sClient.Delete(ctx, binding)).To(Succeed()) })
}

// createNamespace creates the namespace of the name, if it does not exist, and
// returns its name.
func createNamespace(name string) string {
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := k8sClient.Create(ctx, namespace); err != nil {
		Expect(apierrors.IsAlreadyExists(err)).To(BeTrue(), "%v", err)
	}
	return name
}

// denied returns the error message of the webhook that denies a request.
func denied(message string) string {
	return `admission webhook "vbyohost.kb.io" denied the request: ` + message
}

var _ = Describe("ByohostWebhook", func() {
	BeforeEach(func() {
		ctx = context.Background()
	})

	Context("When ByoHost gets a delete request", func() {
		var byoHost *byohv1beta1.ByoHost
		BeforeEach(func() {
			byoHost = newByoHost("host1")
			Expect(k8sClient.Create(ctx, byoHost)).Should(Succeed())
		})
		AfterEach(func() {
			deleteByoHost(byoHost)
		})

		It("should not let the agent of the host delete it with RBAC", func() {
			err := ValidUserK8sClient.Delete(ctx, byoHost)
			Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
			Expect(err.Error()).To(ContainSubstring(`User "byoh:host:default:host1" cannot delete resource "byohosts"`))
		})

		It("should reject the request from an agent in the webhook even when RBAC allows it", func() {
			host3 := newByoHost("host3")
			Expect(k8sClient.Create(ctx, host3)).To(Succeed())
			DeferCleanup(deleteByoHost, host3)
			grantToHost3("delete")

			Eventually(func() string {
				err := Host3K8sClient.Delete(ctx, host3)
				if err == nil {
					return ""
				}
				return err.Error()
			}).Should(Equal(denied("byoh:host:default:host3 cannot delete ByoHost default/host3: a member of byoh:hosts cannot delete ByoHosts")))
		})

		It("should allow the request from an administrator", func() {
			Expect(k8sClient.Delete(ctx, byoHost)).To(Succeed())
		})

		It("should reject the request when the ByoHost is attached to a ByoMachine", func() {
			attach(byoHost)
			err := k8sClient.Delete(ctx, byoHost)
			Expect(err).To(MatchError(denied("cannot delete ByoHost host1 while it is attached to ByoMachine byomachine1 (spec.byoMachineRef)")))
		})

		It("should allow the request when the ByoHost is attached to a ByoMachine and has the delete-for-move annotation", func() {
			attach(byoHost)
			ph, err := v1beta1patch.NewHelper(byoHost, k8sClient)
			Expect(err).NotTo(HaveOccurred())
			byoHost.Annotations = map[string]string{clusterctlv1.DeleteForMoveAnnotation: ""}
			Expect(ph.Patch(ctx, byoHost)).To(Succeed())

			Expect(k8sClient.Delete(ctx, byoHost)).To(Succeed())
		})

		It("should reject the request from an agent even when the ByoHost has the delete-for-move annotation", func() {
			host3 := newByoHost("host3")
			Expect(k8sClient.Create(ctx, host3)).To(Succeed())
			DeferCleanup(deleteByoHost, host3)
			attach(host3)
			ph, err := v1beta1patch.NewHelper(host3, k8sClient)
			Expect(err).NotTo(HaveOccurred())
			host3.Annotations = map[string]string{clusterctlv1.DeleteForMoveAnnotation: ""}
			Expect(ph.Patch(ctx, host3)).To(Succeed())
			grantToHost3("delete")

			Eventually(func() string {
				err := Host3K8sClient.Delete(ctx, host3)
				if err == nil {
					return ""
				}
				return err.Error()
			}).Should(Equal(denied("byoh:host:default:host3 cannot delete ByoHost default/host3: a member of byoh:hosts cannot delete ByoHosts")))
		})
	})

	Context("When ByoHost gets a create request", func() {
		var byoHost *byohv1beta1.ByoHost
		BeforeEach(func() {
			byoHost = newByoHost("host1")
		})
		AfterEach(func() {
			deleteByoHost(byoHost)
		})

		It("should not let the agent of the host create it with RBAC", func() {
			err := ValidUserK8sClient.Create(ctx, byoHost)
			Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
			Expect(err.Error()).To(ContainSubstring(`User "byoh:host:default:host1" cannot create resource "byohosts"`))
		})

		It("should not let an invalid user in byoh:hosts create it with RBAC", func() {
			err := InvalidUserK8sClient.Create(ctx, byoHost)
			Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
			Expect(err.Error()).To(ContainSubstring(`User "test-user" cannot create resource "byohosts"`))
		})

		It("should reject the request from an agent in the webhook even when RBAC allows it", func() {
			host3 := newByoHost("host3")
			DeferCleanup(deleteByoHost, host3)
			grantToHost3("create")

			Eventually(func() string {
				err := Host3K8sClient.Create(ctx, host3)
				if err == nil {
					return ""
				}
				return err.Error()
			}).Should(Equal(denied("byoh:host:default:host3 cannot create ByoHost default/host3: a member of byoh:hosts cannot create ByoHosts")))
		})

		It("should allow the request from an administrator", func() {
			Expect(k8sClient.Create(ctx, byoHost)).Should(Succeed())
		})

		DescribeTable("should accept valid spec.registrationID values",
			func(registrationID string) {
				byoHost.Spec.RegistrationID = registrationID
				Expect(k8sClient.Create(ctx, byoHost)).To(Succeed())
			},
			Entry("8 lowercase alphanumeric chars", "abcd1234"),
			Entry("32 lowercase alphanumeric chars", "0123456789abcdef0123456789abcdef"),
		)

		DescribeTable("should reject invalid spec.registrationID values via CRD validation",
			func(registrationID string) {
				byoHost.Spec.RegistrationID = registrationID
				err := k8sClient.Create(ctx, byoHost)
				Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%v", err)
			},
			Entry("too short (7 chars)", "abc1234"),
			Entry("too long (33 chars)", "0123456789abcdef0123456789abcdef0"),
			Entry("uppercase letters", "ABCD1234"),
			Entry("contains colon", "abcd:1234"),
			Entry("contains hyphen", "abcd-1234"),
		)
	})

	Context("When ByoHost gets an update request", func() {
		var byoHost *byohv1beta1.ByoHost
		BeforeEach(func() {
			byoHost = newByoHost("host1")
			byoHost.Labels = map[string]string{"role": "worker"}
			Expect(k8sClient.Create(ctx, byoHost)).Should(Succeed())
		})
		AfterEach(func() {
			deleteByoHost(byoHost)
		})

		It("should allow the agent of the host to report its status", func() {
			ph, err := v1beta1patch.NewHelper(byoHost, ValidUserK8sClient)
			Expect(err).NotTo(HaveOccurred())
			byoHost.Status.HostInfo.Architecture = "arm64"
			Expect(ph.Patch(ctx, byoHost)).To(Succeed())

			updated := &byohv1beta1.ByoHost{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: "host1"}, updated)).To(Succeed())
			Expect(updated.Status.HostInfo.Architecture).To(Equal("arm64"))
		})

		It("should not let the agents update a ByoHost other than its status with RBAC", func() {
			byoHost.Labels["role"] = "control-plane"
			err := ValidUserK8sClient.Update(ctx, byoHost)
			Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
			Expect(err.Error()).To(ContainSubstring(`User "byoh:host:default:host1" cannot update resource "byohosts"`))
			err = InvalidUserK8sClient.Update(ctx, byoHost)
			Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
		})

		It("should reject an agent updating a ByoHost other than its status in the webhook even when RBAC allows it", func() {
			host3 := newByoHost("host3")
			Expect(k8sClient.Create(ctx, host3)).To(Succeed())
			DeferCleanup(deleteByoHost, host3)
			grantToHost3("update")

			host3.Labels = map[string]string{"role": "control-plane"}
			Eventually(func() string {
				err := Host3K8sClient.Update(ctx, host3)
				if err == nil {
					return ""
				}
				return err.Error()
			}).Should(Equal(denied("byoh:host:default:host3 cannot update ByoHost default/host3: a member of byoh:hosts can update only the status of a ByoHost")))
		})

		It("should reject the agent updating the status of another host", func() {
			host2 := newByoHost("host2")
			Expect(k8sClient.Create(ctx, host2)).To(Succeed())
			DeferCleanup(deleteByoHost, host2)

			host2.Status.LastReset = &byohv1beta1.LastReset{ByoMachineUID: "uid-of-byomachine1", Time: metav1.Now()}
			err := ValidUserK8sClient.Status().Update(ctx, host2)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("byoh:host:default:host1 cannot update the status of ByoHost default/host2"))
		})

		It("should reject the agent updating the status of the ByoHost of its name in another namespace", func() {
			sameName := newByoHost("host1")
			sameName.Namespace = createNamespace("byohost-webhook-other")
			Expect(k8sClient.Create(ctx, sameName)).To(Succeed())
			DeferCleanup(deleteByoHost, sameName)

			sameName.Status.LastReset = &byohv1beta1.LastReset{ByoMachineUID: "uid-of-byomachine1", Time: metav1.Now()}
			err := ValidUserK8sClient.Status().Update(ctx, sameName)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("byoh:host:default:host1 cannot update the status of ByoHost byohost-webhook-other/host1"))
		})

		It("should allow the request from an administrator", func() {
			byoHost.Labels["role"] = "control-plane"
			Expect(k8sClient.Update(ctx, byoHost)).Should(Succeed())
		})

		It("should reject a registration-ID-suffixed agent updating status of an unmigrated ByoHost", func() {
			byoHost.Status.HostInfo.Architecture = "arm64"
			err := RegisteredHost1K8sClient.Status().Update(ctx, byoHost)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("byoh:host:default:host1:abcd1234 cannot update the status of ByoHost default/host1"))
		})

		It("should enforce monotonic spec.registrationID and match host identity after migration and rotation", func() {
			// Migrate unmigrated host by setting spec.registrationID.
			byoHost.Spec.RegistrationID = "abcd1234"
			Expect(k8sClient.Update(ctx, byoHost)).To(Succeed())

			// Clearing spec.registrationID once set must be rejected.
			cleared := byoHost.DeepCopy()
			cleared.Spec.RegistrationID = ""
			err := k8sClient.Update(ctx, cleared)
			Expect(err).To(MatchError(denied("cannot clear spec.registrationID of ByoHost default/host1 once set")))

			// Legacy username without registration ID must now be rejected.
			legacyStatus := byoHost.DeepCopy()
			legacyStatus.Status.HostInfo.Architecture = "arm64"
			err = ValidUserK8sClient.Status().Update(ctx, legacyStatus)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("byoh:host:default:host1 cannot update the status of ByoHost default/host1"))

			// Mismatched registration ID must be rejected.
			mismatchedStatus := byoHost.DeepCopy()
			mismatchedStatus.Status.HostInfo.Architecture = "arm64"
			err = RegisteredHost1RotatedK8sClient.Status().Update(ctx, mismatchedStatus)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("byoh:host:default:host1:efgh5678 cannot update the status of ByoHost default/host1"))

			// Matching registration ID is allowed to update status.
			ph, err := v1beta1patch.NewHelper(byoHost, RegisteredHost1K8sClient)
			Expect(err).NotTo(HaveOccurred())
			byoHost.Status.HostInfo.Architecture = "arm64"
			Expect(ph.Patch(ctx, byoHost)).To(Succeed())

			// Agent still cannot modify spec.registrationID.
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: "host1"}, byoHost)).To(Succeed())
			agentSpecUpdate := byoHost.DeepCopy()
			agentSpecUpdate.Spec.RegistrationID = "efgh5678"
			err = RegisteredHost1K8sClient.Update(ctx, agentSpecUpdate)
			Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)

			// Rotating spec.registrationID to a new valid non-empty value is allowed.
			byoHost.Spec.RegistrationID = "efgh5678"
			Expect(k8sClient.Update(ctx, byoHost)).To(Succeed())

			// Previous registration ID is now rejected, and new registration ID is accepted.
			oldIDStatus := byoHost.DeepCopy()
			oldIDStatus.Status.HostInfo.Architecture = "amd64"
			err = RegisteredHost1K8sClient.Status().Update(ctx, oldIDStatus)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("byoh:host:default:host1:abcd1234 cannot update the status of ByoHost default/host1"))

			ph, err = v1beta1patch.NewHelper(byoHost, RegisteredHost1RotatedK8sClient)
			Expect(err).NotTo(HaveOccurred())
			byoHost.Status.HostInfo.Architecture = "amd64"
			Expect(ph.Patch(ctx, byoHost)).To(Succeed())

			updated := &byohv1beta1.ByoHost{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: "host1"}, updated)).To(Succeed())
			Expect(updated.Status.HostInfo.Architecture).To(Equal("amd64"))
		})
	})
})
