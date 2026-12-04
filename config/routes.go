package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/spf13/viper"
)

// DecodeRoutes uses the same decoder and defaults as a gateway node.
func DecodeRoutes(document []byte) ([]RouteConfig, error) {
	v := viper.New()
	v.SetConfigType("yaml")
	if err := v.ReadConfig(bytes.NewReader(document)); err != nil {
		return nil, err
	}
	cfg, err := decodeConfig(v)
	if err != nil {
		return nil, err
	}
	return cfg.Routes, nil
}

func RouteDigest(routes []RouteConfig) string {
	if routes == nil {
		routes = []RouteConfig{}
	}
	// RouteConfig contains only JSON-compatible values.
	data, err := json.Marshal(routes)
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// RouteSummary contains the route fields that may be returned to the console.
// In particular, rewrite headers and authentication credentials are private.
type RouteSummary struct {
	Name    string `json:"name"`
	Prefix  string `json:"prefix"`
	Service string `json:"service"`
	Timeout string `json:"timeout"`
	Auth    string `json:"auth"`
}

func SummarizeRoutes(routes []RouteConfig) []RouteSummary {
	result := make([]RouteSummary, 0, len(routes))
	for _, r := range routes {
		auth := "未配置"
		if a := r.Middleware.Auth; a != nil {
			auth = a.Scheme + " / " + a.defaultMode()
			if len(a.Rules) > 0 {
				auth += fmt.Sprintf("（%d 条子路径规则）", len(a.Rules))
			}
		}
		result = append(result, RouteSummary{r.Name, r.Prefix, r.Service, r.Timeout.String(), auth})
	}
	return result
}
