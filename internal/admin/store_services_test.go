package admin

import (
	"errors"
	"strings"
	"testing"

	"github.com/goairix/gateway/internal/config"
)

func TestServiceControlOperations(t *testing.T) {
	local := []byte("auth_schemes: {secret: {type: jwt, jwt: {secret: local-only}}}\n")
	remote := []byte("routes: [{name: users, prefix: /users, service: users}] # unchanged\nother: &shared !vendor {number: 002} # unchanged\ncopy: *shared\n")
	step := func(operation, instance string, weight *int) ([]config.ServiceControl, string) {
		t.Helper()
		d, err := loadDocument(local, remote, 1)
		if err != nil {
			t.Fatal(err)
		}
		diff, data, before, err := d.prepare(Change{Operation: operation, Service: "users", InstanceID: instance, Weight: weight}, nil)
		if err != nil {
			t.Fatal(operation, err)
		}
		for _, fragment := range []string{"# unchanged", "&shared", "!vendor", "002", "copy: *shared"} {
			if !strings.Contains(string(data), fragment) {
				t.Fatal(fragment, string(data))
			}
		}
		if strings.Contains(string(data), "local-only") || strings.Contains(string(before), "local-only") {
			t.Fatal("copied bootstrap secrets")
		}
		if !strings.Contains(string(before), "service_controls:") || strings.Contains(string(before), "routes:") {
			t.Fatal(string(before))
		}
		remote = data
		next, err := loadDocument(local, remote, 2)
		if err != nil {
			t.Fatal(err)
		}
		if next.Digest == d.Digest {
			t.Fatal("policy change not reflected in digest")
		}
		return next.ServiceControls, strings.Join(diff, "\n")
	}
	controls, _ := step("service_pause", "", nil)
	if len(controls) != 1 || !controls[0].Paused {
		t.Fatal(controls)
	}
	controls, _ = step("instance_offline", "[::1]:8080", nil)
	if !controls[0].Instances[0].Offline {
		t.Fatal(controls)
	}
	zero := 0
	controls, msg := step("instance_weight", "[::1]:8080", &zero)
	if *controls[0].Instances[0].Weight != 0 || !strings.Contains(msg, "0（摘流）") {
		t.Fatal(controls, msg)
	}
	controls, _ = step("service_resume", "", nil)
	if controls[0].Paused || !controls[0].Instances[0].Offline {
		t.Fatal(controls)
	}
	controls, _ = step("instance_online", "[::1]:8080", nil)
	if controls[0].Instances[0].Offline || *controls[0].Instances[0].Weight != 0 {
		t.Fatal(controls)
	}
	weight := 8
	controls, _ = step("instance_weight", "[::1]:8080", &weight)
	if *controls[0].Instances[0].Weight != 8 {
		t.Fatal(controls)
	}
	controls, _ = step("instance_weight", "[::1]:8080", nil)
	if len(controls) != 0 {
		t.Fatal(controls)
	}
}

func TestRollbackSnapshotsAreScopedToTheirSetting(t *testing.T) {
	local := []byte("routes: [{name: api, prefix: /api, service: users, timeout: 10s}]\nservice_controls: [{service: users, instances: [{id: mixed-ID, future: preserved}]}]\n")
	remote := []byte("server: {listen: ':9001'} # external change\n")
	apply := func(change Change, saved []byte) (document, []byte) {
		t.Helper()
		d, err := loadDocument(local, remote, 1)
		if err != nil {
			t.Fatal(err)
		}
		_, data, before, err := d.prepare(change, saved)
		if err != nil {
			t.Fatal(err)
		}
		remote = data
		if !strings.Contains(string(data), "# external change") {
			t.Fatal(string(data))
		}
		next, err := loadDocument(local, data, 2)
		if err != nil {
			t.Fatal(err)
		}
		return next, before
	}
	_, oldControls := apply(Change{Operation: "instance_offline", Service: "users", InstanceID: "mixed-ID"}, nil)
	_, oldRoutes := apply(Change{Route: "api", Timeout: "20s"}, nil)
	d, undoControlRollback := apply(Change{RollbackID: "saved"}, oldControls)
	if d.Routes[0].Timeout.String() != "20s" || d.ServiceControls[0].Instances[0].Offline || !strings.Contains(string(remote), "future: preserved") {
		t.Fatal(string(remote))
	}
	d, _ = apply(Change{RollbackID: "saved"}, undoControlRollback)
	if !d.ServiceControls[0].Instances[0].Offline || d.Routes[0].Timeout.String() != "20s" {
		t.Fatal(string(remote))
	}
	d, _ = apply(Change{RollbackID: "saved"}, oldRoutes)
	if !d.ServiceControls[0].Instances[0].Offline || d.Routes[0].Timeout.String() != "10s" {
		t.Fatal(string(remote))
	}
}

func TestServiceControlRejectsAmbiguousOrEmptyChanges(t *testing.T) {
	negative := -1
	local := []byte("routes: [{name: api}]")
	for _, c := range []Change{
		{Operation: "instance_offline", Service: "users"},
		{Operation: "service_pause", Service: " "},
		{Operation: "service_pause", Service: "users", Route: "api"},
		{Operation: "service_resume", Service: "users"},
		{Operation: "service_pause", Service: "users", InstanceID: "i"},
		{Operation: "service_pause", Service: "users", Weight: &negative},
		{Operation: "instance_weight", Service: "users", InstanceID: "i", Weight: &negative},
		{Operation: "instance_weight", Service: "users", InstanceID: "i"},
		{Operation: "delete", Route: "api", Service: "x"},
	} {
		d, err := loadDocument(local, nil, 2)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, err = d.prepare(c, nil); !errors.Is(err, ErrInvalid) {
			t.Fatal(c, err)
		}
	}
	remote := []byte("service_controls: [{service: x, instances: [{id: y, offline: &paused true}]}]\nother: *paused")
	d, err := loadDocument(local, remote, 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err = d.prepare(Change{Operation: "instance_online", Service: "x", InstanceID: "y"}, nil); !errors.Is(err, ErrInvalid) {
		t.Fatal("cross-section alias affected", err)
	}
}
