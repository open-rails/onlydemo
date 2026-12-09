package main

import (
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/gateway"
	"github.com/open-rails/contentkit/media/token"
)

// TestMediaDefaults: the stock media worker's publish-defaults, given this
// app's media-config registry, renders the avatar default into the bucket's
// _accounts/user/_default/ item and records it in the account cache; the
// gateway then serves those public files for the configured route.
func TestMediaDefaults(t *testing.T) {
	endpoint, accessKey, secret := os.Getenv("DEMO_TEST_S3_ENDPOINT"), os.Getenv("DEMO_TEST_S3_ACCESS_KEY"), os.Getenv("DEMO_TEST_S3_SECRET_KEY")
	dbURL := os.Getenv("DEMO_TEST_DATABASE_URL")
	if endpoint == "" || dbURL == "" {
		t.Skip("DEMO_TEST_S3_ENDPOINT and DEMO_TEST_DATABASE_URL are required")
	}
	h := newHarness(t, harnessOptions{minio: true})
	ctx := h.ctx

	key := make([]byte, 32)
	_, _ = rand.Read(key)
	tokenKey := "k1:" + base64.StdEncoding.EncodeToString(key)
	cfg := h.cfg
	cfg.Media = mediaConfig{
		S3Endpoint: endpoint, S3PublicEndpoint: endpoint, S3Bucket: h.bucket, S3Region: "us-east-1",
		S3AccessKeyID: accessKey, S3SecretKey: secret, URL: "http://media.test", Delivery: media.DeliverURL, TokenKey: tokenKey,
	}
	registry, err := mediaRegistry(cfg)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	kinds, bin := filepath.Join(dir, "media-kinds.json"), filepath.Join(dir, "media-worker")
	if err := os.WriteFile(kinds, registry, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(ctx, "go", "build", "-o", bin, "github.com/open-rails/contentkit/cmd/media-worker").CombinedOutput(); err != nil {
		t.Fatalf("build the stock media worker: %v\n%s", err, out)
	}
	publish := func() {
		cmd := exec.CommandContext(ctx, bin, "publish-defaults")
		cmd.Env = append(os.Environ(),
			"DATABASE_URL="+dbURL,
			"MEDIA_ACCOUNT_SCHEMA="+contentAccountsSchema(cfg),
			"MEDIA_KINDS_FILE="+kinds,
			"MEDIA_S3_ENDPOINT="+endpoint,
			"MEDIA_S3_BUCKET="+h.bucket,
			"MEDIA_S3_ACCESS_KEY_ID="+accessKey,
			"MEDIA_S3_SECRET_ACCESS_KEY="+secret,
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("publish-defaults: %v\n%s", err, out)
		}
	}
	publish()
	publish() // idempotent rerun

	// Verify rendered public default avatar objects exist in S3 and are served by gateway.
	prefix := "_accounts/user/_default/public/"
	list, err := h.s3.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: &h.bucket, Prefix: &prefix})
	if err != nil {
		t.Fatal(err)
	}
	var objectKeys []string
	for _, obj := range list.Contents {
		if obj.Key != nil && !strings.HasSuffix(*obj.Key, "_contentkit_erased") {
			objectKeys = append(objectKeys, *obj.Key)
		}
	}
	if len(objectKeys) == 0 {
		t.Fatalf("publish-defaults wrote no objects under %s", prefix)
	}

	ring, err := token.ParseRing(tokenKey, "")
	if err != nil {
		t.Fatal(err)
	}
	gw, err := gateway.New(gateway.Config{
		Endpoint: endpoint, AccessKeyID: accessKey, SecretAccessKey: secret, Ring: ring,
		Routes: []gateway.Route{{Host: "media.test", Bucket: h.bucket, Accounts: h.bucket}},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(gw)
	t.Cleanup(srv.Close)
	for _, objKey := range objectKeys {
		req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/v1/"+objKey, nil)
		req.Host = "media.test"
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 200 || res.Header.Get("Content-Type") != "image/webp" {
			t.Fatalf("default avatar %s: %d %s", objKey, res.StatusCode, res.Header.Get("Content-Type"))
		}
	}

	// Ensure ContentKit scope helper compiles cleanly with media config.
	_ = contentkit.Scope{TenantID: cfg.ContentScope.TenantID, AppID: cfg.ContentScope.AppID}
	_ = uuid.NewString()
}
