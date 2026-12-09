package main

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/authkit/iam"
	hnotify "github.com/open-rails/helpers/notify"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/user-intelligence/inbox"
	"github.com/open-rails/user-intelligence/notify"
	notifypg "github.com/open-rails/user-intelligence/notify/postgres"
)

func TestAccountNotifications(t *testing.T) {
	h := newHarness(t, harnessOptions{})
	user := h.register("noticeowner", "127.0.0.21")
	other := h.register("noticeother", "127.0.0.22")
	merchant := h.srv.billing.client.MerchantID()
	var accounts billingAccounts
	if err := accounts.bind(h.srv.auth.client, h.srv.crm, merchant, h.cfg.AuthIssuer); err != nil {
		t.Fatal(err)
	}

	// The channel admits only the resolved merchant and native issuer.
	ch := accounts.Channel(merchant)
	if ch == nil || ch.Merchant != merchant || len(ch.Issuers) != 1 || ch.Issuers[0] != h.cfg.AuthIssuer {
		t.Fatalf("native merchant channel refused: %+v", ch)
	}
	if foreign := accounts.Channel(billing.MerchantID(uuid.New())); foreign != nil {
		t.Fatalf("foreign merchant admitted to this inbox: %+v", foreign)
	}
	directory, err := accounts.Get(h.ctx, []string{user.id})
	if err != nil || directory[user.id].Username != user.name {
		t.Fatalf("native account directory unavailable after binding: %+v %v", directory, err)
	}

	// The billing producer delivers into the User Intelligence inbox.
	store, err := notifypg.New(h.pool, notifypg.Config{Schema: crmSchema(h.cfg), Scope: h.cfg.AuthTenantID.String(), AppID: h.cfg.ContentScope.AppID.String()})
	if err != nil {
		t.Fatal(err)
	}
	publication := hnotify.Publication{
		RecipientID:     user.id,
		ID:              "payment:current",
		Sequence:        1,
		Kind:            "payment_method_failed",
		CreatedAt:       time.Now().UTC(),
		ActionRequested: true,
	}
	if err := accounts.Publish(h.ctx, []hnotify.Publication{publication}); err != nil {
		t.Fatal(err)
	}
	recipient := notify.Recipient{Audience: notify.AudienceUser, ID: user.id}
	page, err := store.List(h.ctx, recipient, notify.ListOptions{})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("billing notice not delivered: %+v %v", page, err)
	}
	receipt := page.Items[0]
	path := "/api/v1/me/notifications/" + receipt.ID
	var own inbox.Notification
	decode(t, user.call("GET", path, nil, "", 200), &own)
	if own.ID != receipt.ID || own.Origin.System != "openrails:onlydemo" || own.Origin.Scope != merchant.String() {
		t.Fatalf("native route did not return the owner's receipt: %+v", own)
	}
	other.call("GET", path, nil, "", 404)
	other.call("PUT", path+"/read", nil, "", 404)
	h.anonymous("127.0.0.23").call("GET", "/api/v1/me/notifications", nil, "", 401)
	user.call("PUT", path+"/read", nil, "", 200)
	user.call("PUT", path+"/dismiss", nil, "", 200)
	if err := accounts.Publish(h.ctx, []hnotify.Publication{publication}); err != nil {
		t.Fatal(err)
	}
	replayed, err := store.Get(h.ctx, recipient, receipt.ID)
	if err != nil || replayed.ReadAt == nil || replayed.DismissedAt == nil {
		t.Fatalf("producer replay changed the receipt's local state: %+v %v", replayed, err)
	}

	// A tenant named tenant-<hex>: startup renames it, and a restart changes nothing.
	foreignTenant := iam.NewTenantID()
	placeholder := "tenant-" + strings.ReplaceAll(foreignTenant.String(), "-", "")
	if err := h.srv.auth.client.Tenants().Create(h.ctx, iam.Tenant{ID: foreignTenant, Slug: placeholder}); err != nil {
		t.Fatal(err)
	}
	foreignSlug := "foreign-" + foreignTenant.String()
	for range 2 {
		if err := ensureTenant(h.ctx, h.srv.auth.client, foreignTenant, foreignSlug); err != nil {
			t.Fatal(err)
		}
	}
	if named, err := h.srv.auth.client.Tenants().Get(h.ctx, foreignTenant); err != nil || named.Slug != foreignSlug {
		t.Fatalf("adopted tenant not renamed: %+v %v", named, err)
	}
	foreignAccounts, err := h.srv.auth.client.ForTenant(h.ctx, foreignTenant)
	if err != nil {
		t.Fatal(err)
	}
	foreignUser, err := foreignAccounts.Users().Create(h.ctx, iam.NewUser{Username: "foreignnotice"})
	if err != nil {
		t.Fatal(err)
	}
	foreignPublication := publication
	foreignPublication.RecipientID = foreignUser.ID
	if err := accounts.Publish(h.ctx, []hnotify.Publication{foreignPublication}); err != nil {
		t.Fatal(err)
	}
	page, err = store.List(h.ctx, notify.Recipient{Audience: notify.AudienceUser, ID: foreignUser.ID}, notify.ListOptions{})
	if err != nil || len(page.Items) != 0 {
		t.Fatalf("another tenant's account received a notice: %+v %v", page, err)
	}

	results, err := h.srv.auth.client.Users().Purge(h.ctx, []string{user.id})
	if err != nil || len(results) != 1 || results[0].Err != nil {
		t.Fatalf("account purge refused: %+v %v", results, err)
	}
	eventually(t, "account purge finishes", func() bool {
		_, err := h.srv.auth.client.Users().GetIncludingDeleted(h.ctx, iam.UserByID(user.id))
		return errors.Is(err, iam.ErrUserNotFound)
	})
	if err := accounts.Publish(h.ctx, []hnotify.Publication{publication}); err != nil {
		t.Fatal(err)
	}
	page, err = store.List(h.ctx, recipient, notify.ListOptions{})
	if err != nil || len(page.Items) != 0 {
		t.Fatalf("delayed publication revived a purged account receipt: %+v %v", page, err)
	}
	direct := notify.Input{
		Recipient:  recipient,
		Origin:     notify.Origin{System: "openrails:onlydemo", Scope: merchant.String(), ID: "payment:late"},
		Visibility: notify.VisibilityTenant,
		Kind:       "payment_method_failed",
		CreatedAt:  time.Now().UTC(),
	}
	if err := store.Apply(h.ctx, []notify.Mutation{{Input: direct, Sequence: 2}}); err != nil {
		t.Fatalf("direct apply failed: %v", err)
	}
	page, err = store.List(h.ctx, recipient, notify.ListOptions{})
	if err != nil || len(page.Items) != 0 {
		t.Fatalf("direct publisher bypassed account erasure fence: %+v %v", page, err)
	}
	if err := store.SetMarketing(h.ctx, user.id, true); !errors.Is(err, notify.ErrRecipientErased) {
		t.Fatalf("erased recipient accepted marketing opt-in: %v", err)
	}
}
