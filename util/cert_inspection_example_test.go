package util

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"testing"
	"time"
)

var (
	errExampleLeafNotYetValid = errors.New("development leaf is not yet valid")
	errExampleLeafExpired     = errors.New("development leaf is expired")
)

// inspectDevelopmentLeafExample is example-only code. It inspects an existing
// public leaf; it does not check trust, private-key pairing, or what a server
// is serving. expectedName is the actual DNS name or IP, not a URL.
func inspectDevelopmentLeafExample(publicPEM []byte, expectedName string, now time.Time) (time.Time, error) {
	const maxDevelopmentLeafBytes = 64 << 10
	if len(publicPEM) > maxDevelopmentLeafBytes {
		return time.Time{}, errors.New("public leaf PEM exceeds the example limit")
	}
	publicPEM = bytes.TrimSpace(publicPEM)
	if !bytes.HasPrefix(publicPEM, []byte("-----BEGIN CERTIFICATE-----")) {
		return time.Time{}, errors.New("expected a single PEM certificate")
	}
	block, rest := pem.Decode(publicPEM)
	if block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 {
		return time.Time{}, errors.New("expected a single PEM certificate")
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return time.Time{}, err
	}
	if now.Before(leaf.NotBefore) {
		return time.Time{}, errExampleLeafNotYetValid
	}
	if !now.Before(leaf.NotAfter) {
		return time.Time{}, errExampleLeafExpired
	}
	if err := leaf.VerifyHostname(expectedName); err != nil {
		return time.Time{}, err
	}
	return leaf.NotAfter.UTC(), nil
}

func Example_developmentLeaf() {
	// In an application, publicPEM would contain the existing development
	// certificate. Only this example generates a synthetic in-memory fixture.
	issuedAt := time.Date(2030, time.July, 1, 12, 0, 0, 0, time.UTC)
	publicPEM, err := syntheticDevelopmentLeafExample(issuedAt)
	if err != nil {
		panic(err)
	}
	until, err := inspectDevelopmentLeafExample(publicPEM, "localhost", issuedAt)
	if err != nil {
		panic(err)
	}
	fmt.Println(until.Format(time.RFC3339))

	// Output:
	// 2031-07-01T12:00:00Z
}

func TestInspectDevelopmentLeafExample(t *testing.T) {
	issuedAt := time.Date(2030, time.July, 1, 12, 0, 0, 0, time.UTC)
	publicPEM, err := syntheticDevelopmentLeafExample(issuedAt)
	if err != nil {
		t.Fatal(err)
	}
	notBefore, notAfter := issuedAt.Add(-time.Minute), issuedAt.AddDate(1, 0, 0)
	for _, tc := range []struct {
		label, host  string
		now          time.Time
		want         error
		wantMismatch bool
	}{
		{label: "DNS starts inclusively", host: "localhost", now: notBefore},
		{label: "IPv4", host: "127.0.0.1", now: issuedAt},
		{label: "IPv6 just before expiry", host: "::1", now: notAfter.Add(-time.Second)},
		{label: "not yet valid", host: "localhost", now: notBefore.Add(-time.Second), want: errExampleLeafNotYetValid},
		{label: "expires at NotAfter", host: "localhost", now: notAfter, want: errExampleLeafExpired},
		{label: "different synthetic SAN", host: "other.example.test", now: issuedAt, wantMismatch: true},
	} {
		t.Run(tc.label, func(t *testing.T) {
			expiry, err := inspectDevelopmentLeafExample(publicPEM, tc.host, tc.now)
			if tc.wantMismatch {
				var hostnameErr x509.HostnameError
				if !errors.As(err, &hostnameErr) || !expiry.IsZero() {
					t.Fatalf("SAN mismatch result = %v, %v", expiry, err)
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("inspection error = %v; want %v", err, tc.want)
			}
			if tc.want == nil && !expiry.Equal(notAfter) {
				t.Fatalf("expiration = %v; want %v", expiry, notAfter)
			}
			if tc.want != nil && !expiry.IsZero() {
				t.Fatalf("rejected leaf should not report success expiry %v", expiry)
			}
		})
	}
}

// syntheticDevelopmentLeafExample returns only public material. The temporary
// signing key stays in memory, only to generate this synthetic fixture.
func syntheticDevelopmentLeafExample(now time.Time) ([]byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    now.Add(-time.Minute),
		NotAfter:     now.AddDate(1, 0, 0),
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
}
