package etcd_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goairix/gateway/sdk"
	"github.com/goairix/gateway/sdk/etcd"
	"github.com/google/uuid"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// Set GATEWAY_SDK_TEST_ETCD to a disposable etcd endpoint to exercise real watches and leases.
func TestRegistrationDiscoveryLifecycle(t *testing.T) {
	endpoint := os.Getenv("GATEWAY_SDK_TEST_ETCD")
	if endpoint == "" {
		t.Skip("requires GATEWAY_SDK_TEST_ETCD")
	}
	prefix := "/gateway-sdk-tests/" + uuid.NewString() + "/"
	var healthy atomic.Bool
	healthy.Store(true)
	r, err := etcd.NewRegistry([]string{endpoint}, etcd.WithPrefix(prefix), etcd.WithTTL(3*time.Second),
		etcd.WithHealthChecker(func(context.Context) error {
			if !healthy.Load() {
				return errors.New("unhealthy")
			}
			return nil
		}, 25*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := r.Close(); err != nil {
			t.Error(err)
		}
	}()
	probe, err := clientv3.New(clientv3.Config{Endpoints: []string{endpoint}, DialTimeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	inst := sdk.ServiceInstance{Name: "orders", ID: "one", Host: "localhost", Port: 8000}
	subCtx, cancelSub := context.WithCancel(ctx)
	set, release, err := r.SubscribeInstances(subCtx, inst.Name)
	cancelSub()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	waitFor := func(label string, check func() bool) {
		t.Helper()
		for !check() {
			select {
			case <-ctx.Done():
				t.Fatalf("%s: %v", label, ctx.Err())
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	key := prefix + "orders/one"
	state := func() (int64, int64) {
		t.Helper()
		resp, err := probe.Get(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		if len(resp.Kvs) == 0 {
			return 0, 0
		}
		return resp.Kvs[0].Lease, resp.Kvs[0].ModRevision
	}
	visible := func(port int) bool {
		t.Helper()
		host, got, ok, err := set.SelectEndpoint()
		if err != nil {
			t.Fatal(err)
		}
		if port == 0 {
			return !ok
		}
		return ok && host == inst.Host && got == port
	}
	registerCtx, cancelRegister := context.WithCancel(ctx)
	_, err = r.Register(registerCtx, inst)
	cancelRegister()
	if err != nil {
		t.Fatal(err)
	}
	waitFor("registered", func() bool { return visible(8000) })
	original, rev := state()
	time.Sleep(4 * time.Second)
	if lease, updated := state(); original == 0 || lease != original || updated != rev {
		t.Fatal("canceling the initial context stopped lease renewal")
	}
	if _, err := r.Register(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if lease, updated := state(); lease == 0 || lease != original || updated != rev {
		t.Fatal("duplicate registration rewrote key or lease")
	}
	inst.Port = 8080
	if _, err := r.Register(ctx, inst); err != nil {
		t.Fatal(err)
	}
	waitFor("updated", func() bool { return visible(8080) })
	if lease, _ := state(); lease != original {
		t.Fatal("payload update replaced lease")
	}

	if _, err := probe.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	waitFor("deleted key repaired", func() bool { lease, _ := state(); return lease == original && visible(8080) })
	if _, err := probe.Revoke(ctx, clientv3.LeaseID(original)); err != nil {
		t.Fatal(err)
	}
	waitFor("lost lease replaced", func() bool { lease, _ := state(); return lease != 0 && lease != original && visible(8080) })
	healthy.Store(false)
	waitFor("unhealthy instance removed", func() bool { lease, _ := state(); return lease == 0 && visible(0) })
	inst.Port = 8090
	if _, err := r.Register(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if lease, _ := state(); lease != 0 {
		t.Fatal("updating an unhealthy instance made it discoverable")
	}
	healthy.Store(true)
	waitFor("healthy instance restored with latest payload", func() bool { return visible(8090) })
	// 重试相同的发布请求应保留运维设置的摘流状态和权重。
	resp, err := probe.Get(ctx, key)
	if err != nil || len(resp.Kvs) != 1 {
		t.Fatalf("read live registration: %v, %v", resp, err)
	}
	var record map[string]any
	if err := json.Unmarshal(resp.Kvs[0].Value, &record); err != nil {
		t.Fatal(err)
	}
	record["status"], record["weight"] = "down", 7
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	edit, err := probe.Put(ctx, key, string(data), clientv3.WithIgnoreLease())
	if err != nil {
		t.Fatal(err)
	}
	waitFor("administratively drained", func() bool { return visible(0) })
	if _, err := r.Register(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if lease, revision := state(); lease != resp.Kvs[0].Lease || revision != edit.Header.Revision {
		t.Fatal("duplicate registration overwrote administrative state")
	}
	if err := r.Deregister(ctx, inst); err != nil {
		t.Fatal(err)
	}
	waitFor("deregistered", func() bool { lease, _ := state(); return lease == 0 && visible(0) })
}

func TestSubscribedEndpointsFilterStatus(t *testing.T) {
	endpoint := os.Getenv("GATEWAY_SDK_TEST_ETCD")
	if endpoint == "" {
		t.Skip("requires GATEWAY_SDK_TEST_ETCD")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	probe, err := clientv3.New(clientv3.Config{Endpoints: []string{endpoint}})
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	prefix := "/gateway-sdk-tests/" + uuid.NewString() + "/"
	key := prefix + "orders/one"
	defer func() {
		cleanup, done := context.WithTimeout(context.Background(), 2*time.Second)
		defer done()
		_, err := probe.Delete(cleanup, key)
		if err != nil {
			t.Error(err)
		}
	}()
	put := func(status string) {
		t.Helper()
		if _, err := probe.Put(ctx, key, `{"host":"localhost","port":8080,"status":"`+status+`"}`); err != nil {
			t.Fatal(err)
		}
	}
	put("down")
	r, err := etcd.NewRegistry([]string{endpoint}, etcd.WithPrefix(prefix))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	set, release, err := r.SubscribeInstances(ctx, "orders")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	check := func(up bool) {
		t.Helper()
		for {
			host, port, ok, err := set.SelectEndpoint()
			if err != nil {
				t.Fatal(err)
			}
			if up == ok && (!ok || (host == "localhost" && port == 8080)) {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("up=%t: %v", up, set.All())
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	check(false)
	for _, status := range []string{"up", "down", "up", ""} {
		put(status)
		check(status != "down")
	}
}

func TestSDKReturnsStoredIPv6Host(t *testing.T) {
	endpoint := os.Getenv("GATEWAY_SDK_TEST_ETCD")
	if endpoint == "" {
		t.Skip("requires GATEWAY_SDK_TEST_ETCD")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	prefix := "/gateway-sdk-tests/" + uuid.NewString() + "/"
	key := prefix + "orders/one"
	probe, err := clientv3.New(clientv3.Config{Endpoints: []string{endpoint}})
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	defer func() {
		cleanup, done := context.WithTimeout(context.Background(), 2*time.Second)
		defer done()
		if _, err := probe.Delete(cleanup, key); err != nil {
			t.Error(err)
		}
	}()
	r, err := etcd.NewRegistry([]string{endpoint}, etcd.WithPrefix(prefix))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	set, release, err := r.SubscribeInstances(ctx, "orders")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for _, host := range []string{"::1", "[::1]"} {
		if _, err := probe.Put(ctx, key, `{"host":"`+host+`","port":8080}`); err != nil {
			t.Fatal(err)
		}
		for {
			got, port, ok, err := set.SelectEndpoint()
			if err != nil {
				t.Fatal(err)
			}
			if ok && got == host && port == 8080 {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatalf("stored %q, selected %q", host, got)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
}

func TestHealthCheckMayCloseRegistry(t *testing.T) {
	endpoint := os.Getenv("GATEWAY_SDK_TEST_ETCD")
	if endpoint == "" {
		t.Skip("requires GATEWAY_SDK_TEST_ETCD")
	}
	done := make(chan error, 1)
	var r *etcd.Registry
	r, err := etcd.NewRegistry([]string{endpoint}, etcd.WithPrefix("/gateway-sdk-tests/"+uuid.NewString()), etcd.WithHealthChecker(func(ctx context.Context) error {
		done <- r.Close()
		return ctx.Err()
	}, 20*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := r.Register(t.Context(), sdk.ServiceInstance{Name: "probe", Host: "localhost", Port: 80}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close called by health probe blocked")
	}
}

func TestLegacyHTTPKeyAndBracketedHost(t *testing.T) {
	endpoint := os.Getenv("GATEWAY_SDK_TEST_ETCD")
	if endpoint == "" {
		t.Skip("requires GATEWAY_SDK_TEST_ETCD")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	probe, err := clientv3.New(clientv3.Config{Endpoints: []string{endpoint}})
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	for _, prefix := range []string{"", "tenant-" + uuid.NewString() + "//services"} {
		t.Run("prefix="+prefix, func(t *testing.T) {
			r, err := etcd.NewRegistry([]string{endpoint}, etcd.WithPrefix(prefix))
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			i := sdk.ServiceInstance{Name: "sdk-test-" + uuid.NewString(), ID: "one", Host: "[::1]", Port: 8080}
			got, err := r.Register(ctx, i)
			if err != nil || got.Host != i.Host {
				t.Fatalf("Register() = %+v, %v", got, err)
			}
			key := prefix + "/" + i.Name + "/" + i.ID
			resp, err := probe.Get(ctx, key)
			if err != nil || len(resp.Kvs) != 1 {
				t.Fatalf("missing legacy key %q: %+v, %v", key, resp, err)
			}
			var wire struct{ Host string }
			if err := json.Unmarshal(resp.Kvs[0].Value, &wire); err != nil || wire.Host != i.Host {
				t.Fatalf("wire host = %q, %v", wire.Host, err)
			}
			set, release, err := r.SubscribeInstances(ctx, i.Name)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			host, port, ok, err := set.SelectEndpoint()
			if !ok || err != nil || port != i.Port || host != i.Host {
				t.Fatal(host, port, ok, err)
			}
		})
	}
}

func TestSetStatusDrainingAndRegisteredAtIntegration(t *testing.T) {
	endpoint := os.Getenv("GATEWAY_SDK_TEST_ETCD")
	if endpoint == "" {
		t.Skip("requires GATEWAY_SDK_TEST_ETCD")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	probe, err := clientv3.New(clientv3.Config{Endpoints: []string{endpoint}, DialTimeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()

	prefix := "/gateway-sdk-tests/" + uuid.NewString() + "/"
	r, err := etcd.NewRegistry([]string{endpoint}, etcd.WithPrefix(prefix), etcd.WithTTL(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	inst := sdk.ServiceInstance{Name: "orders", ID: "drain-one", Host: "127.0.0.1", Port: 8081, Weight: 2, Version: "v1"}
	registered, err := r.Register(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if registered.Status != sdk.StatusUp {
		t.Fatalf("registered status = %q, want %q", registered.Status, sdk.StatusUp)
	}

	set, err := r.GetInstances(ctx, inst.Name)
	if err != nil {
		t.Fatal(err)
	}
	waitFor := func(label string, check func() bool) {
		t.Helper()
		for !check() {
			select {
			case <-ctx.Done():
				t.Fatalf("%s: %v", label, ctx.Err())
			case <-time.After(15 * time.Millisecond):
			}
		}
	}

	waitFor("visible as up", func() bool { return len(set.All()) == 1 })
	key := prefix + inst.Name + "/" + inst.ID
	resp, err := probe.Get(ctx, key)
	if err != nil || len(resp.Kvs) != 1 {
		t.Fatalf("probe.Get(%q) = %+v, %v", key, resp, err)
	}
	initialLease := resp.Kvs[0].Lease
	var wire struct {
		Status       string `json:"status"`
		RegisteredAt string `json:"registered_at"`
	}
	if err := json.Unmarshal(resp.Kvs[0].Value, &wire); err != nil {
		t.Fatal(err)
	}
	wantTime, err := time.Parse(time.RFC3339Nano, wire.RegisteredAt)
	if err != nil {
		t.Fatalf("parse registered_at %q: %v", wire.RegisteredAt, err)
	}
	got := set.All()[0]
	if got.RegisteredAt.IsZero() || !got.RegisteredAt.Equal(wantTime) || got.Status != sdk.StatusUp {
		t.Fatalf("discovered = %+v, want status=up registered_at=%v", got, wantTime)
	}

	// 切换为 draining：保留 etcd 键与原租约，且 GetInstances 自动剔除。
	if err := r.SetStatus(ctx, registered, sdk.StatusDraining); err != nil {
		t.Fatal(err)
	}
	waitFor("filtered while draining", func() bool { return len(set.All()) == 0 })
	resp, err = probe.Get(ctx, key)
	if err != nil || len(resp.Kvs) != 1 {
		t.Fatalf("draining key missing: %+v, %v", resp, err)
	}
	if resp.Kvs[0].Lease != initialLease {
		t.Fatalf("draining replaced lease: got %d, want %d", resp.Kvs[0].Lease, initialLease)
	}
	if err := json.Unmarshal(resp.Kvs[0].Value, &wire); err != nil {
		t.Fatal(err)
	}
	if wire.Status != sdk.StatusDraining {
		t.Fatalf("etcd wire status = %q, want %q", wire.Status, sdk.StatusDraining)
	}

	// 切回 up：原租约与 RegisteredAt 保持不变，且重新可见。
	if err := r.SetStatus(ctx, registered, sdk.StatusUp); err != nil {
		t.Fatal(err)
	}
	waitFor("visible again after restore up", func() bool { return len(set.All()) == 1 })
	resp, err = probe.Get(ctx, key)
	if err != nil || len(resp.Kvs) != 1 || resp.Kvs[0].Lease != initialLease {
		t.Fatalf("restored key/lease mismatch: %+v, %v", resp, err)
	}
	if restored := set.All()[0]; !restored.RegisteredAt.Equal(wantTime) || restored.Status != sdk.StatusUp {
		t.Fatalf("restored instance = %+v, want registered_at=%v status=up", restored, wantTime)
	}
}
