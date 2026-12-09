package main

import (
	"context"
	"testing"

	"github.com/google/uuid"
	hnotify "github.com/open-rails/helpers/notify"
	"github.com/open-rails/openrails/billing"
)

func TestBillingAccountsFailClosedBeforeBinding(t *testing.T) {
	var accounts billingAccounts
	ctx := context.Background()
	if _, err := accounts.Get(ctx, []string{uuid.NewString()}); err == nil {
		t.Fatal("unbound account directory returned success")
	}
	if _, err := accounts.Search(ctx, "someone", 10); err == nil {
		t.Fatal("unbound account search returned success")
	}
	if err := accounts.Publish(ctx, []hnotify.Publication{{RecipientID: uuid.NewString()}}); err == nil {
		t.Fatal("unbound publication silently succeeded")
	}
	if err := accounts.Withdraw(ctx, []hnotify.Withdrawal{{RecipientID: uuid.NewString()}}); err == nil {
		t.Fatal("unbound withdrawal silently succeeded")
	}
	if ch := accounts.Channel(billing.MerchantID(uuid.New())); ch != nil {
		t.Fatalf("unbound notification channel admitted merchant: %+v", ch)
	}
}
