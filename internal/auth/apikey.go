package auth

import (
	"crypto/subtle"
	"errors"
	"net/http"

	"github.com/goairix/gateway/internal/config"
)

func init() {
	Register("api_key", apiKeyDriver{})
}

type apiKeyDriver struct{}

func (apiKeyDriver) SupportsClaims() bool { return false }

func (apiKeyDriver) Validate(scheme config.AuthSchemeConfig) error {
	scheme.Type = "api_key"
	if !scheme.Usable() {
		return errors.New("API Key 认证配置不完整")
	}
	return nil
}

func (apiKeyDriver) Build(scheme config.AuthSchemeConfig) (Authenticator, error) {
	cfg := scheme.APIKey
	if cfg == nil {
		return nil, errors.New("API Key 认证配置不完整")
	}
	validKeys := make([][]byte, 0, len(cfg.Keys))
	for _, k := range cfg.Keys {
		if k != "" {
			validKeys = append(validKeys, []byte(k))
		}
	}
	if len(validKeys) == 0 {
		return nil, errors.New("API Key 认证未配置有效密钥")
	}
	return &apiKeyAuthenticator{
		header:    cfg.Header,
		query:     cfg.Query,
		validKeys: validKeys,
	}, nil
}

type apiKeyAuthenticator struct {
	header    string
	query     string
	validKeys [][]byte
}

func (a *apiKeyAuthenticator) ManagedHeaders() []string { return nil }

func (a *apiKeyAuthenticator) BypassCacheHeaders() []string {
	if a.header == "" {
		return nil
	}
	return []string{a.header}
}

func (a *apiKeyAuthenticator) Authenticate(r *http.Request) (*Identity, error) {
	var apiKey string
	if a.header != "" {
		apiKey = r.Header.Get(a.header)
	}
	if apiKey == "" && a.query != "" {
		apiKey = r.URL.Query().Get(a.query)
	}
	if apiKey == "" {
		return nil, nil
	}

	candidate := []byte(apiKey)
	matched := false
	for _, k := range a.validKeys {
		if subtle.ConstantTimeCompare(candidate, k) == 1 {
			matched = true
		}
	}
	if !matched {
		return nil, &StatusError{Code: http.StatusUnauthorized, Message: "无效的 API Key"}
	}
	return &Identity{}, nil
}
