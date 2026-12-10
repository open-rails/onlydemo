package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestLoadConfigRejectsRetiredQuerySigningKey(t *testing.T) {
	dir := t.TempDir()
	merchantPath := filepath.Join(dir, "merchant.yaml")
	merchantYAML := `slug: onlydemo
display_name: OnlyDemo
psps:
  stripe:
    rail: stripe
    environment: test
    account_id: acct_demo
    publishable_key: pk_test_demo
    secrets:
      secret_key: sk_test_demo
      webhook_signing_secret: whsec_demo
`
	if err := os.WriteFile(merchantPath, []byte(merchantYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	envPath := filepath.Join(dir, ".env")
	if err := os.WriteFile(envPath, []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	t.Setenv("AUTH_TENANT_ID", uuid.NewString())
	t.Setenv("CONTENT_APP_ID", uuid.NewString())
	t.Setenv("MERCHANT_FILE", merchantPath)
	t.Setenv("MEDIA_S3_ENDPOINT", "http://127.0.0.1:9000")
	t.Setenv("MEDIA_S3_ACCESS_KEY_ID", "demo")
	t.Setenv("MEDIA_S3_SECRET_ACCESS_KEY", "demo-secret")
	t.Setenv("MEDIA_URL", "http://127.0.0.1:8090")
	t.Setenv("MEDIA_TOKEN_KEY", "dev:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	t.Setenv("USER_INTELLIGENCE_QUERY_SIGNING_KEY", "legacy-hmac-secret-must-fail-loudly")

	_, err = loadConfig()
	if err == nil {
		t.Fatal("expected loadConfig to reject retired USER_INTELLIGENCE_QUERY_SIGNING_KEY")
	}
	if !strings.Contains(err.Error(), "USER_INTELLIGENCE_QUERY_SIGNING_KEY") {
		t.Fatalf("error %q should name USER_INTELLIGENCE_QUERY_SIGNING_KEY", err.Error())
	}
}

func TestAuthKeySourceAlgorithmsAndLoopbackBootstrap(t *testing.T) {
	src, watch, err := authKeySource("", "http://localhost:3000")
	if err != nil {
		t.Fatalf("ephemeral authKeySource: %v", err)
	}
	if watch != nil {
		t.Fatalf("expected nil FileSource for ephemeral keys")
	}
	signers := src.Signers()
	if len(signers) != 2 || signers[0].Algorithm() != "ML-DSA-65" || signers[1].Algorithm() != "RS256" {
		t.Fatalf("ephemeral signers = %v, want [ML-DSA-65, RS256]", signers)
	}

	loopbackDir := filepath.Join(t.TempDir(), "auth")
	fileSrc, fileWatch, err := authKeySource(loopbackDir, "http://localhost:3000")
	if err != nil {
		t.Fatalf("loopback authKeySource: %v", err)
	}
	defer fileWatch.Close()
	fileSigners := fileSrc.Signers()
	if len(fileSigners) != 2 || fileSigners[0].Algorithm() != "ML-DSA-65" || fileSigners[1].Algorithm() != "RS256" {
		t.Fatalf("loopback file signers = %v, want [ML-DSA-65, RS256]", fileSigners)
	}

	prodDir := filepath.Join(t.TempDir(), "prod-auth")
	if _, _, err := authKeySource(prodDir, "https://demo.example.com"); err == nil {
		t.Fatal("expected non-loopback issuer without keys.json to fail loudly")
	}
}
