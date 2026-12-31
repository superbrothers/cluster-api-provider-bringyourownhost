// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package registration

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/go-logr/logr"
	infrastructurev1beta1 "github.com/superbrothers/cluster-api-provider-bringyourownhost/apis/infrastructure/v1beta1"
	"k8s.io/apimachinery/pkg/types"
	restclient "k8s.io/client-go/rest"
	"k8s.io/client-go/util/certificate"
	v1beta1patch "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/patch"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	defaultCertStatusRetryInterval = 5 * time.Second
	defaultCertStatusMaxRetries    = 12
	defaultCertStatusMaxBackoff    = time.Minute
	certStatusBackoffFactor        = 2
	certificatePEMBlockType        = "CERTIFICATE"
)

// CertificateInfo holds observability metadata extracted from the host's
// current client certificate.
type CertificateInfo struct {
	RegistrationID string
	NotAfter       time.Time
}

// CertificateInfoFromTLS extracts the registration ID and NotAfter timestamp
// from a host client certificate.
func CertificateInfoFromTLS(tlsCert *tls.Certificate, namespace, hostName string) (*CertificateInfo, error) {
	if tlsCert == nil {
		return nil, fmt.Errorf("certificate is nil")
	}
	leaf := tlsCert.Leaf
	if leaf == nil {
		if len(tlsCert.Certificate) == 0 {
			return nil, fmt.Errorf("certificate has no leaf")
		}
		var err error
		leaf, err = x509.ParseCertificate(tlsCert.Certificate[0])
		if err != nil {
			return nil, fmt.Errorf("failed to parse leaf certificate: %w", err)
		}
	}
	return certificateInfoFromX509(leaf, namespace, hostName)
}

// CertificateInfoFromRESTConfig extracts the registration ID and NotAfter
// timestamp from the client certificate configured in restConfig, if present.
func CertificateInfoFromRESTConfig(config *restclient.Config, namespace, hostName string) (*CertificateInfo, error) {
	if config == nil {
		return nil, fmt.Errorf("rest config is nil")
	}
	certData := config.CertData
	if len(certData) == 0 {
		if config.CertFile == "" {
			return nil, fmt.Errorf("rest config has no client certificate")
		}
		var err error
		certData, err = os.ReadFile(config.CertFile)
		if err != nil {
			return nil, fmt.Errorf("failed to read client certificate file: %w", err)
		}
	}
	var block *pem.Block
	rest := certData
	for {
		block, rest = pem.Decode(rest)
		if block == nil {
			return nil, fmt.Errorf("no CERTIFICATE PEM block found")
		}
		if block.Type == certificatePEMBlockType {
			break
		}
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("failed to parse client certificate: %w", err)
	}
	return certificateInfoFromX509(leaf, namespace, hostName)
}

func certificateInfoFromX509(leaf *x509.Certificate, namespace, hostName string) (*CertificateInfo, error) {
	regID, err := ParseHostCertificateCommonName(leaf.Subject.CommonName, namespace, hostName)
	if err != nil {
		return nil, err
	}
	return &CertificateInfo{
		RegistrationID: regID,
		NotAfter:       leaf.NotAfter.UTC(),
	}, nil
}

// UpdateAgentCertificateInfo updates ByoHost.status.agentInfo with the current
// agent version and client certificate metadata.
func UpdateAgentCertificateInfo(ctx context.Context, k8sClient client.Client, namespace, hostName string, certInfo *CertificateInfo) error {
	byoHost := &infrastructurev1beta1.ByoHost{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: hostName, Namespace: namespace}, byoHost); err != nil {
		return err
	}
	helper, err := v1beta1patch.NewHelper(byoHost, k8sClient)
	if err != nil {
		return err
	}
	byoHost.Status.AgentInfo = buildAgentInfo(certInfo)
	return helper.Patch(ctx, byoHost)
}

// NotifyingCertificateStore wraps a certificate.Store and invokes OnUpdate
// whenever Update successfully persists a new certificate.
type NotifyingCertificateStore struct {
	Store    certificate.Store
	OnUpdate func(*tls.Certificate)
}

// Current returns the currently selected certificate from the underlying store.
func (s *NotifyingCertificateStore) Current() (*tls.Certificate, error) {
	return s.Store.Current()
}

// Update stores the new certificate and key in the underlying store and
// notifies OnUpdate on success.
func (s *NotifyingCertificateStore) Update(cert, key []byte) (*tls.Certificate, error) {
	updated, err := s.Store.Update(cert, key)
	if err != nil {
		return nil, err
	}
	if s.OnUpdate != nil {
		s.OnUpdate(updated)
	}
	return updated, nil
}

// CertificateStatusReporter asynchronously updates ByoHost.status.agentInfo
// whenever a renewed client certificate is stored, without restarting the
// agent.
type CertificateStatusReporter struct {
	Namespace     string
	HostName      string
	ClientFunc    func() (client.Client, func(), error)
	Logger        logr.Logger
	RetryInterval time.Duration
	MaxRetries    int

	mu     sync.Mutex
	latest *tls.Certificate
	notify chan struct{}
}

// NewCertificateStatusReporter returns a CertificateStatusReporter for the
// given ByoHost.
func NewCertificateStatusReporter(namespace, hostName string, clientFunc func() (client.Client, func(), error), logger logr.Logger) *CertificateStatusReporter {
	return &CertificateStatusReporter{
		Namespace:  namespace,
		HostName:   hostName,
		ClientFunc: clientFunc,
		Logger:     logger,
		notify:     make(chan struct{}, 1),
	}
}

// Start runs the background worker that applies certificate status updates
// until ctx is canceled.
func (r *CertificateStatusReporter) Start(ctx context.Context) {
	go r.run(ctx)
}

// Notify schedules an asynchronous ByoHost.status.agentInfo update for cert.
// If multiple updates arrive while a previous update is in progress, only the
// latest certificate is reported.
func (r *CertificateStatusReporter) Notify(cert *tls.Certificate) {
	r.mu.Lock()
	r.latest = cert
	r.mu.Unlock()
	select {
	case r.notify <- struct{}{}:
	default:
	}
}

func (r *CertificateStatusReporter) takeLatest() *tls.Certificate {
	r.mu.Lock()
	defer r.mu.Unlock()
	cert := r.latest
	r.latest = nil
	return cert
}

func (r *CertificateStatusReporter) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.notify:
			cert := r.takeLatest()
			if cert == nil {
				continue
			}
			certInfo, err := CertificateInfoFromTLS(cert, r.Namespace, r.HostName)
			if err != nil {
				r.Logger.Error(err, "failed to extract certificate info after renewal")
				continue
			}
			r.reportWithRetry(ctx, certInfo)
		}
	}
}

func (r *CertificateStatusReporter) reportWithRetry(ctx context.Context, certInfo *CertificateInfo) {
	retryInterval := r.RetryInterval
	if retryInterval <= 0 {
		retryInterval = defaultCertStatusRetryInterval
	}
	maxRetries := r.MaxRetries
	if maxRetries <= 0 {
		maxRetries = defaultCertStatusMaxRetries
	}

	backoff := retryInterval
	for attempt := 1; attempt <= maxRetries; attempt++ {
		err := r.reportOnce(ctx, certInfo)
		if err == nil {
			r.Logger.Info("Updated ByoHost agentInfo after certificate renewal",
				"registrationID", certInfo.RegistrationID,
				"notAfter", certInfo.NotAfter)
			return
		}
		r.Logger.Error(err, "failed to update ByoHost agentInfo after certificate renewal",
			"attempt", attempt, "maxRetries", maxRetries)
		if attempt == maxRetries {
			return
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-r.notify:
			// A newer certificate arrived; put the signal back and move on to it.
			timer.Stop()
			select {
			case r.notify <- struct{}{}:
			default:
			}
			return
		case <-timer.C:
		}
		backoff *= certStatusBackoffFactor
		if backoff > defaultCertStatusMaxBackoff {
			backoff = defaultCertStatusMaxBackoff
		}
	}
}

func (r *CertificateStatusReporter) reportOnce(ctx context.Context, certInfo *CertificateInfo) error {
	k8sClient, cleanup, err := r.ClientFunc()
	if err != nil {
		return err
	}
	if cleanup != nil {
		defer cleanup()
	}
	return UpdateAgentCertificateInfo(ctx, k8sClient, r.Namespace, r.HostName, certInfo)
}
