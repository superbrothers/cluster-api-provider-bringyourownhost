// Copyright 2022 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package v1beta1

import (
	"context"
	"encoding/json"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionv1 "k8s.io/api/admission/v1"
	v1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

var _ = Describe("ByohostWebhook/Unit", func() {
	schema := runtime.NewScheme()
	err := AddToScheme(schema)
	Expect(err).NotTo(HaveOccurred())
	v := NewByoHostValidator(schema)

	newByoHost := func(name string) *ByoHost {
		return &ByoHost{
			TypeMeta: metav1.TypeMeta{
				Kind:       "ByoHost",
				APIVersion: "infrastructure.cluster.x-k8s.io/v1beta1",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
			},
			Spec: ByoHostSpec{},
		}
	}
	rawExtension := func(byoHost *ByoHost) runtime.RawExtension {
		raw, marshalErr := json.Marshal(byoHost)
		Expect(marshalErr).ShouldNot(HaveOccurred())
		return runtime.RawExtension{Raw: raw, Object: byoHost}
	}
	// newRequest returns a request of the operation on the subresource of the
	// ByoHost by the user. A deletion has the ByoHost as the old object, and
	// the others as the object.
	newRequest := func(operation admissionv1.Operation, subResource string, byoHost *ByoHost, user v1.UserInfo) admission.Request {
		request := admissionv1.AdmissionRequest{
			Operation:   operation,
			SubResource: subResource,
			UserInfo:    user,
		}
		if operation == admissionv1.Delete {
			request.OldObject = rawExtension(byoHost)
		} else {
			request.Object = rawExtension(byoHost)
			if operation == admissionv1.Update {
				request.OldObject = rawExtension(byoHost)
			}
		}
		return admission.Request{AdmissionRequest: request}
	}
	newUpdateRequest := func(subResource string, oldByoHost, newByoHost *ByoHost, user v1.UserInfo) admission.Request {
		return admission.Request{
			AdmissionRequest: admissionv1.AdmissionRequest{
				Operation:   admissionv1.Update,
				SubResource: subResource,
				UserInfo:    user,
				OldObject:   rawExtension(oldByoHost),
				Object:      rawExtension(newByoHost),
			},
		}
	}
	agent := func(name string) v1.UserInfo {
		return v1.UserInfo{Username: name, Groups: []string{"byoh:hosts", "system:authenticated"}}
	}
	nameDeniedMessage := func(userName, verb, name string) string {
		return fmt.Sprintf("%s cannot %s ByoHost default/%s: a member of byoh:hosts can update the status of only the ByoHost of the namespace and the name in its username byoh:host:<namespace>:<name>", userName, verb, name)
	}
	registrationIDDeniedMessage := func(userName, verb, name string) string {
		return fmt.Sprintf("%s cannot %s ByoHost default/%s: a member of byoh:hosts can update the status of only the ByoHost of the namespace, name, and registration ID in its username byoh:host:<namespace>:<name>:<registrationID>", userName, verb, name)
	}
	notHosts := []TableEntry{
		Entry("an administrator", v1.UserInfo{Username: "kubernetes-admin", Groups: []string{"kubeadm:cluster-admins", "system:authenticated"}}),
		Entry("the manager", v1.UserInfo{Username: "system:serviceaccount:byoh-system:byoh-controller-manager", Groups: []string{"system:serviceaccounts", "system:serviceaccounts:byoh-system", "system:authenticated"}}),
		Entry("a user with the username of an agent", v1.UserInfo{Username: "byoh:host:default:host2"}),
		Entry("a username of two parts", v1.UserInfo{Username: "system:admin"}),
	}

	Context("HostUsernameWithRegistrationID", func() {
		It("Should return the legacy username when registrationID is empty", func() {
			Expect(HostUsernameWithRegistrationID("default", "host1", "")).To(Equal("byoh:host:default:host1"))
		})

		It("Should append the registrationID when non-empty", func() {
			Expect(HostUsernameWithRegistrationID("default", "host1", "abcd1234")).To(Equal("byoh:host:default:host1:abcd1234"))
		})
	})

	Context("When ByoHost gets a request to update the status of it", func() {
		It("Should allow the request from the agent of the host", func() {
			resp := v.Handle(context.TODO(), newRequest(admissionv1.Update, "status", newByoHost("host1"), agent("byoh:host:default:host1")))
			Expect(resp.AdmissionResponse.Allowed).To(BeTrue())
		})

		It("Should reject a registration-ID-suffixed username when spec.registrationID is empty", func() {
			resp := v.Handle(context.TODO(), newRequest(admissionv1.Update, "status", newByoHost("host1"), agent("byoh:host:default:host1:abcd1234")))
			Expect(resp.AdmissionResponse.Allowed).To(BeFalse())
			Expect(resp.AdmissionResponse.Result.Message).To(Equal(nameDeniedMessage("byoh:host:default:host1:abcd1234", updateStatusVerb, "host1")))
		})

		Context("when spec.registrationID is set", func() {
			newRegisteredByoHost := func(name, registrationID string) *ByoHost {
				byoHost := newByoHost(name)
				byoHost.Spec.RegistrationID = registrationID
				return byoHost
			}

			It("Should allow the request from the agent with the matching registration ID", func() {
				resp := v.Handle(context.TODO(), newRequest(admissionv1.Update, "status", newRegisteredByoHost("host1", "abcd1234"), agent("byoh:host:default:host1:abcd1234")))
				Expect(resp.AdmissionResponse.Allowed).To(BeTrue())
			})

			DescribeTable("Should reject the request from an agent with a legacy or mismatched identity",
				func(userName, name string) {
					resp := v.Handle(context.TODO(), newRequest(admissionv1.Update, "status", newRegisteredByoHost(name, "abcd1234"), agent(userName)))
					Expect(resp.AdmissionResponse.Allowed).To(BeFalse())
					Expect(resp.AdmissionResponse.Result.Message).To(Equal(registrationIDDeniedMessage(userName, updateStatusVerb, name)))
				},
				Entry("legacy username without registration ID", "byoh:host:default:host1", "host1"),
				Entry("different registration ID", "byoh:host:default:host1:efgh5678", "host1"),
				Entry("registration ID prefix", "byoh:host:default:host1:abcd123", "host1"),
				Entry("registration ID with extra suffix", "byoh:host:default:host1:abcd12345", "host1"),
				Entry("another host with same registration ID", "byoh:host:default:host2:abcd1234", "host1"),
				Entry("another namespace with same registration ID", "byoh:host:other:host1:abcd1234", "host1"),
			)
		})

		DescribeTable("Should reject the request from an agent of another host",
			func(userName, name string) {
				resp := v.Handle(context.TODO(), newRequest(admissionv1.Update, "status", newByoHost(name), agent(userName)))
				Expect(resp.AdmissionResponse.Allowed).To(BeFalse())
				Expect(resp.AdmissionResponse.Result.Message).To(Equal(nameDeniedMessage(userName, updateStatusVerb, name)))
			},
			Entry("another host", "byoh:host:default:host2", "host1"),
			Entry("a host whose name contains the name of the agent's host", "byoh:host:default:host1", "host10"),
			Entry("a host whose name is contained in the name of the agent's host", "byoh:host:default:host10", "host1"),
			Entry("the host of the same name in another namespace", "byoh:host:other:host1", "host1"),
			Entry("a namespace whose name contains the namespace of the agent's host", "byoh:host:default2:host1", "host1"),
		)

		DescribeTable("Should reject the request from a member of byoh:hosts without the username of an agent",
			func(userName string) {
				var resp admission.Response
				Expect(func() {
					resp = v.Handle(context.TODO(), newRequest(admissionv1.Update, "status", newByoHost("host1"), agent(userName)))
				}).NotTo(Panic())
				Expect(resp.AdmissionResponse.Allowed).To(BeFalse())
				Expect(resp.AdmissionResponse.Result.Message).To(Equal(nameDeniedMessage(userName, updateStatusVerb, "host1")))
			},
			Entry("a username without colons", "test-user"),
			Entry("a username of two parts", "byoh:host"),
			Entry("the prefix only", "byoh:host:"),
			Entry("a username without a namespace", "byoh:host:host1"),
			Entry("a username with the namespace only", "byoh:host:default:"),
			Entry("a username with another prefix", "system:node:host1"),
		)

		DescribeTable("Should leave the request from a user that is not a member of byoh:hosts to RBAC",
			func(user v1.UserInfo) {
				var resp admission.Response
				Expect(func() {
					resp = v.Handle(context.TODO(), newRequest(admissionv1.Update, "status", newByoHost("host1"), user))
				}).NotTo(Panic())
				Expect(resp.AdmissionResponse.Allowed).To(BeTrue())
			},
			notHosts,
		)
	})

	Context("When ByoHost gets a request to create it", func() {
		DescribeTable("Should reject the request from any member of byoh:hosts",
			func(userName string) {
				resp := v.Handle(context.TODO(), newRequest(admissionv1.Create, "", newByoHost("host1"), agent(userName)))
				Expect(resp.AdmissionResponse.Allowed).To(BeFalse())
				Expect(resp.AdmissionResponse.Result.Message).To(Equal(fmt.Sprintf("%s cannot create ByoHost default/host1: a member of byoh:hosts cannot create ByoHosts", userName)))
			},
			Entry("the agent of the host itself", "byoh:host:default:host1"),
			Entry("an agent of another host", "byoh:host:default:host2"),
			Entry("a member without an agent username", "test-user"),
		)

		DescribeTable("Should leave the request from a user that is not a member of byoh:hosts to RBAC",
			func(user v1.UserInfo) {
				resp := v.Handle(context.TODO(), newRequest(admissionv1.Create, "", newByoHost("host1"), user))
				Expect(resp.AdmissionResponse.Allowed).To(BeTrue())
			},
			notHosts,
		)
	})

	Context("When ByoHost gets a request to update it other than its status", func() {
		It("Should reject the request from the agent of the host", func() {
			resp := v.Handle(context.TODO(), newRequest(admissionv1.Update, "", newByoHost("host1"), agent("byoh:host:default:host1")))
			Expect(resp.AdmissionResponse.Allowed).To(BeFalse())
			Expect(resp.AdmissionResponse.Result.Message).To(Equal("byoh:host:default:host1 cannot update ByoHost default/host1: a member of byoh:hosts can update only the status of a ByoHost"))
		})

		It("Should reject the request from an agent with a registration ID trying to modify spec.registrationID", func() {
			oldByoHost := newByoHost("host1")
			oldByoHost.Spec.RegistrationID = "abcd1234"
			updatedByoHost := oldByoHost.DeepCopy()
			updatedByoHost.Spec.RegistrationID = "efgh5678"
			resp := v.Handle(context.TODO(), newUpdateRequest("", oldByoHost, updatedByoHost, agent("byoh:host:default:host1:abcd1234")))
			Expect(resp.AdmissionResponse.Allowed).To(BeFalse())
			Expect(resp.AdmissionResponse.Result.Message).To(Equal("byoh:host:default:host1:abcd1234 cannot update ByoHost default/host1: a member of byoh:hosts can update only the status of a ByoHost"))
		})

		DescribeTable("Should leave the request from a user that is not a member of byoh:hosts to RBAC",
			func(user v1.UserInfo) {
				resp := v.Handle(context.TODO(), newRequest(admissionv1.Update, "", newByoHost("host1"), user))
				Expect(resp.AdmissionResponse.Allowed).To(BeTrue())
			},
			notHosts,
		)

		It("Should allow a non-host user to set spec.registrationID on an unmigrated ByoHost", func() {
			oldByoHost := newByoHost("host1")
			updatedByoHost := oldByoHost.DeepCopy()
			updatedByoHost.Spec.RegistrationID = "abcd1234"
			admin := v1.UserInfo{Username: "kubernetes-admin", Groups: []string{"kubeadm:cluster-admins", "system:authenticated"}}
			resp := v.Handle(context.TODO(), newUpdateRequest("", oldByoHost, updatedByoHost, admin))
			Expect(resp.AdmissionResponse.Allowed).To(BeTrue())
		})

		It("Should allow a non-host user to rotate spec.registrationID to another non-empty value", func() {
			oldByoHost := newByoHost("host1")
			oldByoHost.Spec.RegistrationID = "abcd1234"
			updatedByoHost := oldByoHost.DeepCopy()
			updatedByoHost.Spec.RegistrationID = "efgh5678"
			admin := v1.UserInfo{Username: "kubernetes-admin", Groups: []string{"kubeadm:cluster-admins", "system:authenticated"}}
			resp := v.Handle(context.TODO(), newUpdateRequest("", oldByoHost, updatedByoHost, admin))
			Expect(resp.AdmissionResponse.Allowed).To(BeTrue())
		})

		It("Should reject clearing spec.registrationID once set", func() {
			oldByoHost := newByoHost("host1")
			oldByoHost.Spec.RegistrationID = "abcd1234"
			updatedByoHost := oldByoHost.DeepCopy()
			updatedByoHost.Spec.RegistrationID = ""
			admin := v1.UserInfo{Username: "kubernetes-admin", Groups: []string{"kubeadm:cluster-admins", "system:authenticated"}}
			resp := v.Handle(context.TODO(), newUpdateRequest("", oldByoHost, updatedByoHost, admin))
			Expect(resp.AdmissionResponse.Allowed).To(BeFalse())
			Expect(resp.AdmissionResponse.Result.Message).To(Equal("cannot clear spec.registrationID of ByoHost default/host1 once set"))
		})
	})

	Context("When ByoHost gets a request to delete it", func() {
		It("Should reject the request from the agent of the host", func() {
			resp := v.Handle(context.TODO(), newRequest(admissionv1.Delete, "", newByoHost("host1"), agent("byoh:host:default:host1")))
			Expect(resp.AdmissionResponse.Allowed).To(BeFalse())
			Expect(resp.AdmissionResponse.Result.Message).To(Equal("byoh:host:default:host1 cannot delete ByoHost default/host1: a member of byoh:hosts cannot delete ByoHosts"))
		})

		DescribeTable("Should leave the request from a user that is not a member of byoh:hosts to RBAC",
			func(user v1.UserInfo) {
				resp := v.Handle(context.TODO(), newRequest(admissionv1.Delete, "", newByoHost("host1"), user))
				Expect(resp.AdmissionResponse.Allowed).To(BeTrue())
			},
			notHosts,
		)

		It("Should reject the request from any user when the ByoHost is attached to a ByoMachine", func() {
			byoHost := newByoHost("host1")
			byoHost.Spec.ByoMachineRef = &ByoMachineReference{
				Name: "byomachine1",
				UID:  "uid-of-byomachine1",
			}
			resp := v.Handle(context.TODO(), newRequest(admissionv1.Delete, "", byoHost, v1.UserInfo{Username: "kubernetes-admin", Groups: []string{"kubeadm:cluster-admins", "system:authenticated"}}))
			Expect(resp.AdmissionResponse.Allowed).To(BeFalse())
			Expect(resp.AdmissionResponse.Result.Message).To(Equal("cannot delete ByoHost host1 while it is attached to ByoMachine byomachine1 (spec.byoMachineRef)"))
		})
	})
})
