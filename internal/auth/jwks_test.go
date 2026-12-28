package auth

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goairix/gateway/internal/config"
	"github.com/golang-jwt/jwt/v5"
)

func encodePKIXPEM(t *testing.T, pub any) string {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatalf("marshal public key: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

func TestJWTAuthAsymmetricPEM_RS256_ES256_EdDSA(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edPub, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	edPEMFile := filepath.Join(t.TempDir(), "ed25519.pub.pem")
	if err := os.WriteFile(edPEMFile, []byte(encodePKIXPEM(t, edPub)), 0600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name   string
		alg    string
		method jwt.SigningMethod
		priv   any
		jwtCfg config.JWTConfig
	}{
		{
			name:   "RS256 inline PEM with issuer and audience",
			alg:    "RS256",
			method: jwt.SigningMethodRS256,
			priv:   rsaKey,
			jwtCfg: config.JWTConfig{
				Algorithms:      []string{"RS256"},
				PublicKeyPEM:    encodePKIXPEM(t, &rsaKey.PublicKey),
				Issuer:          "https://auth.example.com",
				Audience:        "api-gateway",
				ClaimsToHeaders: map[string]string{"sub": "X-User-Id"},
			},
		},
		{
			name:   "ES256 inline PEM",
			alg:    "ES256",
			method: jwt.SigningMethodES256,
			priv:   ecKey,
			jwtCfg: config.JWTConfig{
				Algorithms:      []string{"ES256"},
				PublicKeyPEM:    encodePKIXPEM(t, &ecKey.PublicKey),
				ClaimsToHeaders: map[string]string{"sub": "X-User-Id"},
			},
		},
		{
			name:   "EdDSA PEM file",
			alg:    "EdDSA",
			method: jwt.SigningMethodEdDSA,
			priv:   edPriv,
			jwtCfg: config.JWTConfig{
				Algorithms:      []string{"EdDSA"},
				PublicKeyFile:   edPEMFile,
				ClaimsToHeaders: map[string]string{"sub": "X-User-Id"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.jwtCfg
			a, err := Build(config.AuthSchemeConfig{Type: "jwt", JWT: &cfg})
			if err != nil {
				t.Fatalf("Build jwt authenticator: %v", err)
			}

			claims := jwt.MapClaims{
				"sub": "u-42",
				"iss": "https://auth.example.com",
				"aud": []string{"api-gateway"},
				"exp": time.Now().Add(time.Hour).Unix(),
			}
			signed, err := jwt.NewWithClaims(tc.method, claims).SignedString(tc.priv)
			if err != nil {
				t.Fatal(err)
			}

			req := httptest.NewRequest(http.MethodGet, "/api/orders", nil)
			req.Header.Set("Authorization", "Bearer "+signed)
			id, err := a.Authenticate(req)
			if err != nil || id == nil || id.Headers["X-User-Id"] != "u-42" {
				t.Fatalf("Authenticate id=%+v err=%v, want X-User-Id=u-42", id, err)
			}

			if cfg.Issuer != "" {
				badClaims := jwt.MapClaims{
					"sub": "u-42",
					"iss": "https://evil.example.com",
					"aud": []string{"api-gateway"},
					"exp": time.Now().Add(time.Hour).Unix(),
				}
				badSigned, _ := jwt.NewWithClaims(tc.method, badClaims).SignedString(tc.priv)
				badReq := httptest.NewRequest(http.MethodGet, "/api/orders", nil)
				badReq.Header.Set("Authorization", "Bearer "+badSigned)
				if _, err := a.Authenticate(badReq); err == nil {
					t.Fatalf("wrong issuer should fail")
				}
			}
		})
	}
}

func TestJWTAuthJWKSAutoRefreshAndKeyRotation(t *testing.T) {
	rsa1, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rsa2, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	makeRSAJWK := func(kid string, pub *rsa.PublicKey) jwkEntry {
		return jwkEntry{
			Kty: "RSA",
			Use: "sig",
			Kid: kid,
			Alg: "RS256",
			N:   base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
			E:   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
		}
	}

	var rotated atomic.Bool
	var fetches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		keys := []jwkEntry{makeRSAJWK("k1", &rsa1.PublicKey)}
		if rotated.Load() {
			keys = append(keys, makeRSAJWK("k2", &rsa2.PublicKey))
		}
		_ = json.NewEncoder(w).Encode(jwkDocument{Keys: keys})
	}))
	defer srv.Close()

	store := newJWKSKeyStore(srv.URL, time.Minute)
	defer store.Close()
	store.minRefreshGap = 5 * time.Millisecond

	signWith := func(kid string, priv *rsa.PrivateKey) string {
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
			"sub": "user-" + kid,
			"exp": time.Now().Add(time.Hour).Unix(),
		})
		tok.Header["kid"] = kid
		s, err := tok.SignedString(priv)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	key1, err := store.Lookup(t.Context(), "k1", "RS256")
	if err != nil || key1 == nil {
		t.Fatalf("lookup k1 failed: %v", err)
	}
	if _, err := store.Lookup(t.Context(), "k1", "RS256"); err != nil {
		t.Fatalf("cached lookup k1 failed: %v", err)
	}
	if fetches.Load() != 1 {
		t.Fatalf("expected 1 JWKS fetch, got %d", fetches.Load())
	}

	rotated.Store(true)
	time.Sleep(10 * time.Millisecond)

	key2, err := store.Lookup(t.Context(), "k2", "RS256")
	if err != nil || key2 == nil {
		t.Fatalf("lookup rotated k2 failed: %v", err)
	}
	if fetches.Load() != 2 {
		t.Fatalf("expected 2 JWKS fetches after rotation, got %d", fetches.Load())
	}

	a, err := Build(config.AuthSchemeConfig{
		Type: "jwt",
		JWT: &config.JWTConfig{
			Algorithms:      []string{"RS256"},
			JWKSURL:         srv.URL,
			JWKSCacheTTL:    time.Minute,
			ClaimsToHeaders: map[string]string{"sub": "X-User-Id"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if closer, ok := a.(Closer); ok {
		defer closer.Close()
	}

	req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	req.Header.Set("Authorization", "Bearer "+signWith("k2", rsa2))
	id, err := a.Authenticate(req)
	if err != nil || id == nil || id.Headers["X-User-Id"] != "user-k2" {
		t.Fatalf("JWKS Authenticate id=%+v err=%v", id, err)
	}
}
