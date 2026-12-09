package main

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/contentkit"
	ckauthkit "github.com/open-rails/contentkit/adapters/authkit"
	ckopenrails "github.com/open-rails/contentkit/adapters/openrails"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/avatar"
	uiauthkit "github.com/open-rails/user-intelligence/adapters/authkit"
	"gopkg.in/yaml.v3"
)

// contentkitPrefix is where ContentKit's API is mounted: /contentkit/v1/...
const contentkitPrefix = "/contentkit"

// mediaWorkerSchema holds the media worker's queue, beside ContentKit's schema.
func mediaWorkerSchema(cfg Config) string { return contentSchema(cfg) + "_media_worker" }

// contentRiverSchema is ContentKit's own River, apart from the host fleet's.
func contentRiverSchema(cfg Config) string { return contentSchema(cfg) + "_river" }

// contentAccountsSchema holds shared account avatars and erasure records.
func contentAccountsSchema(cfg Config) string { return contentSchema(cfg) + "_accounts" }

const (
	kindPost    = "post"
	kindChannel = "channel"
)

//go:embed contentkit.yaml
var contentModel []byte

const (
	postImages    = "images/{name}"
	postVideos    = "videos/{name}"
	maxImageBytes = 25 << 20
	maxVideoBytes = 20 << 30 // room for long 4K sources; multipart
	maxPostImages = 40
	maxPostVideos = 10
)

var (
	imageTypes = []string{"image/jpeg", "image/png", "image/webp", "image/gif", "image/avif"}
	videoTypes = []string{"video/mp4", "video/webm", "video/quicktime", "video/x-matroska"}
)

// contentKitConfig is contentkit.yaml plus the scope, schemas and media.
func contentKitConfig(cfg Config) (contentkit.Config, error) {
	var ck contentkit.Config
	dec := yaml.NewDecoder(bytes.NewReader(contentModel))
	dec.KnownFields(true)
	if err := dec.Decode(&ck); err != nil {
		return ck, fmt.Errorf("contentkit.yaml: %w", err)
	}
	scope := cfg.ContentScope
	ck.Scope = &scope
	ck.Database = contentkit.DatabaseConfig{Schema: contentSchema(cfg), RiverSchema: contentRiverSchema(cfg)}
	mc := cfg.Media
	kinds, err := mediaKinds(ck)
	if err != nil {
		return ck, err
	}
	ck.Media = &contentkit.MediaConfig{
		Config:          media.Config{BaseURL: mc.URL, Kinds: kinds},
		WorkerSchema:    mediaWorkerSchema(cfg),
		ProcessOnUpload: true,
		Delivery:        contentkit.DeliveryConfig{Mode: string(mc.Delivery), CookieDomain: mc.CookieDomain, SigningKey: mc.TokenKey, PreviousKey: mc.TokenKeyPrevious},
	}
	user := avatar.User()
	ck.Accounts = &contentkit.AccountsConfig{
		Schema:  contentAccountsSchema(cfg),
		Avatars: &contentkit.AvatarsConfig{Kind: &user},
	}
	return ck, nil
}

// mediaKinds are posts' mixed media and channels' image slots.
func mediaKinds(ck contentkit.Config) ([]media.Kind, error) {
	if ck.Content.Channels == nil {
		return nil, errors.New("contentkit.yaml: channels must be configured")
	}
	channel := media.EntityKind(kindChannel, ck.Content.StorageModel().EntityKinds[kindChannel])
	for i := range channel.Public {
		if channel.Public[i].Name == media.CoverPreset {
			channel.Public[i].Widths = []int{640, 1280, 1920}
			channel.Public[i].Image.Aspect, channel.Public[i].Image.MinWidth = media.Ratio("3:1"), 600
		}
	}
	return []media.Kind{
		{
			Name: kindPost, KeepOriginals: true,
			Uploads: []media.Upload{
				{Path: postImages, Types: imageTypes, MaxBytes: maxImageBytes, Max: maxPostImages},
				{Path: postVideos, Types: videoTypes, MaxBytes: maxVideoBytes, Max: maxPostVideos},
			},
			Private: []media.Private{
				{Name: "large", From: postImages, To: "large/{name}.webp", Image: &media.Image{Width: 1600, Height: 1600, Quality: 85}},
				{Name: "hls", From: postVideos, To: "hls/{name}/", HLS: &media.HLS{}},
			},
		},
		channel,
	}, nil
}

// mediaRegistry is the engine's media registry as JSON: the stock media
// worker's MEDIA_KINDS_FILE.
func mediaRegistry(cfg Config) ([]byte, error) {
	ck, err := contentKitConfig(cfg)
	if err != nil {
		return nil, err
	}
	return ck.MediaRegistry()
}

// newContentKit runs ContentKit in this process; New migrates its schemas.
func newContentKit(ctx context.Context, cfg Config, pool *pgxpool.Pool, auth *appAuth, billing *billingService, crm *uiauthkit.CRM) (*contentkit.Engine, error) {
	ck, err := contentKitConfig(cfg)
	if err != nil {
		return nil, err
	}
	store, err := openMediaStore(ctx, cfg.Media)
	if err != nil {
		return nil, err
	}
	policy, scopes, err := ckauthkit.NewAppAuthorization(ctx, auth.client, cfg.ContentScope)
	if err != nil {
		return nil, err
	}
	notifications, err := crm.Publisher("contentkit")
	if err != nil {
		return nil, err
	}
	return contentkit.New(ctx, ck, contentkit.Deps{
		Postgres:      pool,
		Auth:          auth.client.Authenticator(),
		Authorization: policy,
		Users:         auth.client.UserInfo(),
		Scopes:        scopes,
		Billing:       ckopenrails.Billing(billing.client.Entitlements()),
		Store:         store,
		Notifications: notifications,
	})
}
