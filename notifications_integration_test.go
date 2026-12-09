package main

import (
	"testing"

	"github.com/open-rails/helpers/eventlog"
	hnotify "github.com/open-rails/helpers/notify"
	"github.com/open-rails/user-intelligence/inbox"
	"github.com/open-rails/user-intelligence/notify"
)

// assertBillingNotices follows real sandbox billing facts into User Intelligence's
// authenticated inbox, then proves the local receipt survives replay and reload.
func (h *harness) assertBillingNotices(t *testing.T, buyer, other peer) {
	t.Helper()
	source, err := h.srv.billing.client.Events().ListEvents(h.ctx, eventlog.Query{Limit: 100})
	if err != nil || len(source.Events) == 0 {
		t.Fatalf("source events: %v %v", source, err)
	}
	inboxPath := "/api/v1/me/notifications"
	var page inbox.Page
	eventually(t, "transactional billing notice", func() bool {
		decode(t, buyer.call("GET", inboxPath, nil, "", 200), &page)
		for _, item := range page.Items {
			if item.ActionRequested {
				return true
			}
		}
		return false
	})
	after, err := h.srv.billing.client.Events().ListEvents(h.ctx, eventlog.Query{Limit: 100})
	if err != nil || len(after.Events) < len(source.Events) {
		t.Fatalf("inbox consumed source history: %v %v", after, err)
	}
	var actionable *inbox.Notification
	for i := range page.Items {
		item := &page.Items[i]
		if item.Kind == "one_off_purchase_completed" || item.Kind == "premium_renewed" {
			t.Fatalf("optional receipt delivered by default: %s", item.Kind)
		}
		if item.ActionRequested {
			actionable = item
		}
	}
	if actionable == nil {
		t.Fatalf("declined renewal produced no actionable notice: %+v", page.Items)
	}
	if actionable.Status != notify.StatusNotice {
		t.Fatalf("historical request became local workflow: %+v", actionable)
	}
	if actionable.Origin.System != "openrails:onlydemo" || actionable.Origin.Scope != h.srv.billing.client.MerchantID().String() {
		t.Fatalf("unverified origin mapping: %+v", actionable)
	}
	path := "/api/v1/me/notifications/" + actionable.ID
	other.call("PUT", path+"/read", nil, "", 404)
	h.anonymous("127.0.0.19").call("GET", inboxPath, nil, "", 401)
	buyer.call("PUT", path+"/read", nil, "", 200)
	var archived inbox.Notification
	decode(t, buyer.call("PUT", path+"/dismiss", nil, "", 200), &archived)
	store, err := h.srv.crm.Inbox().Store(h.srv.crm.Scope())
	if err != nil {
		t.Fatal(err)
	}
	stored, err := store.Get(h.ctx, notify.Recipient{Audience: notify.AudienceUser, ID: buyer.id}, actionable.ID)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := h.srv.crm.Publisher("openrails")
	if err != nil {
		t.Fatal(err)
	}
	publication := hnotify.Publication{
		RecipientID:     buyer.id,
		ID:              actionable.Origin.ID,
		Sequence:        stored.ProducerSequence,
		Kind:            actionable.Kind,
		Data:            actionable.Data,
		CreatedAt:       actionable.CreatedAt,
		ActionRequested: actionable.ActionRequested,
		Severity:        actionable.Severity,
	}
	if err := pub.Publish(h.ctx, []hnotify.Publication{publication}); err != nil {
		t.Fatal(err)
	}
	replayed, err := store.Get(h.ctx, notify.Recipient{Audience: notify.AudienceUser, ID: buyer.id}, actionable.ID)
	if err != nil || replayed.Revision != archived.Revision || replayed.ReadAt == nil || replayed.DismissedAt == nil {
		t.Fatalf("replay changed local receipt: %+v %v", replayed, err)
	}
	var restoredPage inbox.Page
	decode(t, buyer.call("GET", inboxPath+"?dismissed=true", nil, "", 200), &restoredPage)
	if len(restoredPage.Items) != 1 || restoredPage.Items[0].ID != actionable.ID || restoredPage.Items[0].ReadAt == nil {
		t.Fatalf("reload lost archive/read receipt: %+v", restoredPage)
	}
	buyer.call("DELETE", path+"/dismiss", nil, "", 200)
	buyer.call("DELETE", path+"/read", nil, "", 200)
}
