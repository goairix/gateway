package admin

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goairix/gateway/router"
)

func TestCaseDifferences(t *testing.T) {
	d, err := loadDocument([]byte("routes: [{name: users, prefix: /users, service: users}]"), nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	current := &trialMatcher{&d, router.New(d.Routes)}
	empty := &trialMatcher{&d, router.New(nil)}
	u, _ := trialURL("/users/a%2Fb?x=1&x=2")
	matched := current.matchTrial(*u)
	if matched.Upstream != "/users/a%2Fb?x=1&x=2" {
		t.Fatal(matched)
	}
	miss := trialResult{Outcome: "unmatched"}
	items := []regressionCase{
		{"new regression", u.RequestURI(), matched},
		{"restored", u.RequestURI(), miss},
		{"changed drift", u.RequestURI(), trialResult{Outcome: "health"}},
		{"unchanged drift", "/missing", matched},
	}
	drift, err := compareCases(items, current, nil)
	if err != nil || len(drift) != 3 || drift[2].Name != "unchanged drift" || drift[2].Status != "drift" {
		t.Fatalf("drift: %+v %v", drift, err)
	}
	diff, err := compareCases(items, current, empty)
	if err != nil || len(diff) != 3 || diff[0].Status != "introduced" || diff[1].Status != "fixed" || diff[2].Status != "changed" {
		t.Fatalf("draft: %+v %v", diff, err)
	}
}

func TestCaseEndpointsReadOnly(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(file, []byte("routes: []"), 0600); err != nil {
		t.Fatal(err)
	}
	s := &Store{path: file}
	snap, err := s.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	h := (Console{Store: s, Operator: "admin", Password: "admin", Viewer: "view", ViewerPassword: "view"}).Handler()
	request := func(user, path, body string, code int) string {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/cases/"+path, strings.NewReader(body))
		req.SetBasicAuth(user, user)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != code {
			t.Fatalf("%s %d %s", path, w.Code, w.Body)
		}
		return w.Body.String()
	}
	for _, user := range []string{"admin", "view"} {
		request(user, "save", "{}", 403)
		request(user, "delete", "{}", 403)
	}
	request("view", "run", `{"version":"stale"}`, 409)
	body := `{"version":"` + snap.Version + `","cases":[{"name":"missing","path":"/missing","expected":{"outcome":"unmatched"}},{"name":"lost","path":"/users","expected":{"outcome":"matched"}}]}`
	var report struct {
		Total       int
		Differences []caseDifference
	}
	if err := json.Unmarshal([]byte(request("view", "run", body, 200)), &report); err != nil || report.Total != 2 || len(report.Differences) != 1 || report.Differences[0].Name != "lost" {
		t.Fatalf("%+v %v", report, err)
	}
	request("view", "run", strings.Replace(body, "/missing", "/x/../y", 1), 400)
}
