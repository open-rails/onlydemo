package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/openrails"
	openrailsgin "github.com/open-rails/openrails/adapters/gin"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/embedded"
)

type billingService struct {
	engine *embedded.Engine
	client *openrails.Client
}

type billingOptions struct {
	// Test replaces provider transports, endpoints and the clock only in local integration tests.
	Test func(*embedded.Deps)
}

// newBilling runs OpenRails over the merchant's non-live PSPs (loadConfig
// refuses a live one). New creates or upgrades OpenRails' tables.
func newBilling(ctx context.Context, cfg Config, pool *pgxpool.Pool, accounts *billingAccounts, options billingOptions) (*billingService, error) {
	if pool == nil {
		return nil, errors.New("billing requires the host PostgreSQL pool")
	}
	deps := embedded.Deps{
		Postgres:      pool,
		UserInfo:      accounts,
		Notifications: accounts,
	}
	if options.Test != nil {
		options.Test(&deps)
	}
	merchant := billing.MerchantDeclaration{
		MerchantDocument: cfg.Merchant,
		Issuer:           cfg.AuthIssuer,
	}
	engine, err := embedded.New(ctx, embedded.Config{
		Database:  billing.DatabaseConfig{Schema: billingSchema(cfg)},
		Merchants: []billing.MerchantDeclaration{merchant},
		PublicURL: cfg.PublicURL + "/billing",
	}, deps)
	if err != nil {
		return nil, fmt.Errorf("start OpenRails: %w", err)
	}
	slug := cfg.Merchant.Slug
	if slug == "" {
		slug = "onlydemo"
	}
	merchantID, err := engine.DeclaredMerchant(slug)
	if err != nil {
		_ = engine.Close(ctx)
		return nil, err
	}
	client, err := engine.Merchant(merchantID)
	if err != nil {
		_ = engine.Close(ctx)
		return nil, err
	}
	controls := ops.UpdateMerchantControlsParams{
		CatalogSource: catalog.Value(billing.CatalogSourceDashboard),
		Reason:        "onlydemo startup configuration",
	}
	if cfg.ProviderWriteMode != "" {
		controls.Writes = catalog.Value(cfg.ProviderWriteMode)
	}
	if _, err := client.Merchant().UpdateControls(ctx, controls); err != nil {
		_ = engine.Close(ctx)
		return nil, fmt.Errorf("set OpenRails merchant controls: %w", err)
	}
	return &billingService{engine: engine, client: client}, nil
}

func billingSchema(cfg Config) string {
	if schema := strings.TrimSpace(cfg.BillingSchema); schema != "" {
		return schema
	}
	return "billing"
}

// Start starts OpenRails' own River workers in <billing_schema>_river.
func (b *billingService) Start(ctx context.Context) error {
	return b.engine.Start(ctx)
}

// Mount serves billing at /billing/v1: the storefront, a customer's checkouts
// for native OpenRails prices, billing management and the
// merchant API for site admins.
func (b *billingService) Mount(router *gin.Engine, authenticator auth.Authenticator) error {
	return openrailsgin.Mount(router, b.engine, embedded.Routes{
		Auth:        authenticator,
		Prefix:      "/billing",
		RouteGroups: embedded.RouteGroups{Admin: true},
	})
}

func (b *billingService) Close(ctx context.Context) error {
	return b.engine.Close(ctx)
}

func (b *billingService) Ready(ctx context.Context) error {
	return b.engine.Ready(ctx)
}

// requireReady refuses to serve unless OpenRails is ready.
func (b *billingService) requireReady(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := b.engine.Ready(ctx); err != nil {
		return fmt.Errorf("OpenRails is not ready; refusing to serve: %w", err)
	}
	return nil
}
