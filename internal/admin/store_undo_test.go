package admin

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

type undoFixture struct {
	t      *testing.T
	remote []byte
}

func (u *undoFixture) doc() document {
	u.t.Helper()
	d, err := loadDocument([]byte("auth_schemes: {user: {type: jwt, jwt: {header: Authorization, algorithms: [HS256], secret: private-secret}}}"), u.remote, 10)
	if err != nil {
		u.t.Fatal(err)
	}
	return d
}
func (u *undoFixture) change(input string, snapshot []byte) []byte {
	u.t.Helper()
	d := u.doc()
	var r Record
	diff, data, next, err := d.prepareRelease(decodedChange(u.t, input), snapshot, &r)
	if err != nil {
		u.t.Fatal(input, err)
	}
	public, _ := json.Marshal(r)
	if strings.Contains(string(public), "private-secret") || len(diff) == 0 || r.Target == "" {
		u.t.Fatal(string(public))
	}
	u.remote = data
	return next
}
func (u *undoFixture) undo(snapshot []byte) []byte {
	return u.change(`{"rollback_id":"saved"}`, snapshot)
}
func (u *undoFixture) conflict(snapshot []byte, field string) {
	u.t.Helper()
	d := u.doc()
	_, data, _, err := d.prepareRelease(Change{RollbackID: "saved"}, snapshot, &Record{})
	if !errors.Is(err, errUndoConflict) || !strings.Contains(err.Error(), field) || len(data) != 0 || strings.Contains(err.Error(), "private-secret") {
		u.t.Fatal(data, err)
	}
}

func TestReleaseUndoMergesRoutesAndChecksFields(t *testing.T) {
	u := undoFixture{t, []byte("routes: [{name: api, prefix: /api, service: orig, timeout: '1s', future: private-secret}, {name: other, prefix: /other, service: other}]")}
	rename := u.change(`{"operation":"update","route":"api","fields":{"name":"new","timeout":"2s"}}`, nil)
	u.change(`{"operation":"update","route":"new","fields":{"service":"next"}}`, nil)
	u.change(`{"operation":"update","route":"other","fields":{"timeout":"7s"}}`, nil)
	redo := u.undo(rename)
	d := u.doc()
	if r := d.Routes[0]; r.Name != "api" || r.Timeout.String() != "1s" || r.Service != "next" || d.Routes[1].Timeout.String() != "7s" {
		t.Fatal(d.Routes)
	}
	u.undo(redo)
	if d := u.doc(); d.Routes[0].Name != "new" || d.Routes[0].Timeout.String() != "2s" {
		t.Fatal(d.Routes)
	}
	u.change(`{"route":"new","timeout":"3s"}`, nil)
	u.conflict(rename, "timeout")
}

func TestReleaseUndoCreateDeleteAndAuth(t *testing.T) {
	u := undoFixture{t, []byte("routes: [{name: api, prefix: /api, service: users, middleware: {auth: {scheme: user, rules: [{path: /public, mode: none}]}}, headers: {x-token: private-secret}}, {name: other, prefix: /other, service: other}]")}
	del := u.change(`{"operation":"delete","route":"api"}`, nil)
	u.change(`{"route":"other","timeout":"7s"}`, nil)
	undoDel := u.undo(del)
	if d := u.doc(); d.Routes[0].Name != "api" || d.Routes[0].Middleware.Auth.Rules[0].Path != "/public" || d.Routes[1].Timeout.String() != "7s" || !strings.Contains(string(u.remote), "private-secret") {
		t.Fatal(string(u.remote))
	}
	u.change(`{"route":"api","timeout":"3s"}`, nil)
	u.conflict(undoDel, "路由内容")
	auth := u.change(`{"operation":"update","route":"api","fields":{"auth_scheme":""}}`, nil)
	u.change(`{"route":"api","timeout":"6s"}`, nil)
	u.undo(auth)
	if d := u.doc(); d.Routes[0].Middleware.Auth.Rules[0].Path != "/public" || d.Routes[0].Timeout.String() != "6s" {
		t.Fatal(d.Routes)
	}
	create := u.change(`{"operation":"create","fields":{"name":"third","prefix":"/third","service":"third"}}`, nil)
	redo := u.undo(create)
	if len(u.doc().Routes) != 2 {
		t.Fatal(string(u.remote))
	}
	u.undo(redo)
	if len(u.doc().Routes) != 3 {
		t.Fatal(string(u.remote))
	}
	del = u.change(`{"operation":"delete","route":"api"}`, nil)
	u.change(`{"operation":"create","fields":{"name":"x","prefix":"/api","service":"third"}}`, nil)
	u.conflict(del, "前缀")
}

func TestReleaseUndoIndependentServiceAndInstanceFields(t *testing.T) {
	u := undoFixture{t, []byte("routes: []")}
	paused := u.change(`{"operation":"service_pause","service":"s"}`, nil)
	weight := u.change(`{"operation":"instance_weight","service":"s","instance_id":"a","weight":3}`, nil)
	u.change(`{"operation":"instance_offline","service":"s","instance_id":"a"}`, nil)
	u.undo(paused)
	redo := u.undo(weight)
	s := u.doc().ServiceControls[0]
	if s.Paused || s.Instances[0].Weight != nil || !s.Instances[0].Offline {
		t.Fatal(s)
	}
	u.undo(redo)
	u.change(`{"operation":"instance_weight","service":"s","instance_id":"a","weight":5}`, nil)
	u.conflict(weight, "weight")
}
func TestReleaseLegacySectionWarning(t *testing.T) {
	u := undoFixture{t, []byte("routes: [{name: api, timeout: 1s}]")}
	d := u.doc()
	var rec Record
	out, _, _, err := d.prepareRelease(Change{RollbackID: "saved"}, []byte("[{name: api, timeout: 2s}]"), &rec)
	if err != nil || rec.Scope != "section" || !strings.Contains(out[0], "整个路由配置段") {
		t.Fatal(rec, out, err)
	}
}

func TestReleaseUndoKeepsUnrelatedYAMLAndBlocksDanglingAlias(t *testing.T) {
	u := undoFixture{t, []byte("routes:\n - name: api\n   timeout: '1s' # unit-test-secret\n   header: !vendor 002 # keep\nother: &v keep\ncopy: *v\n")}
	d := u.doc()
	var rec Record
	_, data, snapshot, err := d.prepareRelease(Change{Route: "api", Timeout: "2s"}, nil, &rec)
	if err != nil {
		t.Fatal(err)
	}
	metadata, _ := json.Marshal(rec)
	if strings.Contains(string(metadata), "unit-test-secret") {
		t.Fatal(string(metadata))
	}
	u.remote = data
	redo := u.undo(snapshot)
	for _, part := range []string{"!vendor 002 # keep", "'1s' # unit-test-secret", "copy: *v"} {
		if !strings.Contains(string(u.remote), part) {
			t.Fatal(string(u.remote))
		}
	}
	u.remote = []byte(strings.Replace(string(u.remote), "'1s'", "&used '1s'", 1) + "mirror: *used\n")
	u.conflict(redo, "timeout")
}

func TestReleaseUndoConflictsOnClaimedNameAndRenamedTarget(t *testing.T) {
	u := undoFixture{t, []byte("routes: [{name: a, prefix: /a, service: svc}]")}
	rename := u.change(`{"route":"a","operation":"update","fields":{"name":"b"}}`, nil)
	fresh := u.change(`{"operation":"create","fields":{"name":"a","prefix":"/new","service":"svc"}}`, nil)
	u.conflict(rename, "名称已被占用")
	u.undo(fresh)
	u.change(`{"route":"b","operation":"update","fields":{"name":"c"}}`, nil)
	u.conflict(rename, "改名")
}
