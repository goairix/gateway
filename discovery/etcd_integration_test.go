package discovery

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/goairix/gateway/internal/config"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func TestHTTPInventoryTracksValidInstances(t *testing.T) {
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
	prefix := fmt.Sprintf("/gateway-discovery-tests/%d/", time.Now().UnixNano())
	defer func() {
		cleanup, done := context.WithTimeout(context.Background(), 2*time.Second)
		defer done()
		_, err := probe.Delete(cleanup, prefix, clientv3.WithPrefix())
		if err != nil {
			t.Error(err)
		}
	}()
	put := func(key, value string) {
		t.Helper()
		if _, err := probe.Put(ctx, prefix+key, value); err != nil {
			t.Fatal(err)
		}
	}
	put("orders/one", `{"host":"localhost","port":80,"status":"down","version":"v3","weight":2}`)
	put("orders/invalid", `{"address":"localhost:81","status":"up"}`)
	put("orders/grpc/sub", `{"host":"localhost","port":82}`)
	d, err := NewEtcdDiscovery(&config.EtcdConfig{Endpoints: []string{endpoint}, Prefix: prefix})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Stop()
	check := func(status string) {
		t.Helper()
		for {
			i := d.Inventory()
			route, err := d.GetInstances("orders")
			if i.Available && len(i.Services) == 1 && len(i.Services[0].Instances) == 1 {
				item := i.Services[0].Instances[0]
				if item.ID == "one" && item.Status == status && item.Version == "v3" && item.Weight == 2 && item.Port == 80 &&
					((status == "down" && err != nil) || (status == "up" && err == nil && len(route) == 1 && route[0].ID == "one")) {
					return
				}
			}
			select {
			case <-ctx.Done():
				t.Fatalf("expected %s, inventory %+v, routing %+v", status, i, route)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	check("down")
	for _, status := range []string{"up", "down", "up"} {
		put("orders/one", fmt.Sprintf(`{"host":"localhost","port":80,"status":%q,"version":"v3","weight":2}`, status))
		check(status)
	}
	put("orders/one", `{"host":"localhost","port":65536}`)
	for len(d.Inventory().Services) > 0 {
		select {
		case <-ctx.Done():
			t.Fatal("invalid replacement kept old address")
		case <-time.After(10 * time.Millisecond):
		}
	}
}
