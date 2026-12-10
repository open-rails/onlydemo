package main

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/authkit"
	"github.com/open-rails/authkit/userinfo"
	hnotify "github.com/open-rails/helpers/notify"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	uiauthkit "github.com/open-rails/user-intelligence/adapters/authkit"
	uiembedded "github.com/open-rails/user-intelligence/embedded"
	"github.com/open-rails/user-intelligence/inbox"
	"github.com/open-rails/user-intelligence/notify"
)

// newCRM builds the User Intelligence inbox/CRM runtime for OnlyDemo, admitting
// ContentKit (app-visible) and OpenRails (tenant-visible) as in-process producers.
func newCRM(cfg Config, pool *pgxpool.Pool, accounts *authkit.Client, merchant billing.MerchantID, engine *uiembedded.Engine) (*uiauthkit.CRM, error) {
	producers := []inbox.Producer{
		{
			Name:       "contentkit",
			Origin:     notify.OriginScope{System: "contentkit", Scope: cfg.ContentScope.AppID.String()},
			Visibility: notify.VisibilityApp,
		},
	}
	if !merchant.IsZero() {
		producers = append(producers, inbox.Producer{
			Name:       "openrails",
			Origin:     notify.OriginScope{System: "openrails:onlydemo", Scope: merchant.String()},
			Visibility: notify.VisibilityTenant,
		})
	}
	return uiauthkit.New(uiauthkit.Config{
		Pool:         pool,
		Schema:       crmSchema(cfg),
		Scope:        cfg.AuthTenantID.String(),
		AppID:        cfg.ContentScope.AppID.String(),
		Users:        accounts.Users(),
		Producers:    producers,
		DirectPeerIP: true,
		Engine:       engine,
	})
}

// OpenRails resolves the persisted merchant before AuthKit and User Intelligence
// can bind its exact notification origin. These two native dependencies fail
// closed during that short construction window. No worker or HTTP handler sees
// an unbound host.
type billingAccounts struct {
	current atomic.Pointer[billingAccountBinding]
}

type billingAccountBinding struct {
	directory userinfo.Lookup
	channel   *embedded.NotificationChannel
}

func (b *billingAccounts) bind(accounts *authkit.Client, crm *uiauthkit.CRM, merchant billing.MerchantID, issuer string) error {
	if merchant.IsZero() || issuer == "" {
		return errors.New("billing accounts require the resolved merchant and native issuer")
	}
	publisher, err := crm.Publisher("openrails")
	if err != nil {
		return err
	}
	b.current.Store(&billingAccountBinding{
		directory: accounts.UserInfo(),
		channel:   embedded.Notifications(publisher, merchant, issuer),
	})
	return nil
}

func (b *billingAccounts) ready() (*billingAccountBinding, error) {
	if current := b.current.Load(); current != nil {
		return current, nil
	}
	return nil, errors.New("billing account directory and notifications are not bound")
}

func (b *billingAccounts) Get(ctx context.Context, ids []string) (map[string]userinfo.User, error) {
	current, err := b.ready()
	if err != nil {
		return nil, err
	}
	return current.directory.Get(ctx, ids)
}

func (b *billingAccounts) Search(ctx context.Context, query string, limit int) ([]userinfo.User, error) {
	current, err := b.ready()
	if err != nil {
		return nil, err
	}
	return current.directory.Search(ctx, query, limit)
}

// Channel satisfies embedded.NotificationChannels, failing closed (nil) before bind
// and admitting only the bound merchant afterwards.
func (b *billingAccounts) Channel(merchant billing.MerchantID) *embedded.NotificationChannel {
	current := b.current.Load()
	if current == nil {
		return nil
	}
	return current.channel.Channel(merchant)
}

func (b *billingAccounts) Publish(ctx context.Context, publications []hnotify.Publication, tx ...pgx.Tx) error {
	current, err := b.ready()
	if err != nil {
		return err
	}
	return current.channel.Publisher.Publish(ctx, publications, tx...)
}

func (b *billingAccounts) Withdraw(ctx context.Context, withdrawals []hnotify.Withdrawal, tx ...pgx.Tx) error {
	current, err := b.ready()
	if err != nil {
		return err
	}
	return current.channel.Publisher.Withdraw(ctx, withdrawals, tx...)
}
