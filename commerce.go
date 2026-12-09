package main

import (
	"context"
	"net/http"
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	authkitgin "github.com/open-rails/authkit/adapters/gin"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/authkit/verify"
	"github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/access"
	ckauthkit "github.com/open-rails/contentkit/adapters/authkit"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

type httpError struct {
	status int
	msg    string
}

func (e httpError) Error() string { return e.msg }

func writeError(c *gin.Context, err error) {
	if he, ok := err.(httpError); ok {
		c.JSON(he.status, gin.H{"error": he.msg})
		return
	}
	c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
}

// Commerce belongs to OpenRails. These host routes only authorize a creator's
// catalog edits against their channel; ContentKit stores the access rule.
func (s *server) mountCommerce(r *gin.Engine) {
	r.GET("/api/v1/products", func(c *gin.Context) {
		product, err := s.product(c.Request.Context(), c.Query("key"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, product)
	})
	r.GET("/api/v1/channels/:id/group", func(c *gin.Context) {
		id := c.Param("id")
		if _, err := uuid.Parse(id); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid channel id"})
			return
		}
		groupID, err := ckauthkit.ChannelScopeID(s.scope, id)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"group_id": groupID})
	})
	required := authkitgin.Required(s.auth.client)
	r.PUT("/api/v1/products/:kind/:id", required, s.saveProduct)
	r.DELETE("/api/v1/products/:kind/:id", required, s.saveProduct)
	r.POST("/api/v1/memberships/:id", required, s.freeMembership)
	r.DELETE("/api/v1/memberships/:id", required, s.freeMembership)
}

func (s *server) product(ctx context.Context, key string) (*billing.Product, error) {
	parsed, err := access.ParseKey(key)
	if err != nil || parsed.Tenant() != s.scope.AppID.String() || (parsed.Kind() != access.KeyVersion && parsed.Kind() != access.KeyChannel) {
		return nil, httpError{http.StatusBadRequest, "invalid product access key"}
	}
	// Products keep their immutable billing identity across an entitlement
	// migration. Find the product granting this exact edition, not its old key.
	var items []billing.Product
	for p, err := range s.billing.client.Catalog().ListProducts(ctx, billing.ProductListParams{Entitlements: []string{key}}) {
		if err != nil {
			return nil, err
		}
		items = append(items, p)
		if len(items) > 1 {
			return nil, httpError{http.StatusConflict, "More than one product grants this item; reconcile its catalog before editing"}
		}
	}
	if len(items) == 0 {
		return nil, nil
	}
	return &items[0], nil
}

var amountPattern = regexp.MustCompile(`^[0-9]{1,8}(\.[0-9]{1,2})?$`)

func parsePriceAmount(raw string) (catalog.Decimal, int64, error) {
	if !amountPattern.MatchString(raw) {
		return "", 0, httpError{http.StatusBadRequest, "Use a USD amount with at most two decimal places"}
	}
	cents, err := catalog.Decimal(raw).ParseInt64(2)
	if err != nil {
		return "", 0, httpError{http.StatusBadRequest, "Use a USD amount with at most two decimal places"}
	}
	return catalog.FormatDecimal(cents, 2), cents, nil
}

func (s *server) saveProduct(c *gin.Context) {
	ctx := c.Request.Context()
	who, ok := verify.IdentityFromContext(ctx)
	if !ok {
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}
	id := c.Param("id")
	if _, err := uuid.Parse(id); err != nil {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	appKey := s.scope.AppID.String()
	kind := c.Param("kind")
	var key access.Key
	var channel, name string
	required := []string{}
	var err error
	switch kind {
	case "channels":
		g, e := s.content.Client().GetChannel(ctx, id, contentkit.GetChannelQuery{})
		if e != nil {
			c.AbortWithStatus(http.StatusNotFound)
			return
		}
		channel, name = id, g.Name
		key, err = access.ChannelKey(appKey, id)
	case "contents":
		post, e := s.content.Client().GetContent(ctx, id, contentkit.GetContentQuery{})
		if e != nil {
			c.AbortWithStatus(http.StatusNotFound)
			return
		}
		channel, name = post.ChannelID, post.Title
		if len(post.Versions) != 1 {
			c.JSON(http.StatusConflict, gin.H{"error": "A post purchase requires exactly one edition with an access rule"})
			return
		}
		version := post.Versions[0]
		key, err = access.VersionKey(appKey, version.ID)
		rule := version.Access
		if post.ChannelID != "" {
			rule = &post.Access
		}
		if rule == nil {
			c.JSON(http.StatusConflict, gin.H{"error": "The post has no access rule"})
			return
		}
		if rule.Level == access.ChannelPPV {
			membership, e := access.ChannelKey(appKey, rule.ChannelID)
			if e != nil {
				writeError(c, e)
				return
			}
			required = []string{membership.String()}
		}
	default:
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	if err != nil {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	permission := access.ChannelSettingsManage
	if c.Request.Method == http.MethodDelete && kind == "contents" {
		permission = access.ChannelContentWrite
	}
	groupID, err := ckauthkit.ChannelScopeID(s.scope, channel)
	if err != nil {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	allowed, err := s.auth.client.Can(ctx, who, iam.GroupByID(groupID), channelPerm(permission))
	if err != nil {
		writeError(c, err)
		return
	}
	if !allowed {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	var body struct {
		Amount     string `json:"amount"`
		RenewHours int    `json:"renew_hours"`
	}
	var decimalAmount catalog.Decimal
	var cents int64
	if c.Request.Method != http.MethodDelete {
		if err := c.ShouldBindJSON(&body); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		decimalAmount, cents, err = parsePriceAmount(strings.TrimSpace(body.Amount))
		if err != nil {
			writeError(c, err)
			return
		}
		if kind == "contents" && cents < 50 || kind == "channels" && cents > 0 && cents < 100 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "The price is below the minimum"})
			return
		}
		if kind == "contents" && body.RenewHours != 0 || kind == "channels" && cents > 0 && body.RenewHours != 720 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Memberships renew every 30 days; post purchases are one time"})
			return
		}
	}
	product, err := s.product(ctx, key.String())
	if err != nil {
		writeError(c, err)
		return
	}
	cat := s.billing.client.Catalog()
	if product == nil {
		if c.Request.Method == http.MethodDelete {
			c.JSON(http.StatusOK, nil)
			return
		}
		product, err = cat.CreateProduct(ctx, billing.CreateProductParams{
			Key:                  key.String(),
			DisplayName:          name,
			Entitlements:         []string{key.String()},
			RequiredEntitlements: required,
			Description:          "OnlyDemo paid access",
		})
	} else {
		product, err = cat.UpdateProduct(ctx, product.ID, billing.UpdateProductParams{
			DisplayName:          catalog.Value(name),
			RequiredEntitlements: catalog.Value(required),
			Description:          catalog.Value("OnlyDemo paid access"),
			Archived:             catalog.Value(c.Request.Method == http.MethodDelete),
		})
	}
	if err != nil {
		writeError(c, err)
		return
	}
	if c.Request.Method == http.MethodDelete {
		c.JSON(http.StatusOK, product)
		return
	}
	if cents == 0 {
		// Retire paid prices; existing subscriptions remain under the terms accepted.
		for _, price := range product.Prices {
			if _, err := cat.UpdatePrice(ctx, price.ID, billing.UpdatePriceParams{Archived: catalog.Value(true)}); err != nil {
				writeError(c, err)
				return
			}
		}
		if _, err := cat.UpdateProduct(ctx, product.ID, billing.UpdateProductParams{Description: catalog.Value(membershipGrantNote)}); err != nil {
			writeError(c, err)
			return
		}
	} else {
		price := billing.CreatePriceParams{
			ProductID:       product.ID,
			Key:             "default",
			Kind:            catalog.PriceFixed,
			Currency:        "USD",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decimalAmount},
		}
		if body.RenewHours > 0 {
			price.BillingIntervalHours = &body.RenewHours
			price.AccessDurationHours = &body.RenewHours
		}
		if _, err := cat.CreatePrice(ctx, price); err != nil {
			writeError(c, err)
			return
		}
	}
	product, err = cat.GetProduct(ctx, product.ID)
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, product)
}

const membershipGrantNote = "OnlyDemo free membership"

func (s *server) freeMembership(c *gin.Context) {
	ctx := c.Request.Context()
	who, ok := verify.IdentityFromContext(ctx)
	if !ok {
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}
	live, err := s.auth.live(ctx, who.Subject)
	if err != nil {
		writeError(c, err)
		return
	}
	if !live {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	channelID := c.Param("id")
	key, err := access.ChannelKey(s.scope.AppID.String(), channelID)
	if err != nil {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	entity, err := s.content.Client().GetChannel(ctx, channelID, contentkit.GetChannelQuery{})
	if err != nil || entity.State != "active" {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	product, err := s.product(ctx, key.String())
	if err != nil {
		writeError(c, err)
		return
	}
	if product == nil {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	customer, err := billing.ParseCustomerID(who.Subject)
	if err != nil {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	ent := s.billing.client.Entitlements()
	var free []billing.EntitlementGrant
	for grant, err := range ent.ListGrants(ctx, billing.EntitlementGrantListParams{
		CustomerIDs: []billing.CustomerID{customer},
		ProductIDs:  []billing.ProductID{product.ID},
		LiveOnly:    true,
	}) {
		if err != nil {
			writeError(c, err)
			return
		}
		if grant.GrantReason != nil && *grant.GrantReason == billing.GrantReasonComp && grant.Note != nil && *grant.Note == membershipGrantNote {
			free = append(free, grant)
		}
	}
	if c.Request.Method == http.MethodDelete {
		for _, grant := range free {
			if _, err := ent.Revoke(ctx, grant.ID, billing.RevokeEntitlementGrantParams{Reason: "Member left the free channel membership"}); err != nil {
				writeError(c, err)
				return
			}
		}
	} else {
		if product.Archived || len(product.Prices) > 0 || product.Description != membershipGrantNote {
			c.JSON(http.StatusConflict, gin.H{"error": "This channel does not offer a free membership"})
			return
		}
		if len(free) == 0 {
			note := membershipGrantNote
			if _, err := ent.CreateGrant(ctx, billing.CreateEntitlementGrantParams{
				CustomerID: customer,
				ProductID:  product.ID,
				Reason:     billing.GrantReasonComp,
				Note:       &note,
			}, openrails.WithIdempotencyKey("membership:"+uuid.NewString())); err != nil {
				writeError(c, err)
				return
			}
		}
	}
	c.Status(http.StatusNoContent)
}
