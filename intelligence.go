package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/authkit/keys"
	"github.com/open-rails/authkit/verify"
	"github.com/open-rails/contentkit"
	ckcatalog "github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/helpers/eventlog"
	riverkit "github.com/open-rails/helpers/river"
	uiauthkit "github.com/open-rails/user-intelligence/adapters/authkit"
	"github.com/open-rails/user-intelligence/behavior"
	"github.com/open-rails/user-intelligence/catalog"
	uiclient "github.com/open-rails/user-intelligence/client"
	uiembedded "github.com/open-rails/user-intelligence/embedded"
	"github.com/open-rails/user-intelligence/querytoken"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

const (
	catalogSystem         = "contentkit"
	catalogSyncCursorName = "contentkit-catalog"
	discoveryTokenTTL     = 10 * time.Minute
	catalogSyncBatchSize  = 100
)

type intelligenceService struct {
	scope     string
	engine    *uiembedded.Engine
	client    *uiclient.Client
	signer    *querytoken.AsymmetricSigner
	verifier  *querytoken.Verifier
	remoteURL string
	discovery http.Handler
}

// newIntelligence constructs User Intelligence in embedded mode by default
// (zero extra containers) or connects to a remote User Intelligence server when
// USER_INTELLIGENCE_URL and USER_INTELLIGENCE_API_KEY are configured. Discovery
// tokens sign asymmetrically using AuthKit's live keys.Source (ML-DSA-65).
func newIntelligence(ctx context.Context, cfg Config, pool *pgxpool.Pool, keySource keys.Source) (*intelligenceService, error) {
	scope := cfg.AuthTenantID.String()
	signer, err := uiauthkit.NewQueryTokenSigner(scope, cfg.AuthIssuer, keySource)
	if err != nil {
		return nil, fmt.Errorf("query token signer: %w", err)
	}

	if cfg.UserIntelligenceURL != "" {
		remoteClient, err := uiclient.New(uiclient.Config{
			BaseURL:       cfg.UserIntelligenceURL,
			APIKey:        cfg.UserIntelligenceAPIKey,
			ExpectedScope: scope,
		})
		if err != nil {
			return nil, fmt.Errorf("remote user-intelligence client: %w", err)
		}
		return &intelligenceService{
			scope:     scope,
			client:    remoteClient,
			signer:    signer,
			remoteURL: cfg.UserIntelligenceURL,
		}, nil
	}

	engine, err := uiembedded.New(ctx, uiembedded.Config{
		Schema:         crmSchema(cfg),
		SkipMigrations: true,
	}, uiembedded.Deps{
		Postgres: pool,
	})
	if err != nil {
		return nil, fmt.Errorf("embedded user-intelligence engine: %w", err)
	}
	verifier, err := uiauthkit.NewQueryTokenVerifier(scope, cfg.AuthIssuer, keySource)
	if err != nil {
		return nil, fmt.Errorf("query token verifier: %w", err)
	}
	return &intelligenceService{
		scope:     scope,
		engine:    engine,
		client:    engine.Scope(scope),
		signer:    signer,
		verifier:  verifier,
		discovery: engine.DiscoveryHandler(verifier),
	}, nil
}

func (u *intelligenceService) isRemote() bool {
	return u != nil && u.remoteURL != ""
}

func (u *intelligenceService) discoveryBaseURL() string {
	if u.isRemote() {
		return u.remoteURL
	}
	return "/api/v1/intelligence"
}

func (u *intelligenceService) Start(ctx context.Context) error {
	if u == nil || u.engine == nil {
		return nil
	}
	return u.engine.Start(ctx)
}

func (u *intelligenceService) Close(ctx context.Context) error {
	if u == nil || u.engine == nil {
		return nil
	}
	return u.engine.Close(ctx)
}

type discoveryTokenRequest struct {
	AnonymousID string `json:"anonymous_id"`
	ChannelSlug string `json:"channel_slug"`
}

// mintDiscoveryToken serves POST /api/v1/discovery/token behind optional
// AuthKit verification. It locks actor identity, system, and server-enforced
// forced_filters inside a short-lived asymmetric discovery+jwt signed by
// AuthKit's active key (ML-DSA-65).
func (s *server) mintDiscoveryToken(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	if s.ui == nil || s.ui.signer == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{"code": "not_configured", "message": "discovery is unavailable"}})
		return
	}

	var req discoveryTokenRequest
	if c.Request.Body != nil {
		raw, err := io.ReadAll(io.LimitReader(c.Request.Body, 4<<10))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"code": "invalid_request", "message": "failed to read request body"}})
			return
		}
		if len(strings.TrimSpace(string(raw))) > 0 {
			if err := json.Unmarshal(raw, &req); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"code": "invalid_request", "message": "malformed JSON request body"}})
				return
			}
		}
	}

	var userID, anonID string
	if claims, ok := verify.ClaimsFromContext(c.Request.Context()); ok && claims.IsUser() {
		userID = claims.UserID
	} else {
		anonID = strings.TrimSpace(c.GetHeader("X-Anonymous-Id"))
		if anonID == "" {
			anonID = strings.TrimSpace(c.GetHeader(uiclient.HeaderAnonymousID))
		}
		if anonID == "" {
			anonID = strings.TrimSpace(req.AnonymousID)
		}
		if anonID != "" {
			valid, err := behavior.ValidateVisitorToken(anonID)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"code": "invalid_request", "message": "invalid anonymous_id"}})
				return
			}
			anonID = valid
		}
	}

	forcedChildren := []*catalog.Filter{
		{KindIn: []string{kindPost}},
		{FacetEq: &catalog.FacetEq{Key: "language", Value: "en"}},
	}
	if slug := strings.ToLower(strings.TrimSpace(req.ChannelSlug)); slug != "" {
		forcedChildren = append(forcedChildren, &catalog.Filter{
			FacetEq: &catalog.FacetEq{Key: "channel_slug", Value: slug},
		})
	}
	forcedFilters := &catalog.Filter{And: forcedChildren}

	now := time.Now().UTC()
	exp := now.Add(discoveryTokenTTL)
	tok, err := s.ui.signer.Sign(c.Request.Context(), querytoken.Claims{
		Scope:         s.ui.scope,
		System:        catalogSystem,
		UserID:        userID,
		AnonymousID:   anonID,
		ForcedFilters: forcedFilters,
		AllowedEndpoints: []string{
			querytoken.EndpointSearch,
			querytoken.EndpointRecommend,
			querytoken.EndpointRankings,
			querytoken.EndpointSimilar,
		},
		IssuedAt:  now.Unix(),
		ExpiresAt: exp.Unix(),
	})
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"code": "invalid_request", "message": err.Error()}})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"token":      tok,
		"expires_at": exp.Format(time.RFC3339),
		"base_url":   s.ui.discoveryBaseURL(),
	})
}

// --- Catalog Sync (ContentKit -> User Intelligence) ---

type catalogSyncArgs struct{}

func (catalogSyncArgs) Kind() string { return "onlydemo_catalog_sync" }
func (catalogSyncArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:       "onlydemo_catalog_sync",
		MaxAttempts: 1,
		UniqueOpts: river.UniqueOpts{
			ByState: []rivertype.JobState{
				rivertype.JobStateAvailable,
				rivertype.JobStatePending,
				rivertype.JobStateRunning,
				rivertype.JobStateRetryable,
				rivertype.JobStateScheduled,
			},
		},
	}
}

type catalogSyncWorker struct {
	river.WorkerDefaults[catalogSyncArgs]
	srv *server
}

func (w *catalogSyncWorker) Work(ctx context.Context, _ *river.Job[catalogSyncArgs]) error {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	return w.srv.syncCatalogOnce(ctx)
}

func catalogSync(srv *server) riverkit.Contribution {
	return riverkit.NewContribution("onlydemo-catalog-sync", func(_ context.Context, c *river.Config) error {
		if c.Workers == nil {
			c.Workers = river.NewWorkers()
		}
		if c.Queues == nil {
			c.Queues = map[string]river.QueueConfig{}
		}
		c.Queues["onlydemo_catalog_sync"] = river.QueueConfig{MaxWorkers: 1}
		river.AddWorker(c.Workers, &catalogSyncWorker{srv: srv})
		c.PeriodicJobs = append(c.PeriodicJobs, riverkit.NewPeriodicJob(
			c,
			5*time.Second,
			func() (river.JobArgs, *river.InsertOpts) { return catalogSyncArgs{}, nil },
			&river.PeriodicJobOpts{ID: "onlydemo-catalog-sync", RunOnStart: true},
		))
		return nil
	}, nil, nil)
}

type catalogAction int

const (
	catalogActionNone catalogAction = iota
	catalogActionUpsert
	catalogActionUnpublish
	catalogActionDelete
)

// syncCatalogOnce advances the ContentKit -> User Intelligence catalog mirror
// once. On initial startup or an expired cursor it runs a full bulk backfill of
// published posts; otherwise it tails ContentKit's committed event stream.
func (s *server) syncCatalogOnce(ctx context.Context) error {
	if s.pool == nil || s.content == nil || s.ui == nil || s.ui.client == nil {
		return nil
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	table := pgx.Identifier{s.riverSchema, "onlydemo_auth_cursor"}.Sanitize()
	var cursor string
	if err := tx.QueryRow(ctx, "SELECT cursor FROM "+table+" WHERE name=$1 FOR UPDATE", catalogSyncCursorName).Scan(&cursor); err != nil {
		return fmt.Errorf("lock catalog sync cursor: %w", err)
	}

	reader := s.content.Client().EventReader()
	resync := cursor == ""
	if !resync {
		nextCursor, expired, err := s.syncCatalogIncremental(ctx, reader, cursor)
		if err != nil {
			return err
		}
		if expired {
			resync = true
		} else {
			cursor = nextCursor
		}
	}

	if resync {
		tailCursor, err := drainEventCursor(ctx, reader)
		if err != nil {
			return err
		}
		if err := s.backfillCatalogPosts(ctx); err != nil {
			return err
		}
		cursor = tailCursor
	}

	if _, err := tx.Exec(ctx, "UPDATE "+table+" SET cursor=$1 WHERE name=$2", cursor, catalogSyncCursorName); err != nil {
		return fmt.Errorf("update catalog sync cursor: %w", err)
	}
	return tx.Commit(ctx)
}

func drainEventCursor(ctx context.Context, reader eventlog.Reader) (string, error) {
	cursor := ""
	for range 50 {
		page, err := reader.ListEvents(ctx, eventlog.Query{After: cursor, Limit: 500})
		if err != nil {
			return "", fmt.Errorf("read contentkit events for backfill cursor: %w", err)
		}
		if page.NextCursor != "" {
			cursor = page.NextCursor
		}
		if !page.HasMore {
			break
		}
	}
	return cursor, nil
}

func (s *server) syncCatalogIncremental(ctx context.Context, reader eventlog.Reader, startCursor string) (string, bool, error) {
	cursor := startCursor
	actions := map[string]catalogAction{}
	order := []string{}
	recordAction := func(id string, act catalogAction) {
		if id == "" || act == catalogActionNone {
			return
		}
		if _, seen := actions[id]; !seen {
			order = append(order, id)
		}
		actions[id] = act
	}

	for range 20 {
		page, err := reader.ListEvents(ctx, eventlog.Query{After: cursor, Limit: 200})
		if err != nil {
			if errors.Is(err, eventlog.ErrExpiredCursor) || errors.Is(err, eventlog.ErrInvalidCursor) {
				return "", true, nil
			}
			return "", false, fmt.Errorf("read contentkit events: %w", err)
		}
		for _, ev := range page.Events {
			if ev.Subject.Type != kindPost || ev.Subject.ID == "" {
				continue
			}
			switch ev.Type {
			case ckcatalog.EventContentPublished,
				ckcatalog.EventContentUpdated,
				ckcatalog.EventContentRestored,
				ckcatalog.EventVersionPublished,
				ckcatalog.EventVersionUpdated,
				ckcatalog.EventPublicationCompleted,
				ckcatalog.EventAudienceReleased,
				ckcatalog.EventVersionDeleted,
				ckcatalog.EventVersionPurged:
				recordAction(ev.Subject.ID, catalogActionUpsert)
			case ckcatalog.EventContentUnpublished:
				recordAction(ev.Subject.ID, catalogActionUnpublish)
			case ckcatalog.EventContentDeleted, ckcatalog.EventContentPurged:
				recordAction(ev.Subject.ID, catalogActionDelete)
			}
		}
		if page.NextCursor != "" {
			cursor = page.NextCursor
		}
		if !page.HasMore {
			break
		}
	}

	var upsertIDs []string
	var unpublishRefs []catalog.DeleteRef
	var deleteRefs []catalog.DeleteRef
	for _, id := range order {
		switch actions[id] {
		case catalogActionUpsert:
			upsertIDs = append(upsertIDs, id)
		case catalogActionUnpublish:
			unpublishRefs = append(unpublishRefs, catalog.DeleteRef{System: catalogSystem, Type: kindPost, ID: id})
		case catalogActionDelete:
			deleteRefs = append(deleteRefs, catalog.DeleteRef{System: catalogSystem, Type: kindPost, ID: id})
		}
	}

	if len(upsertIDs) > 0 {
		missing, err := s.upsertCatalogPostIDs(ctx, upsertIDs)
		if err != nil {
			return "", false, err
		}
		for _, id := range missing {
			unpublishRefs = append(unpublishRefs, catalog.DeleteRef{System: catalogSystem, Type: kindPost, ID: id})
		}
	}
	if len(unpublishRefs) > 0 {
		if _, err := s.ui.client.UnpublishCatalogItems(ctx, unpublishRefs...); err != nil {
			return "", false, fmt.Errorf("unpublish catalog items: %w", err)
		}
	}
	if len(deleteRefs) > 0 {
		if _, err := s.ui.client.DeleteCatalogItems(ctx, deleteRefs...); err != nil {
			return "", false, fmt.Errorf("delete catalog items: %w", err)
		}
	}
	return cursor, false, nil
}

func (s *server) backfillCatalogPosts(ctx context.Context) error {
	cursor := ""
	for {
		page, err := s.content.ExportCatalogPage(ctx, contentkit.ExportCatalogQuery{
			After: cursor,
			Limit: catalogSyncBatchSize,
			Kinds: []string{kindPost},
		})
		if err != nil {
			return fmt.Errorf("export published posts for backfill: %w", err)
		}
		if len(page.Items) > 0 {
			items := make([]catalog.Item, 0, len(page.Items))
			for _, c := range page.Items {
				items = append(items, projectPostCatalogItem(c))
			}
			res, err := s.ui.client.UpsertCatalogItems(ctx, items...)
			if err != nil {
				return fmt.Errorf("upsert backfilled catalog items: %w", err)
			}
			if len(res.Rejected) > 0 {
				return fmt.Errorf("catalog backfill rejected %d item(s): %s", len(res.Rejected), res.Rejected[0].Message)
			}
		}
		if !page.HasMore || page.NextCursor == "" {
			return nil
		}
		cursor = page.NextCursor
	}
}

// upsertCatalogPostIDs hydrates requested posts via ContentKit's ExportCatalogByIDs,
// projects strictly public, non-sensitive display cards (never reading paywalled
// bodies or private media URLs), upserts live posts into User Intelligence, and
// returns any ids that are no longer published and live.
func (s *server) upsertCatalogPostIDs(ctx context.Context, ids []string) ([]string, error) {
	var missing []string
	for start := 0; start < len(ids); start += catalogSyncBatchSize {
		end := min(start+catalogSyncBatchSize, len(ids))
		batch := ids[start:end]
		contents, err := s.content.ExportCatalogByIDs(ctx, batch)
		if err != nil {
			return nil, fmt.Errorf("export catalog posts: %w", err)
		}
		found := make(map[string]struct{}, len(contents))
		items := make([]catalog.Item, 0, len(contents))
		for _, c := range contents {
			if c.Kind != kindPost || c.State != "published" || !c.Live || c.DeletedAt != nil {
				continue
			}
			found[c.ID] = struct{}{}
			items = append(items, projectPostCatalogItem(c))
		}
		if len(items) > 0 {
			res, err := s.ui.client.UpsertCatalogItems(ctx, items...)
			if err != nil {
				return nil, fmt.Errorf("upsert catalog items: %w", err)
			}
			if len(res.Rejected) > 0 {
				return nil, fmt.Errorf("catalog upsert rejected %d item(s): %s", len(res.Rejected), res.Rejected[0].Message)
			}
		}
		for _, id := range batch {
			if _, ok := found[id]; !ok {
				missing = append(missing, id)
			}
		}
	}
	return missing, nil
}

// projectPostCatalogItem builds a User Intelligence catalog.Item with generic
// facets and a strictly public, non-sensitive display card (zero private media
// URLs or paywalled bodies).
func projectPostCatalogItem(c ckcatalog.Content) catalog.Item {
	lang := strings.ToLower(strings.TrimSpace(c.Language))
	if lang == "" {
		lang = "en"
	}
	accessLevel := strings.ToLower(strings.TrimSpace(string(c.Access.Level)))
	if accessLevel == "" {
		accessLevel = "public"
	}
	// Never read c.Body for non-public posts: Description is the public teaser,
	// and Body is only excerpted when the post itself is public.
	excerpt := strings.TrimSpace(c.Description)
	if excerpt == "" && accessLevel == "public" {
		excerpt = publicExcerpt(c.Body, 300)
	}

	facets := map[string][]string{
		"kind":         {kindPost},
		"language":     {lang},
		"access_level": {accessLevel},
	}
	var creators []string
	if c.Channel != nil {
		if id := strings.TrimSpace(c.Channel.ID); id != "" {
			facets["channel_id"] = []string{id}
		}
		if slug := strings.TrimSpace(c.Channel.Slug); slug != "" {
			facets["channel_slug"] = []string{slug}
			creators = []string{slug}
		}
	}

	var numericFacets map[string]float64
	if c.PublishedAt != nil && !c.PublishedAt.IsZero() {
		numericFacets = map[string]float64{
			"published_at_unix": float64(c.PublishedAt.UTC().Unix()),
		}
	}

	publicCard := map[string]any{
		"id":       c.ID,
		"kind":     c.Kind,
		"code":     c.Code,
		"path":     c.Path,
		"title":    c.Title,
		"language": lang,
		"access":   map[string]any{"level": accessLevel},
	}
	if excerpt != "" {
		publicCard["excerpt"] = excerpt
	}
	if c.PublishedAt != nil && !c.PublishedAt.IsZero() {
		publicCard["published_at"] = c.PublishedAt.UTC().Format(time.RFC3339)
	}
	if c.Cover != nil && len(c.Cover.Renditions) > 0 {
		if cover, ok := toPublicJSON(c.Cover.Renditions); ok {
			publicCard["cover"] = cover
		}
	}
	if c.Channel != nil {
		ch := map[string]any{
			"id":   c.Channel.ID,
			"slug": c.Channel.Slug,
			"name": c.Channel.Name,
		}
		if c.Channel.Path != "" {
			ch["path"] = c.Channel.Path
		}
		if c.Channel.Avatar != nil {
			if avatar, ok := toPublicJSON(c.Channel.Avatar); ok {
				ch["avatar"] = avatar
			}
		}
		publicCard["channel"] = ch
	}

	title := strings.TrimSpace(c.Title)
	if title == "" {
		title = c.ID
	}

	return catalog.Item{
		System:        catalogSystem,
		Type:          kindPost,
		ID:            c.ID,
		Title:         title,
		Description:   excerpt,
		Creators:      creators,
		Language:      lang,
		Facets:        facets,
		NumericFacets: numericFacets,
		Card:          publicCard,
		PublishedAt:   c.PublishedAt,
		Active:        true,
	}
}

func publicExcerpt(body string, maxRunes int) string {
	s := strings.Join(strings.Fields(body), " ")
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return strings.TrimSpace(string(runes[:maxRunes]))
}

func toPublicJSON(v any) (any, bool) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, false
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, false
	}
	return out, true
}
