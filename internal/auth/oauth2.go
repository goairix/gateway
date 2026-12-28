package auth

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/goairix/gateway/internal/config"
)

const maxIntrospectResponseBytes = 1 << 20 // 1 MiB

func init() {
	Register("oauth2", oauth2Driver{})
}

type oauth2Driver struct{}

func (oauth2Driver) Validate(scheme config.AuthSchemeConfig) error {
	scheme.Type = "oauth2"
	if !scheme.Usable() {
		return errors.New("OAuth2 认证配置不完整")
	}
	return nil
}

func (oauth2Driver) Build(scheme config.AuthSchemeConfig) (Authenticator, error) {
	cfg := scheme.OAuth2
	if cfg == nil || cfg.IntrospectEndpoint == "" {
		return nil, errors.New("OAuth2 认证配置不完整")
	}
	var transport http.RoundTripper = http.DefaultTransport
	var ownedTr *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		cloned := base.Clone()
		cloned.MaxIdleConnsPerHost = 32
		transport = cloned
		ownedTr = cloned
	}
	return &oauth2Authenticator{
		endpoint:        cfg.IntrospectEndpoint,
		clientID:        cfg.ClientID,
		clientSecret:    cfg.ClientSecret,
		claimsToHeaders: cfg.ClaimsToHeaders,
		managedHeaders:  collectMappedHeaders(cfg.ClaimsToHeaders),
		ownedTr:         ownedTr,
		httpClient: &http.Client{
			Timeout:       5 * time.Second,
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

type oauth2Authenticator struct {
	endpoint        string
	clientID        string
	clientSecret    string
	claimsToHeaders map[string]string
	managedHeaders  []string
	ownedTr         *http.Transport
	httpClient      *http.Client
}

func (a *oauth2Authenticator) ManagedHeaders() []string { return a.managedHeaders }

func (a *oauth2Authenticator) BypassCacheHeaders() []string {
	out := make([]string, 0, 1+len(a.managedHeaders))
	out = append(out, "Authorization")
	out = append(out, a.managedHeaders...)
	return out
}

func (a *oauth2Authenticator) Close() error {
	if a.ownedTr != nil {
		a.ownedTr.CloseIdleConnections()
	}
	return nil
}

func (a *oauth2Authenticator) Authenticate(r *http.Request) (*Identity, error) {
	authHeader := r.Header.Get("Authorization")
	if authHeader == "" {
		return nil, nil
	}

	tokenStr := strings.TrimPrefix(authHeader, "Bearer ")
	if tokenStr == authHeader || tokenStr == "" {
		return nil, &StatusError{Code: http.StatusUnauthorized, Message: "认证格式错误"}
	}

	form := url.Values{"token": {tokenStr}}.Encode()
	introspectReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, a.endpoint, strings.NewReader(form))
	if err != nil {
		return nil, &StatusError{Code: http.StatusInternalServerError, Message: "内部错误"}
	}
	introspectReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	introspectReq.SetBasicAuth(a.clientID, a.clientSecret)

	resp, err := a.httpClient.Do(introspectReq)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, &StatusError{Code: http.StatusServiceUnavailable, Message: "认证服务响应异常"}
	}

	dec := json.NewDecoder(io.LimitReader(resp.Body, maxIntrospectResponseBytes))
	dec.UseNumber()
	var result map[string]any
	if err := dec.Decode(&result); err != nil {
		return nil, &StatusError{Code: http.StatusInternalServerError, Message: "认证响应解析失败"}
	}

	active, _ := result["active"].(bool)
	if !active {
		return nil, &StatusError{Code: http.StatusUnauthorized, Message: "Token 已失效"}
	}

	return BuildIdentityFromClaims(result, a.claimsToHeaders), nil
}
