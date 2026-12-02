package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/samber/google-contacts-mcp/internal/brand"
	"github.com/samber/google-contacts-mcp/internal/config"
	"github.com/samber/google-contacts-mcp/internal/crypto"
	"github.com/samber/google-contacts-mcp/internal/google"
	"github.com/samber/google-contacts-mcp/internal/googleauth"
	"github.com/samber/google-contacts-mcp/internal/jobs"
	"github.com/samber/google-contacts-mcp/internal/limits"
	"github.com/samber/google-contacts-mcp/internal/mcpauth"
	"github.com/samber/google-contacts-mcp/internal/obs"
	"github.com/samber/google-contacts-mcp/internal/store"
	"github.com/samber/google-contacts-mcp/internal/tools"
	"github.com/samber/google-contacts-mcp/internal/web"
)

const (
	// googleCallbackPath is the Google redirect URI path registered in Cloud
	// Console; the authorization server serves it as its upstream callback.
	googleCallbackPath = "/oauth/google/callback"
	// authScope is the only scope the authorization server grants.
	authScope = "contacts"
	// authScopeSentence completes the consent page's "It will be able to ...".
	authScopeSentence = "search, read, create, update and delete your Google Contacts and labels"
	// authNextStep tells the user, under the consent buttons, what follows Allow.
	authNextStep = "Next, Google asks you to sign in."
	// refreshTokenTTL is how long an unused refresh token lives (spec §6.4);
	// the 180-day inactivity purge of internal/jobs matches it.
	refreshTokenTTL = 180 * 24 * time.Hour
	// authSecretLabel is the HKDF label deriving the authorization server's
	// secrets (token signatures) from the encryption keys.
	authSecretLabel = "mcpauth-secret" //nolint:gosec // G101: an HKDF label, not a credential
	// readHeaderTimeout bounds slow-header (Slowloris) clients.
	readHeaderTimeout = 10 * time.Second
	// readTimeout bounds reading a whole request, body included, so a client
	// trickling a body cannot hold a connection; every request body here
	// (MCP JSON-RPC, OAuth forms) is a few KiB and arrives in well under a second.
	readTimeout = 30 * time.Second
	// idleTimeout closes idle keep-alive connections that PaaS routers leave open.
	idleTimeout = 120 * time.Second
	// shutdownTimeout drains in-flight requests on SIGINT/SIGTERM; a tool call
	// rarely exceeds a few seconds of Google latency.
	shutdownTimeout = 15 * time.Second
)

// runServe runs the HTTP server until ctx is done, then drains requests,
// stops the background jobs and closes the store. Logs go to stdout as JSON.
func runServe(ctx context.Context, cfg config.Config, stdout io.Writer) (err error) {
	log := slog.New(slog.NewJSONHandler(stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))
	slog.SetDefault(log)

	if cfg.LogLevel <= slog.LevelDebug {
		log.WarnContext(ctx, "debug log level writes personal data (tool arguments and results) to logs")
	}

	kr, err := crypto.ParseKeyring(cfg.EncryptionKeys)
	if err != nil {
		return err
	}

	st, err := store.Open(ctx, cfg.DBPath, kr)
	if err != nil {
		return err
	}
	// Deferred first, so it runs last: after the servers and jobs stopped.
	defer func() { err = errors.Join(err, st.Close()) }()

	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	metrics := obs.NewMetrics(reg)

	var metricsHandler http.Handler
	if cfg.Metrics {
		metricsHandler = promhttp.HandlerFor(reg, promhttp.HandlerOpts{})
	}

	authStore := st.AuthStore(time.Now)

	a, err := newApp(appDeps{
		cfg:            cfg,
		auth:           authConfig(cfg, kr, log, metrics),
		st:             st,
		authStore:      authStore,
		google:         google.UpstreamConfig{ClientID: cfg.GoogleClientID, ClientSecret: cfg.GoogleClientSecret},
		idTokens:       googleauth.NewIDTokenVerifier(cfg.GoogleClientID),
		log:            log,
		metrics:        metrics,
		metricsHandler: metricsHandler,
	})
	if err != nil {
		return err
	}

	servers := []*http.Server{newHTTPServer(cfg.Listen, a.handler, log)}
	if cfg.Metrics && cfg.MetricsListen != "" {
		servers = append(servers, newHTTPServer(cfg.MetricsListen, web.NewMetricsHandler(cfg, metricsHandler), log))
	}

	listeners, err := listenAll(ctx, servers)
	if err != nil {
		return err
	}

	bgCtx, stopBackground := context.WithCancel(ctx)
	defer stopBackground()

	var bg sync.WaitGroup
	bg.Go(func() { a.limiter.Run(bgCtx) })
	bg.Go(func() { jobs.Run(bgCtx, st, authStore, a.google, time.Now) })

	runErr := serveUntilDone(ctx, log, servers, listeners)

	stopBackground()
	bg.Wait()

	return runErr
}

// authConfig is the authorization server's configuration for cfg: GC's scope,
// consent lines, refresh lifetime and branding, and its Google callback.
func authConfig(cfg config.Config, kr *crypto.Keyring, log *slog.Logger, metrics *obs.Metrics) mcpauth.Config {
	siteURL := ""
	if cfg.SiteURL != nil {
		siteURL = cfg.SiteURL.String()
	}

	// The active key signs; the older keys, in keyring order, still verify the
	// tokens they signed, so a key rotation signs nobody out while the old
	// key stays listed (docs/self-hosting.md).
	secret, rotated := kr.HMACSecrets(authSecretLabel)

	return mcpauth.Config{
		Issuer:         strings.TrimSuffix(cfg.BaseURL.String(), "/"),
		Scope:          authScope,
		ScopeSentence:  authScopeSentence,
		NextStep:       authNextStep,
		RefreshTTL:     refreshTokenTTL,
		EnableDCR:      cfg.EnableDCR,
		CallbackPath:   googleCallbackPath,
		Branding:       brand.Branding(siteURL),
		Secret:         secret,
		RotatedSecrets: rotated,
		Logger:         log,
		Metrics:        metrics.Auth(),
	}
}

// appDeps is what newApp wires together. auth is complete (issuer, callback,
// secret...); google names the Google client and its endpoints, and gets its
// redirect URL from auth.
type appDeps struct {
	cfg       config.Config
	auth      mcpauth.Config
	st        *store.Store
	authStore *mcpauth.Store
	google    google.UpstreamConfig
	idTokens  *oidc.IDTokenVerifier
	log       *slog.Logger
	metrics   *obs.Metrics
	// metricsHandler serves Prometheus on the main listener; nil (nullable)
	// when metrics are off.
	metricsHandler http.Handler
}

// app is the main listener's handler and the parts runServe drives beside it.
type app struct {
	handler http.Handler
	google  *google.Upstream
	limiter *limits.Limiter
}

// newApp builds the HTTP surface: the authorization server with its Google
// sign-in, and the MCP endpoint behind its bearer check.
func newApp(d appDeps) (*app, error) {
	gcfg := d.google
	gcfg.RedirectURL = d.auth.Issuer + d.auth.CallbackPath
	// Always wired, metrics or not: the hook also records the Google status
	// that tool-call log lines report.
	gcfg.OnPeopleCall = d.metrics.GoogleHook()
	gcfg.Logger = d.log
	up := google.NewUpstream(gcfg, d.st, nil)

	signIn := googleauth.New(d.cfg, d.st, up, d.idTokens, d.log)

	acfg := d.auth
	if acfg.PageTemplates == nil {
		acfg.PageTemplates = googleauth.PageTemplates()
	}

	authSrv, err := mcpauth.New(acfg, d.authStore, signIn)
	if err != nil {
		return nil, err
	}

	signIn.UsePages(authSrv)

	lim := limits.New(d.cfg.RateLimitReads, d.cfg.RateLimitWrites)
	mcpHandler := tools.NewHandler(tools.Deps{
		People:              up,
		Store:               d.st,
		Limiter:             lim,
		Verifier:            authSrv.Verifier(),
		ResourceMetadataURL: authSrv.ResourceMetadataURL(),
		Version:             version,
		Logger:              d.log,
		Metrics:             d.metrics,
	})

	return &app{handler: web.New(d.cfg, authSrv, mcpHandler, d.metricsHandler), google: up, limiter: lim}, nil
}

// listenAll binds every server's address before anything starts serving, so a
// taken port fails the command at once. On failure it closes the listeners
// already bound.
func listenAll(ctx context.Context, servers []*http.Server) ([]net.Listener, error) {
	listeners := make([]net.Listener, 0, len(servers))

	for _, srv := range servers {
		ln, err := new(net.ListenConfig).Listen(ctx, "tcp", srv.Addr)
		if err != nil {
			return nil, errors.Join(fmt.Errorf("listen %s: %w", srv.Addr, err), closeAll(listeners))
		}

		listeners = append(listeners, ln)
	}

	return listeners, nil
}

// serveUntilDone serves every listener until ctx is done or one server fails,
// then drains all servers. It returns the serve failure and any shutdown errors.
func serveUntilDone(ctx context.Context, log *slog.Logger, servers []*http.Server, listeners []net.Listener) error {
	serveErr := make(chan error, len(servers))

	for i, srv := range servers {
		log.InfoContext(ctx, "listening", slog.String("addr", listeners[i].Addr().String()))
		go func() {
			if err := srv.Serve(listeners[i]); !errors.Is(err, http.ErrServerClosed) {
				serveErr <- fmt.Errorf("serve %s: %w", srv.Addr, err)
			}
		}()
	}

	var runErr error

	select {
	case <-ctx.Done():
		log.InfoContext(ctx, "shutting down")
	case runErr = <-serveErr:
	}

	// ctx is already done here; the drain needs its own deadline.
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()

	for _, srv := range servers {
		if err := srv.Shutdown(shutdownCtx); err != nil {
			runErr = errors.Join(runErr, fmt.Errorf("shutdown %s: %w", srv.Addr, err))
		}
	}

	return runErr
}

func newHTTPServer(addr string, h http.Handler, log *slog.Logger) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		IdleTimeout:       idleTimeout,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
}

func closeAll(listeners []net.Listener) error {
	var errs []error
	for _, ln := range listeners {
		errs = append(errs, ln.Close())
	}

	return errors.Join(errs...)
}
