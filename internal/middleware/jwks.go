package middleware

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	defaultJWKSCacheTTL      = 5 * time.Minute
	defaultJWKSMinRefreshGap = 10 * time.Second
	defaultJWKSMaxStaleAge   = 1 * time.Hour
	maxJWKSResponseBytes     = 1 << 20 // 1 MiB
	jwksFetchTimeout         = 5 * time.Second
	minRSAPublicKeyBits      = 2048
)

type jwkDocument struct {
	Keys []jwkEntry `json:"keys"`
}

type jwkEntry struct {
	Kty string `json:"kty"`
	Use string `json:"use,omitempty"`
	Kid string `json:"kid,omitempty"`
	Alg string `json:"alg,omitempty"`
	// RSA
	N string `json:"n,omitempty"`
	E string `json:"e,omitempty"`
	// EC / OKP
	Crv string `json:"crv,omitempty"`
	X   string `json:"x,omitempty"`
	Y   string `json:"y,omitempty"`
}

type cachedJWK struct {
	kid string
	alg string
	key crypto.PublicKey
}

type jwksInFlight struct {
	done chan struct{}
	err  error
}

// jwksKeyStore 管理远程 JWKS 公钥缓存，支持 TTL 自动过期、未知 kid 限频刷新、失败退避与并发单飞合并。
type jwksKeyStore struct {
	url           string
	ttl           time.Duration
	minRefreshGap time.Duration
	maxStaleAge   time.Duration
	client        *http.Client

	mu          sync.RWMutex
	keys        []cachedJWK
	byKid       map[string][]cachedJWK
	expiresAt   time.Time
	lastRefresh time.Time
	lastAttempt time.Time
	inFlight    *jwksInFlight
}

func newJWKSKeyStore(jwksURL string, ttl time.Duration) *jwksKeyStore {
	if ttl <= 0 {
		ttl = defaultJWKSCacheTTL
	}
	var transport http.RoundTripper = http.DefaultTransport
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		cloned := base.Clone()
		cloned.MaxIdleConnsPerHost = 16
		transport = cloned
	}
	return &jwksKeyStore{
		url:           jwksURL,
		ttl:           ttl,
		minRefreshGap: defaultJWKSMinRefreshGap,
		maxStaleAge:   defaultJWKSMaxStaleAge,
		client: &http.Client{
			Timeout:   jwksFetchTimeout,
			Transport: transport,
			// 禁止跟随 3xx 重定向，防止 HTTPS->HTTP 降级或 SSRF 跳转内网。
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		byKid: make(map[string][]cachedJWK),
	}
}

func (s *jwksKeyStore) Lookup(ctx context.Context, kid, alg string) (crypto.PublicKey, error) {
	now := time.Now()
	if key, ok := s.lookupCached(kid, alg, now); ok {
		return key, nil
	}

	// 缓存过期或遇到未知 kid（可能密钥轮换），触发限频单飞刷新。
	if err := s.refresh(ctx, kid != ""); err != nil {
		// 若远端临时不可用且旧缓存仍在最大宽限期内，允许有限降级；超过 maxStaleAge 则拒绝旧密钥。
		if key, ok := s.lookupStale(kid, alg, time.Now()); ok {
			return key, nil
		}
		return nil, err
	}

	if key, ok := s.lookupCached(kid, alg, time.Now()); ok {
		return key, nil
	}
	return nil, fmt.Errorf("JWKS 中未找到匹配的公钥 (kid=%q, alg=%s)", kid, alg)
}

func (s *jwksKeyStore) lookupCached(kid, alg string, now time.Time) (crypto.PublicKey, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if now.After(s.expiresAt) || len(s.keys) == 0 {
		return nil, false
	}
	return s.matchLocked(kid, alg)
}

func (s *jwksKeyStore) lookupStale(kid, alg string, now time.Time) (crypto.PublicKey, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.keys) == 0 || s.lastRefresh.IsZero() {
		return nil, false
	}
	if s.maxStaleAge > 0 && now.Sub(s.lastRefresh) > s.maxStaleAge {
		return nil, false
	}
	return s.matchLocked(kid, alg)
}

func (s *jwksKeyStore) matchLocked(kid, alg string) (crypto.PublicKey, bool) {
	if kid != "" {
		entries := s.byKid[kid]
		var matched crypto.PublicKey
		for _, entry := range entries {
			if (entry.alg == "" || entry.alg == alg) && keyMatchesAlgorithm(entry.key, alg) {
				if matched != nil {
					return nil, false
				}
				matched = entry.key
			}
		}
		return matched, matched != nil
	}
	// Token 未携带 kid 时，仅当 JWKS 中只有一个与算法兼容的密钥时允许匹配，避免歧义。
	var matched crypto.PublicKey
	for _, entry := range s.keys {
		if (entry.alg == "" || entry.alg == alg) && keyMatchesAlgorithm(entry.key, alg) {
			if matched != nil {
				return nil, false
			}
			matched = entry.key
		}
	}
	return matched, matched != nil
}

func (s *jwksKeyStore) refresh(ctx context.Context, forceOnMiss bool) error {
	s.mu.Lock()
	now := time.Now()
	// 无论上次刷新成功还是失败，距上次尝试未超过冷却间隔时不再重复冲击远端 JWKS。
	if !s.lastAttempt.IsZero() && now.Sub(s.lastAttempt) < s.minRefreshGap {
		if !s.expiresAt.IsZero() && now.Before(s.expiresAt) {
			s.mu.Unlock()
			return nil
		}
		if s.inFlight == nil {
			s.mu.Unlock()
			return errors.New("JWKS 刷新冷却中")
		}
	}
	if !s.expiresAt.IsZero() && now.Before(s.expiresAt) && !forceOnMiss {
		s.mu.Unlock()
		return nil
	}
	if s.inFlight != nil {
		call := s.inFlight
		s.mu.Unlock()
		select {
		case <-call.done:
			return call.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	call := &jwksInFlight{done: make(chan struct{})}
	s.inFlight = call
	s.mu.Unlock()

	// 使用 context.WithoutCancel 隔离首个请求的取消信号，防止恶意建连即断导致全部等待请求失败。
	var keys []cachedJWK
	var byKid map[string][]cachedJWK
	var err error
	func() {
		defer func() {
			if rec := recover(); rec != nil {
				err = fmt.Errorf("JWKS 拉取异常: %v", rec)
			}
			attemptAt := time.Now()
			s.mu.Lock()
			s.lastAttempt = attemptAt
			if err == nil {
				s.keys = keys
				s.byKid = byKid
				s.lastRefresh = attemptAt
				s.expiresAt = attemptAt.Add(s.ttl)
			}
			call.err = err
			s.inFlight = nil
			close(call.done)
			s.mu.Unlock()
		}()
		keys, byKid, err = s.fetch(context.WithoutCancel(ctx))
	}()
	return err
}

func (s *jwksKeyStore) fetch(ctx context.Context) ([]cachedJWK, map[string][]cachedJWK, error) {
	reqCtx, cancel := context.WithTimeout(ctx, jwksFetchTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, s.url, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("构造 JWKS 请求失败: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("拉取 JWKS 失败: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("JWKS 响应状态码异常: %d", resp.StatusCode)
	}

	var doc jwkDocument
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxJWKSResponseBytes)).Decode(&doc); err != nil {
		return nil, nil, fmt.Errorf("解析 JWKS 响应失败: %w", err)
	}

	keys := make([]cachedJWK, 0, len(doc.Keys))
	byKid := make(map[string][]cachedJWK, len(doc.Keys))
	for _, raw := range doc.Keys {
		if raw.Use != "" && raw.Use != "sig" {
			continue
		}
		pub, err := parseJWKPublicKey(raw)
		if err != nil {
			continue
		}
		entry := cachedJWK{kid: raw.Kid, alg: raw.Alg, key: pub}
		keys = append(keys, entry)
		if raw.Kid != "" {
			byKid[raw.Kid] = append(byKid[raw.Kid], entry)
		}
	}
	if len(keys) == 0 {
		return nil, nil, errors.New("JWKS 未包含有效的签名公钥")
	}
	return keys, byKid, nil
}

func parseJWKPublicKey(raw jwkEntry) (crypto.PublicKey, error) {
	switch raw.Kty {
	case "RSA":
		nBytes, err := base64.RawURLEncoding.DecodeString(raw.N)
		if err != nil || len(nBytes) == 0 {
			return nil, errors.New("invalid RSA modulus")
		}
		eBytes, err := base64.RawURLEncoding.DecodeString(raw.E)
		if err != nil || len(eBytes) == 0 {
			return nil, errors.New("invalid RSA exponent")
		}
		n := new(big.Int).SetBytes(nBytes)
		if n.BitLen() < minRSAPublicKeyBits {
			return nil, fmt.Errorf("RSA key too small: %d bits (min %d)", n.BitLen(), minRSAPublicKeyBits)
		}
		eBig := new(big.Int).SetBytes(eBytes)
		if !eBig.IsInt64() || eBig.Int64() < 3 {
			return nil, errors.New("invalid RSA exponent value")
		}
		return &rsa.PublicKey{N: n, E: int(eBig.Int64())}, nil

	case "EC":
		var curve elliptic.Curve
		switch raw.Crv {
		case "P-256":
			curve = elliptic.P256()
		case "P-384":
			curve = elliptic.P384()
		case "P-521":
			curve = elliptic.P521()
		default:
			return nil, fmt.Errorf("unsupported EC curve: %s", raw.Crv)
		}
		xBytes, err := base64.RawURLEncoding.DecodeString(raw.X)
		if err != nil || len(xBytes) == 0 {
			return nil, errors.New("invalid EC x coordinate")
		}
		yBytes, err := base64.RawURLEncoding.DecodeString(raw.Y)
		if err != nil || len(yBytes) == 0 {
			return nil, errors.New("invalid EC y coordinate")
		}
		x := new(big.Int).SetBytes(xBytes)
		y := new(big.Int).SetBytes(yBytes)
		if !curve.IsOnCurve(x, y) {
			return nil, errors.New("EC point not on curve")
		}
		return &ecdsa.PublicKey{Curve: curve, X: x, Y: y}, nil

	case "OKP":
		if raw.Crv != "Ed25519" {
			return nil, fmt.Errorf("unsupported OKP curve: %s", raw.Crv)
		}
		xBytes, err := base64.RawURLEncoding.DecodeString(raw.X)
		if err != nil || len(xBytes) != ed25519.PublicKeySize {
			return nil, errors.New("invalid Ed25519 public key")
		}
		return ed25519.PublicKey(xBytes), nil

	default:
		return nil, fmt.Errorf("unsupported JWK kty: %s", raw.Kty)
	}
}

func parsePublicKeyPEM(pemData []byte) (crypto.PublicKey, error) {
	block, _ := pem.Decode(pemData)
	if block == nil {
		return nil, errors.New("无效的 PEM 公钥内容")
	}
	if pub, err := x509.ParsePKIXPublicKey(block.Bytes); err == nil {
		switch pub.(type) {
		case *rsa.PublicKey, *ecdsa.PublicKey, ed25519.PublicKey:
			return pub, nil
		default:
			return nil, fmt.Errorf("不支持的公钥类型: %T", pub)
		}
	}
	if rsaPub, err := x509.ParsePKCS1PublicKey(block.Bytes); err == nil {
		return rsaPub, nil
	}
	if cert, err := x509.ParseCertificate(block.Bytes); err == nil {
		return cert.PublicKey, nil
	}
	return nil, errors.New("无法解析 PEM 公钥（支持 PKIX/PKCS1/X509 证书）")
}

func loadStaticPublicKey(pemInline, pemFile string) (crypto.PublicKey, error) {
	if strings.TrimSpace(pemInline) != "" {
		return parsePublicKeyPEM([]byte(pemInline))
	}
	if strings.TrimSpace(pemFile) != "" {
		data, err := os.ReadFile(pemFile)
		if err != nil {
			return nil, fmt.Errorf("读取公钥文件失败: %w", err)
		}
		return parsePublicKeyPEM(data)
	}
	return nil, nil
}

func keyMatchesAlgorithm(key crypto.PublicKey, alg string) bool {
	switch alg {
	case "RS256", "RS384", "RS512":
		rsaKey, ok := key.(*rsa.PublicKey)
		return ok && rsaKey.N != nil && rsaKey.N.BitLen() >= minRSAPublicKeyBits
	case "ES256":
		ec, ok := key.(*ecdsa.PublicKey)
		return ok && ec.Curve == elliptic.P256()
	case "ES384":
		ec, ok := key.(*ecdsa.PublicKey)
		return ok && ec.Curve == elliptic.P384()
	case "ES512":
		ec, ok := key.(*ecdsa.PublicKey)
		return ok && ec.Curve == elliptic.P521()
	case "EdDSA":
		_, ok := key.(ed25519.PublicKey)
		return ok
	default:
		return false
	}
}
