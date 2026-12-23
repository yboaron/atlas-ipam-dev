// Command ipam-server runs the OKEP-6831 external IPAM plugin server.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/yboaron/atlas-ipam-dev/internal/allocator"
	"github.com/yboaron/atlas-ipam-dev/internal/api"
	"github.com/yboaron/atlas-ipam-dev/internal/auth"
	"github.com/yboaron/atlas-ipam-dev/internal/service"
	"github.com/yboaron/atlas-ipam-dev/internal/store"
)

type options struct {
	listen      string
	storeKind   string
	dbPath      string
	allocKind   string
	authMode    string
	authHeader  string
	authStatic  string
	tlsCert     string
	tlsKey      string
	tlsClientCA string
	retryAfter  time.Duration
}

func main() {
	var o options
	flag.StringVar(&o.listen, "listen", ":9500", "listen address")
	flag.StringVar(&o.storeKind, "store", "sqlite", "metadata store: sqlite or memory")
	flag.StringVar(&o.dbPath, "db", "ipam.db", "SQLite database path")
	flag.StringVar(&o.allocKind, "allocator", "goipam", "allocator engine: goipam or simple")
	flag.StringVar(&o.authMode, "auth", "header", "authentication: mtls, header, static or none (none disables auth, development only)")
	flag.StringVar(&o.authHeader, "auth-header", auth.DefaultHeader, "header carrying the cluster identity (auth=header)")
	flag.StringVar(&o.authStatic, "auth-static-cluster", "", "fixed cluster identity (auth=static)")
	flag.StringVar(&o.tlsCert, "tls-cert", "", "PEM server certificate (required for auth=mtls)")
	flag.StringVar(&o.tlsKey, "tls-key", "", "PEM server private key (required for auth=mtls)")
	flag.StringVar(&o.tlsClientCA, "tls-client-ca", "", "PEM bundle every client certificate must chain to (required for auth=mtls)")
	flag.DurationVar(&o.retryAfter, "retry-after", 5*time.Second, "Retry-After advertised on retriable errors")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(o, log); err != nil {
		log.Error("ipam-server failed", "err", err)
		os.Exit(1)
	}
}

func buildHandler(ctx context.Context, o options, log *slog.Logger) (http.Handler, func(), error) {
	var st store.Store
	switch o.storeKind {
	case "sqlite":
		s, err := store.OpenSQLite(o.dbPath)
		if err != nil {
			return nil, nil, err
		}
		st = s
	case "memory":
		st = store.NewMemory()
	default:
		return nil, nil, fmt.Errorf("unknown store %q", o.storeKind)
	}
	closeFn := func() { _ = st.Close() }

	var al allocator.Allocator
	switch o.allocKind {
	case "goipam":
		al = allocator.NewGoIPAM(ctx)
	case "simple":
		al = allocator.NewSimple()
	default:
		closeFn()
		return nil, nil, fmt.Errorf("unknown allocator %q", o.allocKind)
	}

	cfg := api.Config{RetryAfter: o.retryAfter, Logger: log}
	if o.authMode == "none" {
		log.Warn("authentication is DISABLED; the {cluster} path value is trusted (development only)")
		cfg.AuthDisabled = true
	} else {
		a, err := auth.New(o.authMode, o.authHeader, o.authStatic)
		if err != nil {
			closeFn()
			return nil, nil, err
		}
		cfg.Auth = a
	}
	svc, err := service.New(ctx, al, st)
	if err != nil {
		closeFn()
		return nil, nil, fmt.Errorf("initialise service: %w", err)
	}
	cfg.Backend = svc
	h, err := api.NewHandler(cfg)
	if err != nil {
		closeFn()
		return nil, nil, err
	}
	return h, closeFn, nil
}

func run(o options, log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	h, closeFn, err := buildHandler(ctx, o, log)
	if err != nil {
		return err
	}
	defer closeFn()
	srv := &http.Server{Addr: o.listen, Handler: h, ReadHeaderTimeout: 10 * time.Second}

	// auth=mtls is the only mode whose identity comes from the connection,
	// so it is the only one that may not be served over plaintext: doing so
	// would leave MTLS.Authenticate rejecting every request.
	serveTLS := o.authMode == "mtls"
	if serveTLS {
		tlsCfg, err := auth.NewMTLSServerTLSConfig(auth.TLSFiles{
			CertFile:     o.tlsCert,
			KeyFile:      o.tlsKey,
			ClientCAFile: o.tlsClientCA,
		})
		if err != nil {
			return err
		}
		srv.TLSConfig = tlsCfg
	} else if o.tlsCert != "" || o.tlsKey != "" || o.tlsClientCA != "" {
		return fmt.Errorf("-tls-cert/-tls-key/-tls-client-ca are only used with -auth=mtls, but -auth=%s was given", o.authMode)
	}

	errc := make(chan error, 1)
	go func() {
		if serveTLS {
			// Both paths are empty on purpose: the certificate comes from
			// TLSConfig.GetCertificate so that rotation is picked up.
			errc <- srv.ListenAndServeTLS("", "")
			return
		}
		errc <- srv.ListenAndServe()
	}()
	log.Info("listening", "addr", o.listen, "store", o.storeKind, "allocator", o.allocKind,
		"auth", o.authMode, "tls", serveTLS)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
