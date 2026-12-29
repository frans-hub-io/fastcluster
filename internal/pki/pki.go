// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

// Package pki issues the certificates of a virtual control plane.
package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"slices"
	"time"
)

const (
	caValidity = 10 * 365 * 24 * time.Hour
	clockSkew  = 5 * time.Minute
)

// KeyPair is a PEM encoded certificate and private key.
type KeyPair struct {
	Cert, Key []byte
}

// Request describes a leaf certificate.
type Request struct {
	CommonName   string
	Organization []string
	DNSNames     []string
	IPs          []net.IP
	Validity     time.Duration
	// Server selects server authentication; otherwise the certificate is for clients.
	Server bool
}

// NewKey returns a PEM encoded P-256 private key and its public key.
func NewKey() (private, public []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	private, err = encodeKey(key)
	if err != nil {
		return nil, nil, err
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return nil, nil, err
	}
	return private, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), nil
}

// NewCA returns a self-signed CA.
func NewCA(commonName string, now time.Time) (KeyPair, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return KeyPair{}, err
	}
	serial, err := newSerial()
	if err != nil {
		return KeyPair{}, err
	}
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             now.Add(-clockSkew),
		NotAfter:              now.Add(caValidity),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return KeyPair{}, err
	}
	return encodePair(der, key)
}

// Issue signs a leaf certificate.
func (ca KeyPair) Issue(req Request, now time.Time) (KeyPair, error) {
	caCert, err := ParseCert(ca.Cert)
	if err != nil {
		return KeyPair{}, fmt.Errorf("CA certificate: %w", err)
	}
	block, _ := pem.Decode(ca.Key)
	if block == nil {
		return KeyPair{}, errors.New("CA key: no PEM block")
	}
	caKey, err := x509.ParseECPrivateKey(block.Bytes)
	if err != nil {
		return KeyPair{}, fmt.Errorf("CA key: %w", err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return KeyPair{}, err
	}
	serial, err := newSerial()
	if err != nil {
		return KeyPair{}, err
	}
	usage := x509.ExtKeyUsageClientAuth
	if req.Server {
		usage = x509.ExtKeyUsageServerAuth
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: req.CommonName, Organization: req.Organization},
		NotBefore:    now.Add(-clockSkew),
		NotAfter:     now.Add(req.Validity),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
		DNSNames:     req.DNSNames,
		IPAddresses:  req.IPs,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, caCert, &key.PublicKey, caKey)
	if err != nil {
		return KeyPair{}, err
	}
	return encodePair(der, key)
}

// Valid reports whether pair was issued by ca for req and has more than a third of its lifetime left.
func (ca KeyPair) Valid(pair KeyPair, req Request, now time.Time) bool {
	caCert, err := ParseCert(ca.Cert)
	if err != nil {
		return false
	}
	cert, err := ParseCert(pair.Cert)
	if err != nil || len(pair.Key) == 0 || cert.CheckSignatureFrom(caCert) != nil {
		return false
	}
	if cert.Subject.CommonName != req.CommonName || !slices.Equal(cert.Subject.Organization, req.Organization) ||
		!slices.Equal(cert.DNSNames, req.DNSNames) ||
		!slices.EqualFunc(cert.IPAddresses, req.IPs, func(a, b net.IP) bool { return a.Equal(b) }) {
		return false
	}
	return now.Before(RenewAt(cert))
}

// RenewAt is two thirds into the certificate's lifetime.
func RenewAt(cert *x509.Certificate) time.Time {
	return cert.NotAfter.Add(-cert.NotAfter.Sub(cert.NotBefore) / 3)
}

// ParseCert decodes the first certificate in a PEM document.
func ParseCert(data []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("no PEM certificate")
	}
	return x509.ParseCertificate(block.Bytes)
}

func newSerial() (*big.Int, error) {
	return rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
}

func encodeKey(key *ecdsa.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), nil
}

func encodePair(certDER []byte, key *ecdsa.PrivateKey) (KeyPair, error) {
	keyPEM, err := encodeKey(key)
	if err != nil {
		return KeyPair{}, err
	}
	return KeyPair{Cert: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER}), Key: keyPEM}, nil
}
