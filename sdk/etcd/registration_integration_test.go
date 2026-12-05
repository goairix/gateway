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

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	inst := sdk.ServiceInstance{Name: "orders", ID: "one", Host: "localhost", Port: 8000}
	set, release, err := r.SubscribeInstances(ctx, inst.Name)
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
	if _, err := r.Register(ctx, inst); err != nil {
		t.Fatal(err)
	}
	waitFor("registered", func() bool { return visible(8000) })
	original, rev := state()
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
