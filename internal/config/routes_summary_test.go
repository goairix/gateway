package config

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestRouteSummaryRedactsCanaryMatch(t *testing.T) {
	if candidates := SummarizeRoutes([]RouteConfig{{Service: "api"}})[0].CanaryServices; candidates == nil || len(candidates) != 0 {
		t.Fatalf("current-format route must report a known empty list: %#v", candidates)
	}
	routes := SummarizeRoutes([]RouteConfig{{Service: "api", Canary: []CanaryRuleConfig{
		{Service: "beta", Match: &CanaryMatch{Headers: map[string]string{"Private-Header": "secret"}}},
		{Service: "beta", Weight: 10}, {Service: "next", Weight: 20},
	}}})
	if !slices.Equal(routes[0].CanaryServices, []string{"beta", "next"}) {
		t.Fatal(routes[0])
	}
	data, err := json.Marshal(routes)
	if err != nil || strings.Contains(string(data), "Private-Header") || strings.Contains(string(data), "secret") {
		t.Fatal("route summary exposed private canary match", err)
	}
}
