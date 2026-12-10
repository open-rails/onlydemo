package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/authkit"
	"github.com/open-rails/authkit/adapters/logsender"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/authkit/keys"
	"github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/access"
	ckauthkit "github.com/open-rails/contentkit/adapters/authkit"
	"github.com/open-rails/openrails/billing"
	uiauthkit "github.com/open-rails/user-intelligence/adapters/authkit"
	uiclient "github.com/open-rails/user-intelligence/client"
)

var (
	rbac = authkit.NewRoles()

	// ContentKit's app and tenant permissions, declared on their personas.
	appPersona      = rbac.Persona("app")
	tenantPersona   = rbac.Tenant
	appPerms        = declareAppPerms()
	tenantAvatars   = tenantPersona.Declare(ckauthkit.TenantPermission(access.AvatarsWrite))[0]

	// A channel's AuthKit group (ContentKit provisions it under ChannelScopeID)
	// holds what ContentKit checks there: content:write edits the channel's
	// posts, settings:manage the channel and host catalog, media:write its
	// images. Owners hold all; editors write posts.
	channelPersona      = rbac.Persona(kindChannel)
	channelPerms        = channelPersona.Declare(access.ChannelPermissions()...)
	channelSettingsRead = channelPersona.Permission("settings", "read")
	channelOwnerRole    = channelPersona.Owner
	channelEditorRole   = channelPersona.Role("editor", channelPerm(access.ChannelContentWrite), channelSettingsRead, channelPersona.Members.Read)

	// Site admins are ContentKit staff and run billing for customers.
	customersRead   = rbac.Root.Permission(billing.RootCustomerRead.Resource(), billing.RootCustomerRead.Action())
	customersUpdate = rbac.Root.Permission(billing.RootCustomerManage.Resource(), billing.RootCustomerManage.Action())
	adminRole       = rbac.Root.Role("admin", append([]iam.Grant{customersRead, customersUpdate, tenantAvatars},
		staffGrants(access.ContentWrite, access.ContentViewRestricted, access.EntitiesWrite, access.ChannelsWrite,
			access.CommentsModerate, access.CommentsBan, access.ModerationReview)...)...)
)

func declareAppPerms() map[access.Permission]iam.Perm {
	out := make(map[access.Permission]iam.Perm, len(access.Permissions()))
	for _, p := range access.Permissions() {
		out[p] = appPersona.Declare(ckauthkit.AppPermission(p))[0]
	}
	return out
}

func channelPerm(name string) iam.Perm {
	i := slices.IndexFunc(channelPerms, func(p iam.Perm) bool { return p.String() == name })
	return channelPerms[i]
}

func staffGrants(ps ...access.Permission) []iam.Grant {
	out := make([]iam.Grant, 0, len(ps))
	for _, p := range ps {
		if perm, ok := appPerms[p]; ok {
			out = append(out, perm)
		}
	}
	return out
}

type appAuth struct {
	client      *authkit.Client
	keyWatch    *keys.FileSource
	billing     *billingService
	content     *contentkit.Engine
	crm         *uiauthkit.CRM
	ui          *uiclient.Client
	uiRemote    bool
	profileSync func(context.Context, iam.Event) error
}

func (a *appAuth) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.client.Close(ctx); err != nil {
		log.Printf("close AuthKit: %v", err)
	}
	if a.keyWatch != nil {
		a.keyWatch.Close()
	}
}

// newAuth builds AuthKit; New creates or upgrades its tables and provisions the
// tenant and app authorization groups ContentKit binds to.
func newAuth(ctx context.Context, config Config, pool *pgxpool.Pool) (*appAuth, error) {
	a := &appAuth{}
	keySource, keyWatch, err := authKeySource(config.AuthKeysPath)
	if err != nil {
		return nil, err
	}
	a.keyWatch = keyWatch
	groups := append(slices.Clone(iam.DefaultRouteGroups()), iam.RouteInvitations)
	client, err := authkit.New(ctx, authkit.Config{
		Issuer:          config.AuthIssuer,
		FrontendURL:     config.PublicURL,
		Tenancy:         authkit.TenancyMulti,
		DefaultTenantID: config.AuthTenantID,
		Database:        authkit.DatabaseConfig{Schema: strings.TrimSpace(config.AuthSchema), RiverSchema: riverSchema(config)},
		HTTP:            &authkit.HTTPConfig{DirectPeerIP: true, Groups: groups},
		Roles:           rbac,
		Registration:    iam.RegistrationModeOpen,
		TwoFactor:       iam.TwoFactorOptional,
	}, authkit.Deps{
		Postgres:  pool,
		KeySource: keySource,
		Email:     logsender.Sender{},
		OnPurge:   a.purgeDeletedAccount,
	})
	if err != nil {
		if keyWatch != nil {
			keyWatch.Close()
		}
		return nil, err
	}
	if err := ensureTenant(ctx, client, config.AuthTenantID, config.AuthTenantSlug); err != nil {
		_ = client.Close(ctx)
		if keyWatch != nil {
			keyWatch.Close()
		}
		return nil, err
	}
	if !config.ContentScope.AppID.IsZero() {
		if err := ensureContentGroups(ctx, client, config.AuthTenantID, config.ContentScope); err != nil {
			_ = client.Close(ctx)
			if keyWatch != nil {
				keyWatch.Close()
			}
			return nil, err
		}
	}
	a.client = client
	return a, nil
}

// ensureTenant names the tenant, creating it if missing.
func ensureTenant(ctx context.Context, client *authkit.Client, id iam.TenantID, slug string) error {
	if _, err := client.Tenants().Rename(ctx, id, slug); err != nil && !errors.Is(err, iam.ErrTenantNotFound) {
		return fmt.Errorf("name tenant %q: %w", slug, err)
	}
	if err := client.Tenants().Create(ctx, iam.Tenant{ID: id, Slug: slug}); err != nil {
		return fmt.Errorf("create tenant %q: %w", slug, err)
	}
	return nil
}

// ensureContentGroups ensures the tenant and app AuthKit groups exist for
// ContentKit's app authorization binding.
func ensureContentGroups(ctx context.Context, client *authkit.Client, tenantID iam.TenantID, scope contentkit.Scope) error {
	tenantP, err := client.Persona("tenant")
	if err != nil {
		return err
	}
	appP, err := client.Persona("app")
	if err != nil {
		return err
	}
	for _, g := range []iam.NewGroup{
		{ID: scope.TenantID.String(), TenantID: tenantID, Persona: tenantP},
		{ID: scope.AppID.String(), TenantID: tenantID, Persona: appP},
	} {
		if _, err := client.Groups().Create(ctx, g); err != nil && !errors.Is(err, iam.ErrGroupConflict) {
			return fmt.Errorf("provision %s group %s: %w", g.Persona, g.ID, err)
		}
	}
	return nil
}

// riverSchema is the host fleet's schema, which AuthKit and host jobs share.
func riverSchema(cfg Config) string {
	if schema := strings.TrimSpace(cfg.RiverSchema); schema != "" {
		return schema
	}
	return "public"
}

var (
	ephemeralKeyOnce sync.Once
	ephemeralKey     keys.Static
	ephemeralKeyErr  error
)

// authKeySource returns a watched key directory when path has keys.json, nil
// (AuthKit's loopback development key directory) when path is non-empty without
// a pre-seeded keys.json, or an in-memory RSA + TOTP key pair when path is empty.
func authKeySource(path string) (keys.Source, *keys.FileSource, error) {
	if path == "" {
		ephemeralKeyOnce.Do(func() {
			priv, err := rsa.GenerateKey(rand.Reader, 2048)
			if err != nil {
				ephemeralKeyErr = err
				return
			}
			signer, err := keys.SignerFromKey("demo-ephemeral", "", priv)
			if err != nil {
				ephemeralKeyErr = err
				return
			}
			totp := make([]byte, 32)
			if _, err := rand.Read(totp); err != nil {
				ephemeralKeyErr = err
				return
			}
			ephemeralKey = keys.Static{Signing: []keys.Signer{signer}, TOTP: totp}
		})
		if ephemeralKeyErr != nil {
			return nil, nil, ephemeralKeyErr
		}
		return ephemeralKey, nil, nil
	}
	if _, err := os.Stat(filepath.Join(path, "keys.json")); err == nil {
		src, err := keys.Watch(path, nil)
		if err != nil {
			return nil, nil, err
		}
		return src, src, nil
	}
	return nil, nil, nil
}

// Billing reads current contacts through AuthKit's directory. Account deletion
// stops renewals and AuthKit account events sync non-PII profile traits into
// User Intelligence through the host event reader, whose cursor advances only
// on success.
func (a *appAuth) onEvent(ctx context.Context, event iam.Event) error {
	if event.Type == iam.EventUserDeleted {
		if err := a.cancelDeletedAccountBilling(ctx, event.UserID); err != nil {
			return err
		}
	}
	if a.profileSync != nil {
		if err := a.profileSync(ctx, event); err != nil {
			return err
		}
	}
	return nil
}

// cancelDeletedAccountBilling stops the account's renewals, keeping the paid
// period and permanent purchases; restoring the account does not restart them.
func (a *appAuth) cancelDeletedAccountBilling(ctx context.Context, userID string) error {
	if a.billing == nil {
		return errors.New("billing lifecycle has not been composed")
	}
	customer, err := billing.ParseCustomerID(userID)
	if err != nil {
		return err
	}
	for sub, err := range a.billing.client.Subscriptions().List(ctx, billing.SubscriptionListParams{CustomerID: customer}) {
		if err != nil {
			return err
		}
		if sub.CancelScheduled || sub.CanceledAt != nil || sub.Status == billing.SubscriptionEnded {
			continue
		}
		if _, err := a.billing.client.Subscriptions().Cancel(ctx, sub.ID, billing.CancelSubscriptionParams{Reason: "account deleted", AccountDeletion: true}); err != nil {
			return err
		}
	}
	return nil
}

// A purge also anonymizes the account in ContentKit and erases User Intelligence
// records; an error fails the callback, so AuthKit retries until every plane is erased.
func (a *appAuth) purgeDeletedAccount(ctx context.Context, deletion iam.UserDeletion) error {
	if err := a.cancelDeletedAccountBilling(ctx, deletion.UserID); err != nil {
		return err
	}
	if a.content == nil {
		return errors.New("content lifecycle has not been composed")
	}
	if err := a.content.AnonymizeAccount(ctx, deletion.UserID); err != nil {
		return err
	}
	if a.ui == nil {
		return errors.New("intelligence lifecycle has not been composed")
	}
	if err := a.ui.EraseUser(ctx, deletion.UserID); err != nil {
		return err
	}
	if a.uiRemote && a.crm != nil {
		return a.crm.EraseUser(ctx, deletion.UserID)
	}
	return nil
}

// grantAdmin is only called by the explicit, one-off admin:grant command.
// Normal startup never restores a permission that an operator has revoked.
func (a *appAuth) grantAdmin(ctx context.Context, userID string) error {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return errors.New("a registered user ID is required")
	}
	_, err := a.client.Groups().SetRole(ctx, iam.SystemIdentity(), iam.RootGroup(), iam.UserSubject(userID), adminRole)
	if errors.Is(err, iam.ErrUserNotFound) {
		return errors.New("admin user does not exist; register the user first")
	}
	return err
}

// revokeAdmin is the matching explicit operator command; ordinary requests
// cannot invoke either bootstrap method.
func (a *appAuth) revokeAdmin(ctx context.Context, userID string) error {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return errors.New("a registered user ID is required")
	}
	return a.client.Groups().RemoveMember(ctx, iam.SystemIdentity(), iam.RootGroup(), iam.UserSubject(userID))
}

// live reports an account that holds authority: not deleted, not banned.
func (a *appAuth) live(ctx context.Context, user string) (bool, error) {
	users, err := a.client.Users().GetMany(ctx, []string{user})
	if err != nil {
		return false, err
	}
	u, ok := users[user]
	return ok && u.DeletedAt == nil && u.Ban == nil, nil
}
