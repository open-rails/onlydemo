package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/authkit"
	authkitgin "github.com/open-rails/authkit/adapters/gin"
	"github.com/open-rails/contentkit"
	"github.com/riverqueue/river"
	uiauthkit "github.com/open-rails/user-intelligence/adapters/authkit"
)

func openDatabase(ctx context.Context) (Config, *pgxpool.Pool, error) {
	config, err := loadConfig()
	if err != nil {
		return Config{}, nil, fmt.Errorf("load configuration: %w", err)
	}

	poolConfig, err := pgxpool.ParseConfig(config.DatabaseURL)
	if err != nil {
		return Config{}, nil, fmt.Errorf("parse database URL: %w", err)
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		return Config{}, nil, fmt.Errorf("create database pool: %w", err)
	}

	pingContext, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pool.Ping(pingContext); err != nil {
		pool.Close()
		return Config{}, nil, fmt.Errorf("connect to database: %w", err)
	}

	if err := initializeDatabase(ctx, config, pool); err != nil {
		pool.Close()
		return Config{}, nil, err
	}
	return config, pool, nil
}

// migrate creates or upgrades every schema: each library's New migrates its own.
func migrate(ctx context.Context) error {
	config, pool, err := openDatabase(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	s, err := compose(ctx, config, pool, billingOptions{})
	if err != nil {
		return err
	}
	s.Close()
	return nil
}

func withAuth(ctx context.Context, action func(*appAuth, Config) error) error {
	config, pool, err := openDatabase(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	authService, err := newAuth(ctx, config, pool)
	if err != nil {
		return fmt.Errorf("initialize authkit: %w", err)
	}
	defer authService.Close()
	return action(authService, config)
}

func grantAdmin(ctx context.Context, userID string) error {
	return withAuth(ctx, func(authService *appAuth, _ Config) error {
		if err := authService.grantAdmin(ctx, userID); err != nil {
			return err
		}
		log.Printf("Granted AuthKit admin role to %s", userID)
		return nil
	})
}

func revokeAdmin(ctx context.Context, userID string) error {
	return withAuth(ctx, func(authService *appAuth, _ Config) error {
		if err := authService.revokeAdmin(ctx, userID); err != nil {
			return err
		}
		log.Printf("Revoked AuthKit admin role from %s", userID)
		return nil
	})
}

func serve(ctx context.Context) error {
	config, pool, err := openDatabase(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	srv, err := startServer(ctx, config, pool, billingOptions{})
	if err != nil {
		return err
	}
	defer srv.Close()
	httpServer := &http.Server{
		Addr:              fmt.Sprintf(":%d", config.Port),
		Handler:           srv.router,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			log.Printf("shutdown HTTP: %v", err)
		}
	}()
	log.Printf("API listening on http://localhost:%d", config.Port)
	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// server is the composed application: libraries, background jobs and HTTP.
type server struct {
	pool        *pgxpool.Pool
	riverSchema string
	scope       contentkit.Scope
	auth        *appAuth
	billing     *billingService
	content     *contentkit.Engine
	ui          *intelligenceService
	crm         *uiauthkit.CRM
	ckRoutes    http.Handler
	jobs        *river.Client[pgx.Tx]
	router      *gin.Engine
	closers     []func()
}

// Close stops jobs before the services they use.
func (s *server) Close() {
	for i := len(s.closers) - 1; i >= 0; i-- {
		s.closers[i]()
	}
}

// compose builds the libraries, each migrating its schema in New, and the
// app's services over them.
func compose(ctx context.Context, config Config, pool *pgxpool.Pool, opts billingOptions) (_ *server, err error) {
	s := &server{pool: pool, riverSchema: riverSchema(config), scope: config.ContentScope}
	defer func() {
		if err != nil {
			s.Close()
		}
	}()
	accounts := &billingAccounts{}
	if s.billing, err = newBilling(ctx, config, pool, accounts, opts); err != nil {
		return nil, fmt.Errorf("initialize OpenRails: %w", err)
	}
	s.closers = append(s.closers, func() { _ = s.billing.Close(context.Background()) })
	if s.auth, err = newAuth(ctx, config, pool); err != nil {
		return nil, fmt.Errorf("initialize authkit: %w", err)
	}
	// Billing closes before the account directory it reads. The earlier closer
	// already covers an AuthKit construction failure.
	s.closers = append([]func(){s.auth.Close}, s.closers...)
	if s.ui, err = newIntelligence(ctx, config, pool, s.auth.keySource); err != nil {
		return nil, fmt.Errorf("initialize user-intelligence: %w", err)
	}
	s.closers = append(s.closers, func() { _ = s.ui.Close(context.Background()) })
	if s.crm, err = newCRM(config, pool, s.auth.client, s.billing.client.MerchantID(), s.ui.engine); err != nil {
		return nil, fmt.Errorf("initialize user-intelligence inbox: %w", err)
	}
	s.auth.crm = s.crm
	s.auth.ui = s.ui.client
	s.auth.uiRemote = s.ui.isRemote()
	s.auth.profileSync = uiauthkit.AccountEventHandler(s.auth.client.Users(), s.ui.client)
	if err = accounts.bind(s.auth.client, s.crm, s.billing.client.MerchantID(), config.AuthIssuer); err != nil {
		return nil, fmt.Errorf("bind billing accounts: %w", err)
	}
	s.auth.billing = s.billing
	if s.content, err = newContentKit(ctx, config, pool, s.auth, s.billing, s.crm); err != nil {
		return nil, fmt.Errorf("initialize ContentKit: %w", err)
	}
	s.closers = append(s.closers, func() { _ = s.content.Close(context.Background()) })
	s.auth.content = s.content
	routes, err := s.content.Routes(contentkit.Routes{Prefix: contentkitPrefix, Groups: contentkit.AllRoutes})
	if err != nil {
		return nil, err
	}
	s.ckRoutes = routes[0].Handler
	return s, nil
}

func startServer(ctx context.Context, config Config, pool *pgxpool.Pool, opts billingOptions) (_ *server, err error) {
	s, err := compose(ctx, config, pool, opts)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			s.Close()
		}
	}()
	if s.jobs, err = newJobs(ctx, pool, config, s); err != nil {
		return nil, fmt.Errorf("compose application jobs: %w", err)
	}
	s.closers = append(s.closers, func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := stopJobs(stopCtx, s.jobs); err != nil {
			log.Printf("close background jobs: %v", err)
		}
	})
	if err = s.auth.client.Start(ctx, authkit.WithRiverClient(s.jobs)); err != nil {
		return nil, fmt.Errorf("start AuthKit: %w", err)
	}
	if err = s.billing.Start(ctx); err != nil {
		return nil, fmt.Errorf("start OpenRails: %w", err)
	}
	// OnlyDemo is one process: it serves and also works ContentKit's jobs.
	if err = s.content.StartJobs(ctx); err != nil {
		return nil, fmt.Errorf("start ContentKit: %w", err)
	}
	if err = s.billing.requireReady(ctx); err != nil {
		return nil, err
	}
	if err = s.ui.Start(ctx); err != nil {
		return nil, fmt.Errorf("start user-intelligence: %w", err)
	}
	if err = s.jobs.Start(ctx); err != nil {
		return nil, fmt.Errorf("start application jobs: %w", err)
	}
	if s.router, err = newApp(pool, s, config); err != nil {
		return nil, fmt.Errorf("create application: %w", err)
	}
	return s, nil
}

func newApp(pool *pgxpool.Pool, s *server, cfg Config) (*gin.Engine, error) {
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(gin.Recovery())

	r.GET("/dev/routes", homepage(r))

	r.GET("/health", func(c *gin.Context) {
		pingContext, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
		defer cancel()
		if err := pool.Ping(pingContext); err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"status": "unavailable", "error": "database is unavailable"})
			return
		}
		if err := s.billing.Ready(pingContext); err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"status": "unavailable", "error": "billing workers are unavailable"})
			return
		}
		if err := s.content.Ready(pingContext); err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"status": "unavailable", "error": "content workers are unavailable"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok", "database": "ok"})
	})

	r.GET("/api/v1/config", publicConfiguration(cfg.TrustedCountryHeader, cfg.ContentScope.AppID.String()))
	s.mountCommerce(r)

	// User Intelligence inbox, behavior, and discovery routes.
	inboxHandler := gin.WrapH(http.StripPrefix("/api/v1", s.crm.Handler()))
	behaviorHandler := gin.WrapH(http.StripPrefix("/api/v1", s.crm.BehaviorHandler()))
	optionalAuth := authkitgin.Optional(s.auth.client)
	r.GET("/api/v1/me/notifications", optionalAuth, inboxHandler)
	r.GET("/api/v1/me/notifications/:id", optionalAuth, inboxHandler)
	r.PUT("/api/v1/me/notifications/:id/read", optionalAuth, inboxHandler)
	r.DELETE("/api/v1/me/notifications/:id/read", optionalAuth, inboxHandler)
	r.PUT("/api/v1/me/notifications/:id/dismiss", optionalAuth, inboxHandler)
	r.DELETE("/api/v1/me/notifications/:id/dismiss", optionalAuth, inboxHandler)
	r.POST("/api/v1/me/feedback", optionalAuth, inboxHandler)
	r.POST("/api/v1/events", optionalAuth, behaviorHandler)
	r.POST("/api/v1/identify", optionalAuth, behaviorHandler)
	r.POST("/api/v1/discovery/token", optionalAuth, s.mintDiscoveryToken)
	if s.ui != nil && s.ui.discovery != nil {
		r.Any("/api/v1/intelligence/*path", gin.WrapH(http.StripPrefix("/api/v1/intelligence", s.ui.discovery)))
	}

	// ContentKit authenticates its own requests through AuthKit.
	r.Any(contentkitPrefix+"/v1/*path", gin.WrapH(s.ckRoutes))
	// Site admins work on customers' billing through the merchant API.
	if err := s.billing.Mount(r, s.auth.client.Authenticator()); err != nil {
		return nil, err
	}
	// Register AuthKit endpoints on Gin so they appear in its route table.
	if err := authkitgin.Mount(r, s.auth.client); err != nil {
		return nil, err
	}
	mountFrontend(r)
	return r, nil
}
