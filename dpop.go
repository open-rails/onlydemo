package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// dpopClient signs RFC 9449 ES256 DPoP proofs for OnlyDemo's CLI seed/smoke
// and integration test HTTP clients.
type dpopClient struct {
	key   *ecdsa.PrivateKey
	nonce string
}

func newDPoPClient() (*dpopClient, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("dpop key: %w", err)
	}
	return &dpopClient{key: key}, nil
}

func (d *dpopClient) proof(method, targetURL, accessToken string) (string, error) {
	raw, err := d.key.PublicKey.Bytes()
	if err != nil {
		return "", err
	}
	// Uncompressed P-256 point: 0x04 || X (32 bytes) || Y (32 bytes).
	x := base64.RawURLEncoding.EncodeToString(raw[1:33])
	y := base64.RawURLEncoding.EncodeToString(raw[33:65])
	jti := make([]byte, 16)
	if _, err := rand.Read(jti); err != nil {
		return "", err
	}
	header, err := json.Marshal(map[string]any{
		"alg": "ES256",
		"typ": "dpop+jwt",
		"jwk": map[string]any{"kty": "EC", "crv": "P-256", "x": x, "y": y},
	})
	if err != nil {
		return "", err
	}
	claims := map[string]any{
		"htm": method,
		"htu": targetURL,
		"iat": time.Now().Unix(),
		"jti": base64.RawURLEncoding.EncodeToString(jti),
	}
	if accessToken != "" {
		sum := sha256.Sum256([]byte(accessToken))
		claims["ath"] = base64.RawURLEncoding.EncodeToString(sum[:])
	}
	if d.nonce != "" {
		claims["nonce"] = d.nonce
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	input := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	digest := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, d.key, digest[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return input + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func (d *dpopClient) attach(req *http.Request, accessToken string) error {
	target := *req.URL
	target.RawQuery, target.Fragment = "", ""
	proof, err := d.proof(req.Method, target.String(), accessToken)
	if err != nil {
		return err
	}
	req.Header.Set("DPoP", proof)
	if accessToken != "" {
		req.Header.Set("Authorization", "DPoP "+accessToken)
	}
	return nil
}

func (d *dpopClient) observe(res *http.Response) bool {
	if res == nil {
		return false
	}
	if n := res.Header.Get("DPoP-Nonce"); n != "" && n != d.nonce {
		d.nonce = n
		return true
	}
	return false
}
