// Command ipam-server runs the OKEP-6831 external IPAM plugin server.
package main

import (
	"context"
	"database/sql"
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
	"github.com/yboaron/atlas-ipam-dev/internal/leader"
	"github.com/yboaron/atlas-ipam-dev/internal/service"
	"github.com/yboaron/atlas-ipam-dev/internal/store"
)

type options struct {
	listen       string
	healthListen string
	storeKind    string
	dbPath       string
	allocKind    string
	authMode     string
	authHeader   string
	authStatic   string
	tlsCert      string
	tlsKey       string
	tlsClientCA  string
	dsn          string
	leaderElect  bool
	identity     string
	leaseTTL     time.Duration
	retryAfter   time.Duration
}

func main() {
	var o options
	flag.StringVar(&o.listen, "listen", ":9500", "listen address")
	flag.StringVar(&o.healthListen, "health-listen", ":9501", "address for the unauthenticated /livez and /readyz endpoints; empty disables them")
	flag.StringVar(&o.storeKind, "store", "sqlite", "metadata store: sqlite or memory")
	flag.StringVar(&o.dbPath, "db", "ipam.db", "SQLite database path")
	flag.StringVar(&o.allocKind, "allocator", "goipam", "allocator engine: goipam or simple")
	flag.StringVar(&o.authMode, "auth", "header", "authentication: mtls, header, static or none (none disables auth, development only)")
	flag.StringVar(&o.authHeader, "auth-header", auth.DefaultHeader, "header carrying the cluster identity (auth=header)")
	flag.StringVar(&o.authStatic, "auth-static-cluster", "", "fixed cluster identity (auth=static)")
	flag.StringVar(&o.tlsCert, "tls-cert", "", "PEM server certificate (required for auth=mtls)")
	flag.StringVar(&o.tlsKey, "tls-key", "", "PEM server private key (required for auth=mtls)")
	flag.StringVar(&o.tlsClientCA, "tls-client-ca", "", "PEM bundle every client certificate must chain to (required for auth=mtls)")
	// Defaulted from the environment because a DSN carries a password, and
	// an argument is visible in the pod spec and in `ps`. An env var can be
	// sourced straight from a Secret. The image is distroless, so there is
	// no shell to expand one into an argument.
	flag.StringVar(&o.dsn, "dsn", os.Getenv("ATLAS_DSN"), "PostgreSQL connection string (required for -store=postgres; defaults to $ATLAS_DSN)")
	flag.BoolVar(&o.leaderElect, "leader-election", false, "run as one of several replicas; only the leader serves (requires -store=postgres)")
	flag.StringVar(&o.identity, "identity", os.Getenv("POD_NAME"), "unique name of this replica (defaults to $POD_NAME)")
	flag.DurationVar(&o.leaseTTL, "lease-ttl", 15*time.Second, "how long the leader lease survives without renewal")
	flag.DurationVar(&o.retryAfter, "retry-after", 5*time.Second, "Retry-After advertised on retriable errors")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(o, log); err != nil {
		log.Error("ipam-server failed", "err", err)
		os.Exit(1)
	}
}

func openStore(o options) (store.Store, error) {
	switch o.storeKind {
	case "sqlite":
		return store.OpenSQLite(o.dbPath)
	case "postgres":
		if o.dsn == "" {
			return nil, fmt.Errorf("-store=postgres requires -dsn")
		}
		return store.OpenPostgres(o.dsn)
	case "memory":
		return store.NewMemory(), nil
	default:
		return nil, fmt.Errorf("unknown store %q", o.storeKind)
	}
}

func newAllocator(ctx context.Context, kind string) (allocator.Allocator, error) {
	switch kind {
	case "goipam":
		return allocator.NewGoIPAM(ctx), nil
	case "simple":
		return allocator.NewSimple(), nil
	default:
		return nil, fmt.Errorf("unknown allocator %q", kind)
	}
}

// newService builds a Service on a brand new allocator.
//
// The allocator must be new every time. Service.New rebuilds its free-address
// state by replaying the store, which only works from empty: replaying onto an
// allocator that already holds those addresses fails. That matters on
// failover, where this is called a second time in a process that may have led
// before.
func newService(ctx context.Context, o options, st store.Store) (*service.Service, error) {
	al, err := newAllocator(ctx, o.allocKind)
	if err != nil {
		return nil, err
	}
	return service.New(ctx, al, st)
}

// buildHandler returns the API handler, a predicate reporting whether this
// replica should receive traffic (see NewHealthHandler), and a cleanup.
func buildHandler(ctx context.Context, o options, log *slog.Logger) (http.Handler, func() bool, func(), error) {
	st, err := openStore(o)
	if err != nil {
		return nil, nil, nil, err
	}
	closeFn := func() { _ = st.Close() }

	cfg := api.Config{RetryAfter: o.retryAfter, Logger: log}
	if o.authMode == "none" {
		log.Warn("authentication is DISABLED; the {cluster} path value is trusted (development only)")
		cfg.AuthDisabled = true
	} else {
		a, err := auth.New(o.authMode, o.authHeader, o.authStatic)
		if err != nil {
			closeFn()
			return nil, nil, nil, err
		}
		cfg.Auth = a
	}

	if o.leaderElect {
		// Serve immediately but answer nothing until this replica wins the
		// lease: it has to accept connections to pass a readiness probe and
		// to be a warm standby, while its allocator state is not
		// authoritative and must not be used.
		switchable := &api.SwitchableBackend{}
		cfg.Backend = switchable
		h, err := api.NewHandler(cfg)
		if err != nil {
			closeFn()
			return nil, nil, nil, err
		}
		elect, err := startLeaderElection(ctx, o, st, switchable, log)
		if err != nil {
			closeFn()
			return nil, nil, nil, err
		}
		// Ready means leading: a standby can serve nothing, so it should
		// not be an endpoint.
		return h, switchable.Live, func() { elect(); closeFn() }, nil
	}

	svc, err := newService(ctx, o, st)
	if err != nil {
		closeFn()
		return nil, nil, nil, fmt.Errorf("initialise service: %w", err)
	}
	cfg.Backend = svc
	h, err := api.NewHandler(cfg)
	if err != nil {
		closeFn()
		return nil, nil, nil, err
	}
	// The sole replica is always the writer; reaching here means it is up.
	return h, func() bool { return true }, closeFn, nil
}

func run(o options, log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	h, ready, closeFn, err := buildHandler(ctx, o, log)
	if err != nil {
		return err
	}
	defer closeFn()
	srv := &http.Server{Addr: o.listen, Handler: h, ReadHeaderTimeout: 10 * time.Second}

	// Probes get their own plaintext port. Under -auth=mtls the API port
	// demands a client certificate that kubelet does not have, so a probe
	// against it fails for the leader as surely as for a standby, leaving
	// every replica NotReady and the Service with no endpoints.
	var healthSrv *http.Server
	if o.healthListen != "" {
		healthSrv = &http.Server{
			Addr:              o.healthListen,
			Handler:           api.NewHealthHandler(ready),
			ReadHeaderTimeout: 10 * time.Second,
		}
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = healthSrv.Shutdown(shutdownCtx)
		}()
	}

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

	errc := make(chan error, 2)
	if healthSrv != nil {
		go func() {
			if err := healthSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errc <- fmt.Errorf("health listener: %w", err)
			}
		}()
	}
	go func() {
		if serveTLS {
			// Both paths are empty on purpose: the certificate comes from
			// TLSConfig.GetCertificate so that rotation is picked up.
			errc <- srv.ListenAndServeTLS("", "")
			return
		}
		errc <- srv.ListenAndServe()
	}()
	log.Info("listening", "addr", o.listen, "health", o.healthListen,
		"store", o.storeKind, "allocator", o.allocKind,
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

// startLeaderElection runs the elector in the background, installing a live
// backend while this replica leads. The returned function waits for it to
// stop and release the lease.
//
// Only -store=postgres can do this: the lease and the allocation state have
// to be the same shared database, or two replicas could each lead their own
// copy of reality.
func startLeaderElection(ctx context.Context, o options, st store.Store, switchable *api.SwitchableBackend, log *slog.Logger) (func(), error) {
	if o.storeKind != "postgres" {
		return nil, fmt.Errorf("-leader-election requires -store=postgres, got %q", o.storeKind)
	}
	identity := o.identity
	if identity == "" {
		host, err := os.Hostname()
		if err != nil {
			return nil, fmt.Errorf("-identity not set and hostname unavailable: %w", err)
		}
		identity = host
	}

	db, err := sql.Open("postgres", o.dsn)
	if err != nil {
		return nil, fmt.Errorf("open lease database: %w", err)
	}
	elector, err := leader.New(ctx, leader.Config{
		DB: db, Identity: identity, TTL: o.leaseTTL, Logger: log,
	})
	if err != nil {
		_ = db.Close()
		return nil, err
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = db.Close() }()
		err := elector.Run(ctx,
			func(runCtx context.Context) error {
				// A fresh Service, so the allocator replays the store from
				// empty. This replica may have led before, and the previous
				// leader will have written allocations it has never seen.
				svc, err := newService(runCtx, o, st)
				if err != nil {
					return fmt.Errorf("rebuild state on becoming leader: %w", err)
				}
				switchable.Set(svc)
				log.Info("serving as leader", "identity", identity)
				return nil
			},
			func() {
				// Stop serving before anything else: another replica may
				// already hold the lease.
				switchable.Clear()
				log.Warn("stopped serving; no longer the leader", "identity", identity)
			})
		if err != nil {
			log.Error("leader election stopped", "err", err)
		}
	}()

	return func() { <-done }, nil
}
