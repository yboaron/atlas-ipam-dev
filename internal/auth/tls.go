package auth

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"sync"
	"time"
)

// TLSFiles names the PEM files a server needs for mTLS.
type TLSFiles struct {
	// CertFile and KeyFile are the server's own certificate and key.
	CertFile string
	KeyFile  string
	// ClientCAFile is the bundle every client certificate must chain to.
	// Without it the server would accept any certificate a client cared to
	// present, and MTLS.Authenticate would trust its Common Name.
	ClientCAFile string
}

// certReloader holds the current server certificate and reloads it from disk
// when the files change.
//
// Certificates outlive no deployment for long: the ones here are expected to
// come from cert-manager or a comparable issuer, which rewrites the files in
// place well before expiry. Reading the certificate through a callback rather
// than once at startup is what lets that rotation take effect without a
// restart -- and a restart is not free, because cluster-manager holds the only
// record of which addresses are in flight.
type certReloader struct {
	certFile string
	keyFile  string

	mu       sync.RWMutex
	cert     *tls.Certificate
	loadedAt time.Time
	modCert  time.Time
	modKey   time.Time
}

func newCertReloader(certFile, keyFile string) (*certReloader, error) {
	r := &certReloader{certFile: certFile, keyFile: keyFile}
	if err := r.reload(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *certReloader) reload() error {
	cert, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		return fmt.Errorf("load server key pair: %w", err)
	}
	certInfo, err := os.Stat(r.certFile)
	if err != nil {
		return fmt.Errorf("stat %s: %w", r.certFile, err)
	}
	keyInfo, err := os.Stat(r.keyFile)
	if err != nil {
		return fmt.Errorf("stat %s: %w", r.keyFile, err)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.cert = &cert
	r.loadedAt = time.Now()
	r.modCert = certInfo.ModTime()
	r.modKey = keyInfo.ModTime()
	return nil
}

// stale reports whether either file has changed since the last successful load.
func (r *certReloader) stale() bool {
	certInfo, err := os.Stat(r.certFile)
	if err != nil {
		return false
	}
	keyInfo, err := os.Stat(r.keyFile)
	if err != nil {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return !certInfo.ModTime().Equal(r.modCert) || !keyInfo.ModTime().Equal(r.modKey)
}

// get returns the certificate for a handshake, reloading first if the files
// changed.
//
// A failed reload keeps serving the certificate already in memory. The
// alternative -- failing the handshake -- would turn a half-written file, which
// an issuer writing cert and key non-atomically produces routinely, into an
// outage.
func (r *certReloader) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	if r.stale() {
		if err := r.reload(); err != nil {
			r.mu.RLock()
			defer r.mu.RUnlock()
			return r.cert, nil
		}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cert, nil
}

// NewMTLSServerTLSConfig builds a TLS config that requires and verifies a
// client certificate, and that picks up rotated server certificates without a
// restart.
//
// RequireAndVerifyClientCert is the half that matters for identity: MTLS reads
// the Common Name of whatever certificate is presented, so if the handshake did
// not verify it against ClientCAFile, any caller could mint a certificate
// naming any cluster.
func NewMTLSServerTLSConfig(files TLSFiles) (*tls.Config, error) {
	if files.CertFile == "" || files.KeyFile == "" {
		return nil, fmt.Errorf("mTLS requires both a server certificate and key")
	}
	if files.ClientCAFile == "" {
		return nil, fmt.Errorf("mTLS requires a client CA bundle; without it any certificate would be accepted")
	}

	reloader, err := newCertReloader(files.CertFile, files.KeyFile)
	if err != nil {
		return nil, err
	}

	caPEM, err := os.ReadFile(files.ClientCAFile)
	if err != nil {
		return nil, fmt.Errorf("read client CA bundle: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("client CA bundle %s contains no valid PEM certificate", files.ClientCAFile)
	}

	return &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: reloader.get,
		ClientAuth:     tls.RequireAndVerifyClientCert,
		ClientCAs:      pool,
	}, nil
}
