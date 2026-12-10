package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/iam"
	hnotify "github.com/open-rails/helpers/notify"
	"github.com/open-rails/user-intelligence/behavior"
	"github.com/open-rails/user-intelligence/catalog"
	uiclient "github.com/open-rails/user-intelligence/client"
	"github.com/open-rails/user-intelligence/notify"
	notifypg "github.com/open-rails/user-intelligence/notify/postgres"
	"github.com/open-rails/user-intelligence/profiles"
	"github.com/open-rails/user-intelligence/querytoken"
	"github.com/open-rails/user-intelligence/recommend"
)

func TestUserIntelligenceDiscovery(t *testing.T) {
	h := newHarness(t, harnessOptions{})

	// 1. Create creators, channels, and posts across access levels, then sync
	//    deterministically into User Intelligence's catalog with generic facets
	//    and strictly public display cards.
	chef := h.register("chefmarco", "127.0.0.41")
	chefChannel := chef.channel("chefmarco", "Chef Marco")
	publicPostID, _ := chef.post(chefChannel, "Five knife skills everyone needs", "Julienne, brunoise, chiffonade, tourne and the rock chop.", nil)
	membersPostID, _ := chef.post(chefChannel, "My Sunday ragu", "secret-members-only-ragu-body", postRule("membership", chefChannel))
	ppvPostID, _ := chef.post(chefChannel, "Fresh pasta masterclass", "secret-ppv-pasta-body", postRule("ppv", chefChannel))
	tempPostID, _ := chef.post(chefChannel, "Temporary kitchen note", "To be deleted right away.", nil)

	luna := h.register("lunarose", "127.0.0.42")
	lunaChannel := luna.channel("lunarose", "Luna Rose")
	lunaPostID, _ := luna.post(lunaChannel, "Golden hour studio guide", "Natural light tips for studio portraits.", nil)

	if err := h.srv.syncCatalogOnce(h.ctx); err != nil {
		t.Fatalf("initial syncCatalogOnce: %v", err)
	}

	// Verify synced catalog items carry facets, numeric_facets, and public cards
	// with zero leaked paywalled bodies.
	pubItem, err := h.srv.ui.engine.Catalog().Get(h.ctx, h.srv.ui.scope, catalogSystem, kindPost, publicPostID)
	if err != nil {
		t.Fatalf("get synced public post: %v", err)
	}
	if !pubItem.Active || pubItem.Title != "Five knife skills everyone needs" {
		t.Fatalf("unexpected synced public item: %+v", pubItem)
	}
	if got := pubItem.Facets["access_level"]; len(got) != 1 || got[0] != "public" {
		t.Fatalf("public item access_level facet = %v, want [public]", got)
	}
	if got := pubItem.Facets["channel_slug"]; len(got) != 1 || got[0] != "chefmarco" {
		t.Fatalf("public item channel_slug facet = %v, want [chefmarco]", got)
	}
	if got := pubItem.Facets["language"]; len(got) != 1 || got[0] != "en" {
		t.Fatalf("public item language facet = %v, want [en]", got)
	}
	if pubItem.NumericFacets["published_at_unix"] <= 0 {
		t.Fatalf("expected positive published_at_unix numeric facet, got %+v", pubItem.NumericFacets)
	}
	if pubItem.Card["title"] != "Five knife skills everyone needs" || pubItem.Card["path"] == "" {
		t.Fatalf("public card missing display fields: %+v", pubItem.Card)
	}

	membersItem, err := h.srv.ui.engine.Catalog().Get(h.ctx, h.srv.ui.scope, catalogSystem, kindPost, membersPostID)
	if err != nil {
		t.Fatalf("get synced members post: %v", err)
	}
	if got := membersItem.Facets["access_level"]; len(got) != 1 || got[0] != "group" {
		t.Fatalf("members item access_level facet = %v, want [group]", got)
	}
	membersCardJSON, _ := json.Marshal(membersItem.Card)
	if strings.Contains(string(membersCardJSON), "secret-members-only-ragu-body") || strings.Contains(membersItem.Description, "secret-members-only-ragu-body") {
		t.Fatalf("members-only post leaked private body into public catalog card/description")
	}

	ppvItem, err := h.srv.ui.engine.Catalog().Get(h.ctx, h.srv.ui.scope, catalogSystem, kindPost, ppvPostID)
	if err != nil {
		t.Fatalf("get synced ppv post: %v", err)
	}
	if got := ppvItem.Facets["access_level"]; len(got) != 1 || got[0] != "ppv" {
		t.Fatalf("ppv item access_level facet = %v, want [ppv]", got)
	}
	ppvCardJSON, _ := json.Marshal(ppvItem.Card)
	if strings.Contains(string(ppvCardJSON), "secret-ppv-pasta-body") || strings.Contains(ppvItem.Description, "secret-ppv-pasta-body") {
		t.Fatalf("ppv post leaked private body into public catalog card/description")
	}

	// Incremental removal: removing tempPost's version unpublishes it on the next sync.
	chef.removePost(tempPostID)
	if err := h.srv.syncCatalogOnce(h.ctx); err != nil {
		t.Fatalf("incremental syncCatalogOnce after removePost: %v", err)
	}

	// 2. Anonymous browser telemetry -> sign in -> AuthKit profile sync -> /identify stitching.
	anonID := "anon_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	anon := h.anonymous("127.0.0.43")
	anon.call("POST", "/api/v1/events", map[string]any{
		"event":        "content_viewed",
		"anonymous_id": anonID,
		"subject": map[string]any{
			"system": catalogSystem,
			"type":   kindPost,
			"id":     publicPostID,
		},
		"surface":    "search",
		"request_id": "req_discovery_test",
		"position":   1,
	}, "", http.StatusAccepted)

	fan := h.register("discoveryfan", "127.0.0.44")
	if err := h.srv.syncAccountEventsOnce(h.ctx); err != nil {
		t.Fatalf("syncAccountEventsOnce: %v", err)
	}
	prof, err := h.srv.ui.client.GetProfile(h.ctx, fan.id)
	if err != nil {
		t.Fatalf("expected AuthKit profile synced for fan: %v", err)
	}
	if prof.Traits["username"] != "discoveryfan" || prof.Traits["account_status"] != "active" {
		t.Fatalf("unexpected synced AuthKit profile traits: %+v", prof.Traits)
	}
	if _, hasRawEmail := prof.Traits["email"]; hasRawEmail {
		t.Fatalf("raw email leaked into User Intelligence profile traits: %+v", prof.Traits)
	}

	fan.call("POST", "/api/v1/identify", map[string]any{"anonymous_id": anonID}, "", http.StatusNoContent)

	evPage, err := h.srv.ui.client.ListEvents(h.ctx, behavior.ListEventsOptions{UserID: fan.id, Limit: 20})
	if err != nil {
		t.Fatalf("ListEvents after identify: %v", err)
	}
	foundStitched := false
	for _, ev := range evPage.Items {
		if ev.Event == behavior.KindContentViewed && ev.Subject != nil && ev.Subject.ID == publicPostID {
			foundStitched = true
			break
		}
	}
	if !foundStitched {
		t.Fatalf("anonymous content_viewed event was not stitched to fan %s: %+v", fan.id, evPage.Items)
	}

	// 3. Mint signed uiqt_ query token and exercise /api/v1/intelligence/search
	//    (exact, typo/fuzzy, facet filter) & /recommend + security enforcement.
	tokRes, tokRaw := fan.do("POST", "/api/v1/discovery/token", map[string]any{}, "")
	if tokRes.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v1/discovery/token = %d: %s", tokRes.StatusCode, tokRaw)
	}
	if cc := tokRes.Header.Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("discovery token Cache-Control = %q, want no-store", cc)
	}
	var tokenResp struct {
		Token     string `json:"token"`
		ExpiresAt string `json:"expires_at"`
		BaseURL   string `json:"base_url"`
	}
	if err := json.Unmarshal(tokRaw, &tokenResp); err != nil {
		t.Fatalf("decode discovery token response: %v", err)
	}
	if !strings.HasPrefix(tokenResp.Token, querytoken.Prefix) || tokenResp.BaseURL != "/api/v1/intelligence" || tokenResp.ExpiresAt == "" {
		t.Fatalf("unexpected discovery token response: %+v", tokenResp)
	}

	callDiscovery := func(token, endpoint string, body any) (*http.Response, []byte) {
		t.Helper()
		payload, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(h.ctx, http.MethodPost, h.base+tokenResp.BaseURL+endpoint, bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(res.Body)
		res.Body.Close()
		return res, raw
	}

	// Exact search returns matching public card directly.
	res, raw := callDiscovery(tokenResp.Token, "/search", map[string]any{"query": "knife skills", "limit": 10})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("POST /intelligence/search = %d: %s", res.StatusCode, raw)
	}
	var searchRes recommend.SearchResult
	if err := json.Unmarshal(raw, &searchRes); err != nil {
		t.Fatalf("decode search result: %v", err)
	}
	if searchRes.RequestID == "" || len(searchRes.Items) == 0 || searchRes.Items[0].ID != publicPostID {
		t.Fatalf("expected public knife post in search hits, got: %+v", searchRes)
	}
	if searchRes.Items[0].Card["title"] != "Five knife skills everyone needs" {
		t.Fatalf("search hit missing card payload: %+v", searchRes.Items[0])
	}

	// Removed post must not appear in search.
	res, raw = callDiscovery(tokenResp.Token, "/search", map[string]any{"query": "Temporary kitchen note", "limit": 10})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("POST /intelligence/search deleted = %d: %s", res.StatusCode, raw)
	}
	var deletedSearch recommend.SearchResult
	if err := json.Unmarshal(raw, &deletedSearch); err != nil {
		t.Fatal(err)
	}
	for _, it := range deletedSearch.Items {
		if it.ID == tempPostID {
			t.Fatalf("deleted post still returned by discovery search: %+v", it)
		}
	}

	// Typo/fuzzy search via pg_trgm/PGroonga matches "Fresh pasta masterclass".
	res, raw = callDiscovery(tokenResp.Token, "/search", map[string]any{"query": "masterclas", "limit": 10})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("POST /intelligence/search fuzzy = %d: %s", res.StatusCode, raw)
	}
	var fuzzyRes recommend.SearchResult
	if err := json.Unmarshal(raw, &fuzzyRes); err != nil {
		t.Fatal(err)
	}
	foundFuzzy := false
	for _, it := range fuzzyRes.Items {
		if it.ID == ppvPostID {
			foundFuzzy = true
			break
		}
	}
	if !foundFuzzy {
		t.Fatalf("expected typo query 'masterclas' to match ppv post %s, got %+v", ppvPostID, fuzzyRes.Items)
	}

	// Generic facet filter (access_level=public) excludes locked posts.
	res, raw = callDiscovery(tokenResp.Token, "/search", map[string]any{
		"query":  "pasta",
		"filter": map[string]any{"facet_eq": map[string]any{"key": "access_level", "value": "public"}},
		"limit":  10,
	})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("POST /intelligence/search facet = %d: %s", res.StatusCode, raw)
	}
	var facetRes recommend.SearchResult
	if err := json.Unmarshal(raw, &facetRes); err != nil {
		t.Fatal(err)
	}
	for _, it := range facetRes.Items {
		if it.ID == ppvPostID {
			t.Fatalf("access_level=public filter returned ppv post: %+v", it)
		}
	}

	// Recommendations return ranked items with public cards.
	res, raw = callDiscovery(tokenResp.Token, "/recommend", map[string]any{"limit": 10})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("POST /intelligence/recommend = %d: %s", res.StatusCode, raw)
	}
	var recRes recommend.RecommendResult
	if err := json.Unmarshal(raw, &recRes); err != nil {
		t.Fatal(err)
	}
	if len(recRes.Items) < 2 {
		t.Fatalf("expected ranked recommendations, got %+v", recRes)
	}
	foundLuna := false
	for _, it := range recRes.Items {
		if it.Card == nil || it.Card["title"] == "" || it.Card["path"] == "" {
			t.Fatalf("recommended item missing public card: %+v", it)
		}
		if it.ID == lunaPostID {
			foundLuna = true
		}
	}
	if !foundLuna {
		t.Fatalf("expected Luna's post %s in recommendations, got %+v", lunaPostID, recRes.Items)
	}

	// Security: tampered token is rejected with 401.
	tampered := tokenResp.Token[:len(tokenResp.Token)-1]
	if tokenResp.Token[len(tokenResp.Token)-1] == 'a' {
		tampered += "b"
	} else {
		tampered += "a"
	}
	res, _ = callDiscovery(tampered, "/search", map[string]any{"query": "knife", "limit": 5})
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("tampered query token = %d, want 401", res.StatusCode)
	}

	// Security: spoofed user_id in request body is rejected with 403.
	res, _ = callDiscovery(tokenResp.Token, "/search", map[string]any{
		"query":   "knife",
		"user_id": chef.id,
		"limit":   5,
	})
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("spoofed user_id with signed query token = %d, want 403", res.StatusCode)
	}

	// Security: forced_filters (kind_in=["post"] AND language="en") cannot be bypassed.
	if _, err := h.srv.ui.client.UpsertCatalogItems(h.ctx,
		catalog.Item{
			System:   catalogSystem,
			Type:     "secret_note",
			ID:       "hidden-secret-1",
			Title:    "Knife skills secret bypass",
			Language: "en",
			Facets:   map[string][]string{"kind": {"secret_note"}, "language": {"en"}},
			Active:   true,
		},
		catalog.Item{
			System:   catalogSystem,
			Type:     kindPost,
			ID:       "french-post-1",
			Title:    "Knife skills francais",
			Language: "fr",
			Facets:   map[string][]string{"kind": {kindPost}, "language": {"fr"}},
			Active:   true,
		},
	); err != nil {
		t.Fatalf("upsert bypass probe items: %v", err)
	}
	for _, attempt := range []map[string]any{
		{"query": "Knife skills secret bypass", "filter": map[string]any{"kind_in": []string{"secret_note"}}, "limit": 10},
		{"query": "Knife skills francais", "filter": map[string]any{"facet_eq": map[string]any{"key": "language", "value": "fr"}}, "limit": 10},
	} {
		res, raw = callDiscovery(tokenResp.Token, "/search", attempt)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("bypass probe %v = %d: %s", attempt, res.StatusCode, raw)
		}
		var probeRes recommend.SearchResult
		if err := json.Unmarshal(raw, &probeRes); err != nil {
			t.Fatal(err)
		}
		if len(probeRes.Items) != 0 {
			t.Fatalf("forced_filters bypassed for %v: got %+v", attempt, probeRes.Items)
		}
	}

	// 4. Users().Purge atomically erases profiles, behavior, visitor links, and
	//    inbox notifications.
	pub, err := h.srv.crm.Publisher("contentkit")
	if err != nil {
		t.Fatal(err)
	}
	if err := pub.Publish(h.ctx, []hnotify.Publication{{
		RecipientID: fan.id,
		ID:          "comment:reply:1",
		Sequence:    1,
		Kind:        "comment.reply",
		CreatedAt:   time.Now().UTC(),
	}}); err != nil {
		t.Fatalf("publish fan notification: %v", err)
	}
	notifyStore, err := notifypg.New(h.pool, notifypg.Config{
		Schema: crmSchema(h.cfg),
		Scope:  h.srv.ui.scope,
		AppID:  h.cfg.ContentScope.AppID.String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	recipient := notify.Recipient{Audience: notify.AudienceUser, ID: fan.id}
	if page, err := notifyStore.List(h.ctx, recipient, notify.ListOptions{}); err != nil || len(page.Items) != 1 {
		t.Fatalf("expected 1 notification before purge: %+v %v", page, err)
	}

	results, err := h.srv.auth.client.Users().Purge(h.ctx, []string{fan.id})
	if err != nil || len(results) != 1 || results[0].Err != nil {
		t.Fatalf("Purge fan failed: %+v %v", results, err)
	}
	eventually(t, "fan account purge finishes", func() bool {
		_, err := h.srv.auth.client.Users().GetIncludingDeleted(h.ctx, iam.UserByID(fan.id))
		return errors.Is(err, iam.ErrUserNotFound)
	})

	erasedProf, err := h.srv.ui.client.GetProfile(h.ctx, fan.id)
	if err != nil {
		t.Fatalf("get erased fan profile tombstone: %v", err)
	}
	if erasedProf.ErasedAt == nil || len(erasedProf.Traits) != 0 {
		t.Fatalf("expected erased fan profile tombstone with empty traits, got %+v", erasedProf)
	}
	if _, err := h.srv.ui.client.UpsertProfile(h.ctx, uiclient.ProfileUpsert{
		UserID: fan.id,
		Traits: map[string]any{"username": "revived"},
	}); !errors.Is(err, profiles.ErrErased) {
		t.Fatalf("expected ErrErased fence on profile upsert after purge, got %v", err)
	}
	if afterEvents, err := h.srv.ui.client.ListEvents(h.ctx, behavior.ListEventsOptions{UserID: fan.id, Limit: 20}); err != nil || len(afterEvents.Items) != 0 {
		t.Fatalf("expected fan behavior events erased after purge, got %+v %v", afterEvents, err)
	}
	var linkCount int
	linksTable := pgx.Identifier{crmSchema(h.cfg), "behavior_visitor_links"}.Sanitize()
	if err := h.pool.QueryRow(h.ctx, "SELECT count(*) FROM "+linksTable+" WHERE scope=$1 AND user_id=$2::uuid", h.srv.ui.scope, fan.id).Scan(&linkCount); err != nil {
		t.Fatalf("query behavior_visitor_links: %v", err)
	}
	if linkCount != 0 {
		t.Fatalf("expected 0 behavior_visitor_links after purge, got %d", linkCount)
	}
	if page, err := notifyStore.List(h.ctx, recipient, notify.ListOptions{}); err != nil || len(page.Items) != 0 {
		t.Fatalf("expected 0 inbox notifications after purge, got %+v %v", page, err)
	}
	if err := notifyStore.SetMarketing(h.ctx, fan.id, true); !errors.Is(err, notify.ErrRecipientErased) {
		t.Fatalf("expected ErrRecipientErased fence after purge, got %v", err)
	}
}
