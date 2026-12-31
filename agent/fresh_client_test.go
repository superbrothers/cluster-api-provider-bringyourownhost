// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

// nolint: nolintlint,testpackage
package main

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/test/builder"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("Fresh client of the host agent", func() {
	It("should use the renewed certificate while other clients keep using the old one", func() {
		var commonName atomic.Value
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			commonName.Store(r.TLS.PeerCertificates[0].Subject.CommonName)
			w.WriteHeader(http.StatusNotFound)
		}))
		server.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert, MinVersion: tls.VersionTLS12}
		server.StartTLS()
		DeferCleanup(server.Close)

		certFile := filepath.Join(GinkgoT().TempDir(), "byoh-client-current.pem")
		writeCertificate := func(cn string) {
			cert, key, err := builder.ClientCertificate(cn, nil, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
			Expect(err).NotTo(HaveOccurred())
			Expect(os.WriteFile(certFile, append(cert, key...), 0o600)).To(Succeed())
		}
		config := &rest.Config{
			Host:            server.URL,
			TLSClientConfig: rest.TLSClientConfig{Insecure: true, CertFile: certFile, KeyFile: certFile},
		}
		// The server returns no API resources, so only the certificate of the
		// request matters.
		request := func(c client.Client) string {
			_ = c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "test"}, &corev1.ConfigMap{})
			return commonName.Load().(string)
		}

		writeCertificate("old")
		running, err := client.New(config, client.Options{})
		Expect(err).NotTo(HaveOccurred())
		Expect(request(running)).To(Equal("old"))

		writeCertificate("new")
		fresh, closeFresh, err := newFreshClientFunc(config)()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(closeFresh)
		Expect(request(fresh)).To(Equal("new"))
		Expect(config.CertFile).To(Equal(certFile), "the config of the other clients changed")
	})
})
