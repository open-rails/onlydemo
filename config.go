package main

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"os"
	"regexp"
	"strings"

	"github.com/joho/godotenv"
	"github.com/knadh/koanf/providers/env/v2"
	"github.com/knadh/koanf/v2"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/contentkit"
	ckauthkit "github.com/open-rails/contentkit/adapters/authkit"
	"github.com/open-rails/contentkit/media"
	mediaS3 "github.com/open-rails/contentkit/media/s3"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/embedded"
)

type Config struct {
	Port         int
	DatabaseURL  string
	AuthTenantID iam.TenantID
	// AuthTenantSlug is the tenant's AuthKit name (AUTH_TENANT_SLUG, default onlydemo).
	AuthTenantSlug string
	AuthIssuer     string
	AuthKeysPath   string
	PublicURL      string
	AuthSchema     string
	BillingSchema  string
	RiverSchema    string
	CRMSchema      string
	// Merchant is the seller and its PSPs, from merchant.yaml (MERCHANT_FILE).
	Merchant billing.MerchantDocument
	// ProviderWriteMode can hold external payment writes during local content work.
	ProviderWriteMode ops.ProviderWrites
	// TrustedCountryHeader names the edge header carrying the buyer's country
	// (e.g. CF-IPCountry). Unset: the header is never trusted.
	TrustedCountryHeader string
	ContentSchema                   string
	ContentScope                    contentkit.Scope
	Media                           mediaConfig
	UserIntelligenceURL             string
	UserIntelligenceAPIKey          string
	UserIntelligenceQuerySigningKey string
}

func loadConfig() (Config, error) {
	// Make direct `go run .` behave like Taskfile, while preserving any
	// explicitly exported environment variables. Taskfile also loads .env, and
	// godotenv.Load only fills variables that are not already present.
	if err := godotenv.Load(".env"); err != nil {
		return Config{}, fmt.Errorf("load .env: %w", err)
	}
	k := koanf.New(".")
	if err := k.Load(env.Provider(".", env.Opt{
		TransformFunc: func(key, value string) (string, any) {
			switch key {
			case "PORT":
				return strings.ToLower(key), value
			case "DATABASE_URL":
				return strings.ToLower(strings.ReplaceAll(key, "_", ".")), value
			case "AUTH_TENANT_ID", "AUTH_TENANT_SLUG", "AUTH_ISSUER", "AUTH_KEYS_PATH", "AUTH_SCHEMA", "PUBLIC_URL", "BILLING_SCHEMA", "RIVER_SCHEMA", "CRM_SCHEMA":
				return strings.ToLower(strings.ReplaceAll(key, "_", ".")), value
			default:
				if key == "CONTENT_SCHEMA" || key == "CONTENT_APP_ID" || key == "MERCHANT_FILE" || key == "PROVIDER_WRITE_MODE" || key == "TRUSTED_COUNTRY_HEADER" || strings.HasPrefix(key, "MEDIA_") || strings.HasPrefix(key, "USER_INTELLIGENCE_") {
					return strings.ToLower(key), value
				}
				return "", nil
			}
		},
	}), nil); err != nil {
		return Config{}, err
	}

	port := k.Int("port")
	if port == 0 {
		port = 3000
	}

	databaseURL := k.String("database.url")
	if databaseURL == "" {
		databaseURL = "postgres://postgres:postgres@localhost:55433/onlydemo?sslmode=disable"
	}

	tenantID, err := iam.ParseTenantID(k.String("auth.tenant.id"))
	if err != nil {
		return Config{}, fmt.Errorf("AUTH_TENANT_ID must be the persisted account tenant UUID: %w", err)
	}
	scope, err := ckauthkit.ParseScope(tenantID.String(), strings.TrimSpace(k.String("content_app_id")))
	if err != nil {
		return Config{}, fmt.Errorf("CONTENT_APP_ID: %w", err)
	}
	tenantSlug := iam.NormalizeTenantSlug(k.String("auth.tenant.slug"))
	if tenantSlug == "" {
		tenantSlug = "onlydemo"
	}
	if err := iam.ValidateTenantSlug(tenantSlug); err != nil {
		return Config{}, fmt.Errorf("AUTH_TENANT_SLUG %q: %w", tenantSlug, err)
	}
	authIssuer := k.String("auth.issuer")
	if authIssuer == "" {
		authIssuer = "http://localhost:3000"
	}
	authKeysPath := k.String("auth.keys.path")
	if authKeysPath == "" {
		authKeysPath = ".runtime/auth"
	}
	publicURL := strings.TrimRight(k.String("public.url"), "/")
	if publicURL == "" {
		publicURL = fmt.Sprintf("http://localhost:%d", port)
	}
	if !isOrigin(publicURL) {
		return Config{}, fmt.Errorf("PUBLIC_URL must be an http(s) origin without a path, credentials, query, or fragment")
	}

	merchantFile := strings.TrimSpace(k.String("merchant_file"))
	if merchantFile == "" {
		merchantFile = "merchant.yaml"
	}
	rawMerchant, err := os.ReadFile(merchantFile)
	if err != nil {
		return Config{}, fmt.Errorf("read %s (copy merchant.example.yaml): %w", merchantFile, err)
	}
	merchant, ignored, err := embedded.ParseMerchantDocument(rawMerchant)
	if err != nil {
		return Config{}, fmt.Errorf("parse %s: %w", merchantFile, err)
	}
	for _, field := range ignored {
		log.Printf("%s: ignoring field OpenRails does not read: %s", merchantFile, field)
	}
	if len(merchant.PSPs) == 0 {
		return Config{}, fmt.Errorf("%s must declare at least one PSP", merchantFile)
	}
	// The demo never moves real money.
	for key, psp := range merchant.PSPs {
		if psp.Environment == billing.EnvironmentLive {
			return Config{}, fmt.Errorf("%s: PSP %s is live; OnlyDemo takes only test or sandbox PSPs", merchantFile, key)
		}
	}
	writeMode := ops.ProviderWrites(strings.TrimSpace(k.String("provider_write_mode")))
	if writeMode == "" {
		writeMode = ops.ProviderWritesFull
	}
	switch writeMode {
	case ops.ProviderWritesFull, ops.ProviderWritesLimited, ops.ProviderWritesReadOnly:
	default:
		return Config{}, fmt.Errorf("PROVIDER_WRITE_MODE must be full, limited, or readonly")
	}

	uiURL := strings.TrimRight(strings.TrimSpace(k.String("user_intelligence_url")), "/")
	uiAPIKey := strings.TrimSpace(k.String("user_intelligence_api_key"))
	if (uiURL != "") != (uiAPIKey != "") {
		return Config{}, fmt.Errorf("USER_INTELLIGENCE_URL and USER_INTELLIGENCE_API_KEY must be set together")
	}
	if uiURL != "" {
		parsed, err := url.Parse(uiURL)
		if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.RawQuery != "" || parsed.Fragment != "" {
			return Config{}, fmt.Errorf("USER_INTELLIGENCE_URL must be an http(s) base URL without query or fragment")
		}
	}

	cfg := Config{
		AuthTenantID:                    tenantID,
		AuthTenantSlug:                  tenantSlug,
		Port:                            port,
		DatabaseURL:                     databaseURL,
		AuthIssuer:                      authIssuer,
		AuthKeysPath:                    authKeysPath,
		PublicURL:                       publicURL,
		AuthSchema:                      strings.TrimSpace(k.String("auth.schema")),
		BillingSchema:                   strings.TrimSpace(k.String("billing.schema")),
		RiverSchema:                     strings.TrimSpace(k.String("river.schema")),
		CRMSchema:                       strings.TrimSpace(k.String("crm.schema")),
		Merchant:                        merchant,
		ProviderWriteMode:               writeMode,
		ContentSchema:                   strings.TrimSpace(k.String("content_schema")),
		ContentScope:                    scope,
		TrustedCountryHeader:            strings.TrimSpace(k.String("trusted_country_header")),
		UserIntelligenceURL:             uiURL,
		UserIntelligenceAPIKey:          uiAPIKey,
		UserIntelligenceQuerySigningKey: strings.TrimSpace(k.String("user_intelligence_query_signing_key")),
	}
	if cfg.Media, err = loadMediaConfig(k.String); err != nil {
		return Config{}, err
	}
	if err := validateDatabaseSchemas(cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func isOrigin(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Host != "" && (u.Scheme == "http" || u.Scheme == "https") && u.User == nil && u.RawQuery == "" && u.Fragment == "" && u.Path == ""
}

// Libraries own distinct relation names and can share a schema. Validate
// identifiers before any initializer runs; never change the host search_path.
var databaseSchemaPattern = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

func validateDatabaseSchemas(cfg Config) error {
	for name, value := range map[string]string{
		"AUTH_SCHEMA":    cfg.AuthSchema,
		"BILLING_SCHEMA": cfg.BillingSchema,
		"RIVER_SCHEMA":   cfg.RiverSchema,
		"CONTENT_SCHEMA": cfg.ContentSchema,
		"CRM_SCHEMA":     cfg.CRMSchema,
	} {
		value = strings.TrimSpace(value)
		if value != "" && (len(value) > 63 || !databaseSchemaPattern.MatchString(value) || strings.HasPrefix(value, "pg_")) {
			return fmt.Errorf("%s must be a lowercase PostgreSQL schema identifier (at most 63 bytes, no pg_ prefix)", name)
		}
	}
	return nil
}

func contentSchema(cfg Config) string {
	if schema := strings.TrimSpace(cfg.ContentSchema); schema != "" {
		return schema
	}
	return "contentkit"
}

func crmSchema(cfg Config) string {
	if schema := strings.TrimSpace(cfg.CRMSchema); schema != "" {
		return schema
	}
	return "crm"
}

type mediaConfig struct {
	S3Endpoint       string
	S3PublicEndpoint string
	S3Bucket         string
	S3Region         string
	S3AccessKeyID    string
	S3SecretKey      string
	URL              string // media-gateway origin
	Delivery         media.DeliveryMode
	CookieDomain     string
	TokenKey         string
	TokenKeyPrevious string
}

func loadMediaConfig(get func(string) string) (mediaConfig, error) {
	or := func(key, def string) string {
		if v := strings.TrimSpace(get(key)); v != "" {
			return v
		}
		return def
	}
	c := mediaConfig{
		S3Endpoint:       or("media_s3_endpoint", ""),
		S3Bucket:         or("media_s3_bucket", "onlydemo-media"),
		S3Region:         or("media_s3_region", "us-east-1"),
		S3AccessKeyID:    or("media_s3_access_key_id", ""),
		S3SecretKey:      or("media_s3_secret_access_key", ""),
		URL:              strings.TrimRight(or("media_url", ""), "/"),
		Delivery:         media.DeliveryMode(or("media_delivery", string(media.DeliverCookie))),
		CookieDomain:     or("media_cookie_domain", ""),
		TokenKey:         or("media_token_key", ""),
		TokenKeyPrevious: or("media_token_key_previous", ""),
	}
	c.S3PublicEndpoint = or("media_s3_public_endpoint", c.S3Endpoint)
	for name, v := range map[string]string{
		"MEDIA_S3_ENDPOINT":          c.S3Endpoint,
		"MEDIA_S3_ACCESS_KEY_ID":     c.S3AccessKeyID,
		"MEDIA_S3_SECRET_ACCESS_KEY": c.S3SecretKey,
		"MEDIA_URL":                  c.URL,
		"MEDIA_TOKEN_KEY":            c.TokenKey,
	} {
		if v == "" {
			return c, fmt.Errorf("%s is required", name)
		}
	}
	return c, nil
}

// openMediaStore opens the bucket and checks it answers.
func openMediaStore(ctx context.Context, mc mediaConfig) (*mediaS3.Store, error) {
	store, err := mediaS3.New(mediaS3.Config{
		Bucket: mc.S3Bucket, Region: mc.S3Region, Endpoint: mc.S3Endpoint, PublicEndpoint: mc.S3PublicEndpoint,
		AccessKeyID: mc.S3AccessKeyID, SecretAccessKey: mc.S3SecretKey, UsePathStyle: true,
	})
	if err != nil {
		return nil, err
	}
	if err := store.Check(ctx); err != nil {
		return nil, fmt.Errorf("media bucket %s: %w", mc.S3Bucket, err)
	}
	return store, nil
}
