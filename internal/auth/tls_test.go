package auth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// testCA is a throwaway certificate authority for the tests below.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t *testing.T, name string) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &testCA{
		cert: cert,
		key:  key,
		pem:  pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
	}
}

// issue returns PEM cert and key for a leaf signed by the CA.
func (ca *testCA) issue(t *testing.T, cn string, serverAuth bool) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	usage := x509.ExtKeyUsageClientAuth
	if serverAuth {
		usage = x509.ExtKeyUsageServerAuth
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
	}
	if serverAuth {
		tmpl.DNSNames = []string{"localhost"}
		tmpl.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

func writeFile(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// serverFiles writes a server key pair plus a client CA and returns TLSFiles.
func serverFiles(t *testing.T, serverCA, clientCA *testCA) (TLSFiles, string) {
	t.Helper()
	dir := t.TempDir()
	certPEM, keyPEM := serverCA.issue(t, "atlas-ipam", true)
	return TLSFiles{
		CertFile:     writeFile(t, dir, "tls.crt", certPEM),
		KeyFile:      writeFile(t, dir, "tls.key", keyPEM),
		ClientCAFile: writeFile(t, dir, "client-ca.crt", clientCA.pem),
	}, dir
}

func TestMTLSAuthenticateRejectsWhatTheHandshakeCannotVouchFor(t *testing.T) {
	plain := httptest.NewRequest(http.MethodGet, "/", nil)

	noPeer := httptest.NewRequest(http.MethodGet, "/", nil)
	noPeer.TLS = &tls.ConnectionState{}

	emptyCN := httptest.NewRequest(http.MethodGet, "/", nil)
	emptyCN.TLS = &tls.ConnectionState{
		PeerCertificates: []*x509.Certificate{{Subject: pkix.Name{CommonName: "  "}}},
	}

	for _, tc := range []struct {
		name string
		r    *http.Request
	}{
		{"plaintext request", plain},
		{"TLS but no client certificate", noPeer},
		{"client certificate with an empty CN", emptyCN},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := MTLS{}.Authenticate(tc.r)
			if !errors.Is(err, ErrUnauthenticated) || got != "" {
				t.Fatalf("want ErrUnauthenticated and no identity, got %q %v", got, err)
			}
		})
	}
}

func TestMTLSAuthenticateReturnsTheCommonName(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.TLS = &tls.ConnectionState{
		PeerCertificates: []*x509.Certificate{{Subject: pkix.Name{CommonName: " plexus-hub "}}},
	}
	got, err := MTLS{}.Authenticate(r)
	if err != nil || got != "plexus-hub" {
		t.Fatalf("got %q %v, want plexus-hub", got, err)
	}
}

func TestNewMTLSServerTLSConfigRequiresEveryFile(t *testing.T) {
	ca := newTestCA(t, "ca")
	files, _ := serverFiles(t, ca, ca)

	for _, tc := range []struct {
		name  string
		files TLSFiles
	}{
		{"no certificate", TLSFiles{KeyFile: files.KeyFile, ClientCAFile: files.ClientCAFile}},
		{"no key", TLSFiles{CertFile: files.CertFile, ClientCAFile: files.ClientCAFile}},
		// The one that matters: without a client CA the handshake would
		// verify nothing and MTLS would trust any CN presented to it.
		{"no client CA", TLSFiles{CertFile: files.CertFile, KeyFile: files.KeyFile}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if cfg, err := NewMTLSServerTLSConfig(tc.files); err == nil || cfg != nil {
				t.Fatalf("want an error, got %v %v", cfg, err)
			}
		})
	}
}

func TestNewMTLSServerTLSConfigRejectsAnUnusableClientCA(t *testing.T) {
	ca := newTestCA(t, "ca")
	files, dir := serverFiles(t, ca, ca)
	files.ClientCAFile = writeFile(t, dir, "junk.crt", []byte("not a certificate"))
	if _, err := NewMTLSServerTLSConfig(files); err == nil {
		t.Fatal("a CA bundle with no PEM certificate must be rejected")
	}
}

// startMTLSServer runs an HTTPS server that echoes the authenticated identity
// and returns its base URL.
//
// Deliberately not httptest.StartTLS: that injects its own certificate into
// Config.Certificates, and crypto/tls only consults GetCertificate when
// Certificates is empty or the client sent SNI -- which a client dialling an
// IP address does not. The server under test would then serve httptest's
// certificate instead of the one being exercised.
func startMTLSServer(t *testing.T, files TLSFiles) string {
	t.Helper()
	cfg, err := NewMTLSServerTLSConfig(files)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id, err := MTLS{}.Authenticate(r)
			if err != nil {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = io.WriteString(w, id)
		}),
		TLSConfig:         cfg,
		ReadHeaderTimeout: 5 * time.Second,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	go func() { _ = srv.Serve(tls.NewListener(ln, cfg)) }()
	t.Cleanup(func() { _ = srv.Close() })
	return "https://" + ln.Addr().String()
}

func clientFor(serverCA *testCA, certPEM, keyPEM []byte) (*http.Client, error) {
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(serverCA.pem)
	cfg := &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	if certPEM != nil {
		cert, err := tls.X509KeyPair(certPEM, keyPEM)
		if err != nil {
			return nil, err
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	return &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}}, nil
}

// TestMTLSHandshakeEnforcesTheClientCA is the test that actually proves the
// identity cannot be forged: a certificate claiming "plexus-hub" signed by a
// CA the server does not trust must not get in, however well-formed it is.
func TestMTLSHandshakeEnforcesTheClientCA(t *testing.T) {
	serverCA := newTestCA(t, "server-ca")
	clientCA := newTestCA(t, "client-ca")
	attackerCA := newTestCA(t, "attacker-ca")

	files, _ := serverFiles(t, serverCA, clientCA)
	baseURL := startMTLSServer(t, files)

	t.Run("a certificate from the trusted CA is admitted under its CN", func(t *testing.T) {
		certPEM, keyPEM := clientCA.issue(t, "plexus-hub", false)
		c, err := clientFor(serverCA, certPEM, keyPEM)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := c.Get(baseURL)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK || string(body) != "plexus-hub" {
			t.Fatalf("got %d %q, want 200 plexus-hub", resp.StatusCode, body)
		}
	})

	t.Run("the same CN signed by an untrusted CA is refused at the handshake", func(t *testing.T) {
		certPEM, keyPEM := attackerCA.issue(t, "plexus-hub", false)
		c, err := clientFor(serverCA, certPEM, keyPEM)
		if err != nil {
			t.Fatal(err)
		}
		if resp, err := c.Get(baseURL); err == nil {
			_ = resp.Body.Close()
			t.Fatal("a certificate from an untrusted CA must not complete the handshake")
		}
	})

	t.Run("no client certificate at all is refused", func(t *testing.T) {
		c, err := clientFor(serverCA, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if resp, err := c.Get(baseURL); err == nil {
			_ = resp.Body.Close()
			t.Fatal("a client with no certificate must not complete the handshake")
		}
	})
}

// TestServerCertificateRotation covers the reason the certificate is served
// through a callback: an issuer rewriting the files must take effect without a
// restart, because restarting cluster-manager's counterpart is not free.
func TestServerCertificateRotation(t *testing.T) {
	serverCA := newTestCA(t, "server-ca")
	clientCA := newTestCA(t, "client-ca")
	files, _ := serverFiles(t, serverCA, clientCA)

	reloader, err := newCertReloader(files.CertFile, files.KeyFile)
	if err != nil {
		t.Fatal(err)
	}
	before, err := reloader.get(nil)
	if err != nil {
		t.Fatal(err)
	}

	// Rewrite with a fresh key pair, as an issuer would.
	newCert, newKey := serverCA.issue(t, "atlas-ipam", true)
	// ModTime has limited resolution on some filesystems; make the change
	// unambiguous rather than relying on the clock ticking between writes.
	past := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(files.CertFile, past, past); err != nil {
		t.Fatal(err)
	}
	if err := reloader.reload(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(files.CertFile, newCert, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(files.KeyFile, newKey, 0o600); err != nil {
		t.Fatal(err)
	}

	after, err := reloader.get(nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(after.Certificate[0]) == string(before.Certificate[0]) {
		t.Fatal("the rotated certificate was not picked up")
	}
}

// TestRotationKeepsServingWhenTheNewFilesAreUnreadable covers the half-written
// file an issuer produces when it writes cert and key non-atomically: the
// server must keep using the certificate it already has rather than fail
// handshakes.
func TestRotationKeepsServingWhenTheNewFilesAreUnreadable(t *testing.T) {
	serverCA := newTestCA(t, "server-ca")
	clientCA := newTestCA(t, "client-ca")
	files, _ := serverFiles(t, serverCA, clientCA)

	reloader, err := newCertReloader(files.CertFile, files.KeyFile)
	if err != nil {
		t.Fatal(err)
	}
	before, err := reloader.get(nil)
	if err != nil {
		t.Fatal(err)
	}

	past := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(files.CertFile, past, past); err != nil {
		t.Fatal(err)
	}
	if err := reloader.reload(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(files.CertFile, []byte("-----BEGIN CERTIFICATE-----\ntruncated"), 0o600); err != nil {
		t.Fatal(err)
	}

	after, err := reloader.get(nil)
	if err != nil {
		t.Fatalf("a broken rotation must not surface as an error: %v", err)
	}
	if after == nil || string(after.Certificate[0]) != string(before.Certificate[0]) {
		t.Fatal("the previous certificate must keep being served")
	}
}
