// Package tlsutil builds explicit, hardening-first TLS client configurations.
// No system roots and no insecure/skip-verify modes are ever used.
package tlsutil

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
)

// ClientConfig loads a private CA and client certificate/key and returns a
// TLS config limited to TLS 1.2+ with ephemeral ECDHE and AEAD suites only.
func ClientConfig(caFile, certFile, keyFile, serverName string) (*tls.Config, error) {
	if serverName == "" {
		return nil, fmt.Errorf("tls: server name is required")
	}
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("read CA file: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("CA file %s contains no PEM certificates", caFile)
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("load client certificate: %w", err)
	}
	return &tls.Config{
		MinVersion:         tls.VersionTLS12,
		MaxVersion:         tls.VersionTLS13,
		RootCAs:            roots,
		Certificates:       []tls.Certificate{cert},
		ServerName:         serverName,
		NextProtos:         []string{"h2"},
		Renegotiation:      tls.RenegotiateNever,
		ClientAuth:         tls.NoClientCert,
		InsecureSkipVerify: false, // explicit: never rely on defaults
		CipherSuites: []uint16{
			// TLS 1.2: ECDHE + AEAD only. TLS 1.3 suites are fixed by Go.
			tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
			tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
		},
	}, nil
}
