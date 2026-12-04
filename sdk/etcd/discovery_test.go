package etcd

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goairix/gateway/sdk"
	"go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
)

type discoveryKV struct {
	clientv3.KV
	get func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error)
}

func (kv discoveryKV) Get(ctx context.Context, key string, opts ...clientv3.OpOption) (*clientv3.GetResponse, error) {
	return kv.get(ctx, key, opts...)
}

type discoveryWatcher struct {
	clientv3.Watcher
	watch func(context.Context, string, ...clientv3.OpOption) clientv3.WatchChan
}

func (w discoveryWatcher) Watch(ctx context.Context, key string, opts ...clientv3.OpOption) clientv3.WatchChan {
	return w.watch(ctx, key, opts...)
}

func (w discoveryWatcher) Close() error { return nil }

func newDiscoveryTestRegistry(t *testing.T, kv discoveryKV, watcher discoveryWatcher) *Registry {
	t.Helper()
	client := clientv3.NewCtxClient(context.Background())
	client.KV = kv
	client.Watcher = watcher
	r := &Registry{client: client, opts: defaultOptions()}
	r.opts.prefix = "/custom/"
	t.Cleanup(func() {
		if err := r.Close(); err != nil && !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	})
	return r
}

func discoveryResponse(revision int64, records map[string]string) *clientv3.GetResponse {
	resp := &clientv3.GetResponse{Header: &etcdserverpb.ResponseHeader{Revision: revision}}
	for key, value := range records {
		resp.Kvs = append(resp.Kvs, &mvccpb.KeyValue{Key: []byte(key), Value: []byte(value)})
	}
	return resp
}

func TestGetInstancesCache(t *testing.T) {
	var gets, watches atomic.Int32
	watchStarted := make(chan struct{})
	events := make(chan clientv3.WatchResponse, 4)
	r := newDiscoveryTestRegistry(t, discoveryKV{get: func(_ context.Context, key string, opts ...clientv3.OpOption) (*clientv3.GetResponse, error) {
		gets.Add(1)
		if end := string(clientv3.OpGet(key, opts...).RangeBytes()); key != "/custom/orders/" || end != "/custom/orders0" {
			t.Errorf("unexpected query range [%q, %q)", key, end)
		}
		return discoveryResponse(10, map[string]string{
			"/custom/orders/one":          `{"status":"up","host":"127.0.0.1","port":8080,"weight":2,"version":"v2","metadata":{"env":"test"}}`,
			"/custom/orders/two":          `{"host":"127.0.0.2","port":8080}`,
			"/custom/orders/down":         `{"status":"down"}`,
			"/custom/orders/bad":          `invalid`,
			"/custom/orders/internal/one": `{"service_name":"orders/internal","status":"up","host":"127.0.0.1","port":8080}`,
			"/custom/other/one":           `{"status":"up","host":"127.0.0.1","port":8080}`,
		}), nil
	}}, discoveryWatcher{watch: func(_ context.Context, key string, opts ...clientv3.OpOption) clientv3.WatchChan {
		watches.Add(1)
		op := clientv3.OpGet(key, opts...)
		if key != "/custom/orders/" || string(op.RangeBytes()) != "/custom/orders0" || op.Rev() != 11 {
			t.Errorf("watch must start at snapshot revision + 1, got %q revision %d", key, op.Rev())
		}
		close(watchStarted)
		return events
	}})
	var registry sdk.Registry = r
	want := []sdk.ServiceInstance{
		{Name: "orders", ID: "one", Host: "127.0.0.1", Port: 8080, Weight: 2, Version: "v2", Metadata: map[string]string{"env": "test"}},
		{Name: "orders", ID: "two", Host: "127.0.0.2", Port: 8080},
	}
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			set, err := registry.GetInstances(context.Background(), "orders")
			if err != nil {
				t.Error(err)
				return
			}
			got := set.All()
			sort.Slice(got, func(i, j int) bool { return got[i].ID < got[j].ID })
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("GetInstances() = %+v, %v; want %+v", got, err, want)
				return
			}
			got[0].Host = "changed"
			got[0].Metadata["env"] = "changed"
		}()
	}
	wg.Wait()
	retained, err := registry.GetInstances(context.Background(), "orders")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		set, err := registry.GetInstances(context.Background(), "orders")
		if err != nil || set != retained {
			t.Fatalf("GetInstances must reuse the live set: %v", err)
		}
		selected, err := set.Select(sdk.RoundRobin)
		if err != nil || selected == nil || selected.ID != []string{"one", "two"}[i%2] {
			t.Fatalf("GetInstances reset selection state: %v, %v", selected, err)
		}
	}
	select {
	case <-watchStarted:
	case <-time.After(time.Second):
		t.Fatal("watch did not start")
	}
	if gets.Load() != 1 || watches.Load() != 1 {
		t.Fatalf("got %d queries and %d watches", gets.Load(), watches.Load())
	}
	events <- clientv3.WatchResponse{Events: []*clientv3.Event{
		{Type: clientv3.EventTypePut, Kv: &mvccpb.KeyValue{Key: []byte("/custom/orders/one"), Value: []byte(`{"status":"down"}`)}},
		{Type: clientv3.EventTypeDelete, Kv: &mvccpb.KeyValue{Key: []byte("/custom/orders/two")}},
		{Type: clientv3.EventTypeDelete, Kv: &mvccpb.KeyValue{Key: []byte("/custom/orders/internal/one")}},
	}}
	awaitInstances(t, r, "orders", func(got []sdk.ServiceInstance) bool { return len(got) == 0 })
	if selected, err := retained.Select(sdk.RoundRobin); selected != nil || err != nil || len(retained.All()) != 0 {
		t.Fatalf("retained set still contains removed instances: %v, %v", selected, err)
	}
	events <- clientv3.WatchResponse{Events: []*clientv3.Event{
		{Type: clientv3.EventTypePut, Kv: &mvccpb.KeyValue{Key: []byte("/custom/orders/one"), Value: []byte(`{"status":"up","host":"127.0.0.1","port":9000}`)}},
	}}
	awaitInstances(t, r, "orders", func(got []sdk.ServiceInstance) bool { return len(got) == 1 && got[0].Port == 9000 })
	if selected, err := retained.Select(sdk.WeightedRoundRobin); err != nil || selected == nil || selected.Port != 9000 {
		t.Fatalf("retained set did not receive watch update: %v, %v", selected, err)
	}
	events <- clientv3.WatchResponse{Events: []*clientv3.Event{
		{Type: clientv3.EventTypePut, Kv: &mvccpb.KeyValue{Key: []byte("/custom/orders/one"), Value: []byte(`invalid`)}},
	}}
	awaitInstances(t, r, "orders", func(got []sdk.ServiceInstance) bool { return len(got) == 0 })
}

func awaitInstances(t *testing.T, r *Registry, name string, check func([]sdk.ServiceInstance) bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	for {
		set, err := r.GetInstances(ctx, name)
		var got []sdk.ServiceInstance
		if err == nil {
			got = set.All()
		}
		if err == nil && check(got) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("cache did not converge for %q: %+v, %v", name, got, err)
		case <-time.After(time.Millisecond):
		}
	}
}

func TestDiscoveryLoadsOnlyRequestedServices(t *testing.T) {
	var mu sync.Mutex
	queries := make(map[string]int)
	watches := make(map[string]context.Context)
	watchStarted := make(chan string, 3)
	blocked := make(chan struct{})
	r := newDiscoveryTestRegistry(t, discoveryKV{get: func(ctx context.Context, key string, opts ...clientv3.OpOption) (*clientv3.GetResponse, error) {
		mu.Lock()
		queries[key]++
		mu.Unlock()
		if key == "/custom/slow/" {
			close(blocked)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		if key != "/custom/orders/" && key != "/custom/orders/internal/" && key != "/custom/missing/" {
			t.Errorf("queried unrequested prefix %q", key)
		}
		if key == "/custom/missing/" {
			return discoveryResponse(10, nil), nil
		}
		return discoveryResponse(10, map[string]string{
			key + "one": `{"status":"up","host":"127.0.0.1","port":8080}`,
		}), nil
	}}, discoveryWatcher{watch: func(ctx context.Context, key string, opts ...clientv3.OpOption) clientv3.WatchChan {
		mu.Lock()
		if _, exists := watches[key]; exists {
			t.Errorf("duplicate watch for %q", key)
		}
		watches[key] = ctx
		mu.Unlock()
		watchStarted <- key
		return make(chan clientv3.WatchResponse)
	}})
	if len(queries) != 0 || len(watches) != 0 {
		t.Fatal("discovery started before GetInstances")
	}
	slowDone := make(chan struct{})
	go func() {
		defer close(slowDone)
		_, _ = r.GetInstances(context.Background(), "slow")
	}()
	select {
	case <-blocked:
	case <-time.After(time.Second):
		t.Fatal("slow query did not start")
	}
	for _, name := range []string{"orders", "orders/internal", "missing"} {
		for i := 0; i < 2; i++ {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			set, err := r.GetInstances(ctx, name)
			cancel()
			if err != nil || set == nil {
				t.Fatalf("GetInstances(%q) = %v, %v", name, set, err)
			}
			got := set.All()
			if name == "missing" {
				if len(got) != 0 {
					t.Fatalf("missing service returned %+v", got)
				}
			} else if len(got) != 1 || got[0].Name != name || got[0].ID != "one" {
				t.Fatalf("wrong service cached for %q: %+v", name, got)
			}
		}
		select {
		case key := <-watchStarted:
			if key != "/custom/"+name+"/" {
				t.Fatalf("watched %q instead of requested service %q", key, name)
			}
		case <-time.After(time.Second):
			t.Fatal("watch did not start")
		}
	}
	if err := r.Close(); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	<-slowDone
	mu.Lock()
	defer mu.Unlock()
	want := map[string]int{"/custom/slow/": 1, "/custom/orders/": 1, "/custom/orders/internal/": 1, "/custom/missing/": 1}
	if !reflect.DeepEqual(queries, want) {
		t.Fatalf("queries = %v, want %v", queries, want)
	}
	for key, ctx := range watches {
		if ctx.Err() == nil {
			t.Errorf("Close left watch running for %q", key)
		}
	}
}

func TestGetInstancesQueryFailure(t *testing.T) {
	queryErr := errors.New("etcd unavailable")
	var gets atomic.Int32
	r := newDiscoveryTestRegistry(t, discoveryKV{get: func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
		if gets.Add(1) == 1 {
			return nil, queryErr
		}
		return discoveryResponse(20, nil), nil
	}}, discoveryWatcher{watch: func(context.Context, string, ...clientv3.OpOption) clientv3.WatchChan {
		return make(chan clientv3.WatchResponse)
	}})
	for i := 0; i < 64; i++ {
		if _, err := r.GetInstances(context.Background(), "orders"); !errors.Is(err, queryErr) {
			t.Fatalf("query error not preserved: %v", err)
		}
	}
	if gets.Load() != 1 {
		t.Fatalf("failed query repeated %d times", gets.Load())
	}
	awaitInstances(t, r, "orders", func(got []sdk.ServiceInstance) bool { return got != nil && len(got) == 0 })
}

func TestDiscoveryInvalidEndpoints(t *testing.T) {
	for _, value := range []string{"null", "{}", `{"host":" ","port":8080}`, `{"host":"127.0.0.1","port":0}`, `{"host":"127.0.0.1","port":-1}`, `{"host":"127.0.0.1","port":65536}`} {
		t.Run(value, func(t *testing.T) {
			r := newDiscoveryTestRegistry(t, discoveryKV{get: func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
				return discoveryResponse(1, map[string]string{"/custom/orders/bad": value}), nil
			}}, discoveryWatcher{watch: func(context.Context, string, ...clientv3.OpOption) clientv3.WatchChan {
				return make(chan clientv3.WatchResponse)
			}})
			set, err := r.GetInstances(context.Background(), "orders")
			if err != nil {
				t.Fatal(err)
			}
			if instance, err := set.Select(); instance != nil || err != nil {
				t.Fatalf("invalid endpoint was selected: %+v, %v", instance, err)
			}
		})
	}
}

func TestDiscoveryWatchBatch(t *testing.T) {
	d := &serviceDiscovery{name: "orders", prefix: "/services/orders/", set: sdk.NewInstanceSet(nil), instances: make(map[string]sdk.ServiceInstance)}
	put := &clientv3.Event{Type: clientv3.EventTypePut, Kv: &mvccpb.KeyValue{Key: []byte("/services/orders/one"), Value: []byte(`{"host":"localhost","port":8080}`)}}
	remove := &clientv3.Event{Type: clientv3.EventTypeDelete, Kv: &mvccpb.KeyValue{Key: put.Kv.Key}}
	d.applyEvents([]*clientv3.Event{remove, put})
	if selected, err := d.set.Select(); err != nil || selected == nil || selected.ID != "one" {
		t.Fatalf("last PUT was lost: %+v, %v", selected, err)
	}
	d.applyEvents([]*clientv3.Event{put, remove})
	if len(d.set.All()) != 0 {
		t.Fatal("last DELETE was lost")
	}
	d.applyEvents([]*clientv3.Event{put})
	d.applyEvents([]*clientv3.Event{{Type: clientv3.EventTypePut, Kv: &mvccpb.KeyValue{Key: put.Kv.Key, Value: []byte(`{"host":"localhost","port":0}`)}}})
	if len(d.set.All()) != 0 {
		t.Fatal("invalid endpoint update remained selectable")
	}
}

func TestDiscoveryCanceledCallDoesNotStartWorker(t *testing.T) {
	r := newDiscoveryTestRegistry(t, discoveryKV{get: func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
		t.Error("canceled call queried etcd")
		return nil, context.Canceled
	}}, discoveryWatcher{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.GetInstances(ctx, "orders"); !errors.Is(err, context.Canceled) {
		t.Fatalf("GetInstances() error = %v", err)
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.discovery) != 0 {
		t.Fatal("canceled call retained a discovery worker")
	}
}

func TestDiscoveryResync(t *testing.T) {
	for _, compacted := range []bool{false, true} {
		name := "closed watch"
		if compacted {
			name = "compacted history"
		}
		t.Run(name, func(t *testing.T) {
			var gets, watches atomic.Int32
			watchStarted := make(chan struct{})
			events := make(chan clientv3.WatchResponse, 1)
			r := newDiscoveryTestRegistry(t, discoveryKV{get: func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
				switch gets.Add(1) {
				case 1:
					return discoveryResponse(10, map[string]string{"/custom/orders/old": `{"status":"up","host":"127.0.0.1","port":8080}`}), nil
				case 2:
					return nil, errors.New("temporary outage")
				default:
					return discoveryResponse(30, map[string]string{"/custom/orders/new": `{"status":"up","host":"127.0.0.1","port":8080}`}), nil
				}
			}}, discoveryWatcher{watch: func(_ context.Context, key string, opts ...clientv3.OpOption) clientv3.WatchChan {
				if watches.Add(1) == 1 {
					close(watchStarted)
					return events
				}
				if rev := clientv3.OpGet(key, opts...).Rev(); rev != 31 {
					t.Errorf("resumed at revision %d, want 31", rev)
				}
				return make(chan clientv3.WatchResponse)
			}})
			awaitInstances(t, r, "orders", func(got []sdk.ServiceInstance) bool { return len(got) == 1 && got[0].ID == "old" })
			select {
			case <-watchStarted:
			case <-time.After(time.Second):
				t.Fatal("watch did not start")
			}
			if compacted {
				events <- clientv3.WatchResponse{Canceled: true, CompactRevision: 20}
			} else {
				close(events)
			}
			awaitInstances(t, r, "orders", func(got []sdk.ServiceInstance) bool {
				return gets.Load() >= 2 && len(got) == 1 && got[0].ID == "old"
			})
			awaitInstances(t, r, "orders", func(got []sdk.ServiceInstance) bool { return len(got) == 1 && got[0].ID == "new" })
		})
	}
}

func TestDiscoveryCallerCancellation(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	r := newDiscoveryTestRegistry(t, discoveryKV{get: func(ctx context.Context, _ string, _ ...clientv3.OpOption) (*clientv3.GetResponse, error) {
		close(started)
		select {
		case <-release:
			return discoveryResponse(1, nil), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}, discoveryWatcher{watch: func(context.Context, string, ...clientv3.OpOption) clientv3.WatchChan {
		return make(chan clientv3.WatchResponse)
	}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := r.GetInstances(ctx, "orders")
		done <- err
	}()
	<-started
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected cancellation, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled caller remained blocked")
	}
	close(release)
	awaitInstances(t, r, "orders", func(got []sdk.ServiceInstance) bool { return got != nil && len(got) == 0 })
}

func TestDiscoveryClose(t *testing.T) {
	for _, duringQuery := range []bool{true, false} {
		name := "watching"
		if duringQuery {
			name = "loading"
		}
		t.Run(name, func(t *testing.T) {
			started := make(chan context.Context, 1)
			r := newDiscoveryTestRegistry(t, discoveryKV{get: func(ctx context.Context, _ string, _ ...clientv3.OpOption) (*clientv3.GetResponse, error) {
				if duringQuery {
					started <- ctx
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return discoveryResponse(1, nil), nil
			}}, discoveryWatcher{watch: func(ctx context.Context, _ string, _ ...clientv3.OpOption) clientv3.WatchChan {
				started <- ctx
				return make(chan clientv3.WatchResponse)
			}})
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = r.GetInstances(context.Background(), "orders")
			}()
			var workerCtx context.Context
			select {
			case workerCtx = <-started:
			case <-time.After(time.Second):
				t.Fatal("worker did not start")
			}
			if err := r.Close(); err != nil && !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			if workerCtx.Err() == nil {
				t.Fatal("Close left discovery running")
			}
			if len(r.discovery) != 0 {
				t.Fatal("Close retained discovery caches")
			}
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("Close left caller blocked")
			}
			if _, err := r.GetInstances(context.Background(), "orders"); !errors.Is(err, context.Canceled) {
				t.Fatalf("closed registry restarted discovery: %v", err)
			}
		})
	}
}

func TestSubscribeInstancesLifecycle(t *testing.T) {
	var gets atomic.Int32
	watches := make(chan context.Context, 2)
	r := newDiscoveryTestRegistry(t, discoveryKV{get: func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
		gets.Add(1)
		return discoveryResponse(1, nil), nil
	}}, discoveryWatcher{watch: func(ctx context.Context, _ string, _ ...clientv3.OpOption) clientv3.WatchChan {
		watches <- ctx
		return nil
	}})
	subscribe := func() (*sdk.InstanceSet, func()) {
		t.Helper()
		set, release, err := r.SubscribeInstances(t.Context(), "orders")
		if err != nil {
			t.Fatal(err)
		}
		return set, release
	}
	waitWatch := func() context.Context {
		t.Helper()
		select {
		case ctx := <-watches:
			return ctx
		case <-time.After(time.Second):
			t.Fatal("watch did not start")
			return nil
		}
	}
	first, releaseFirst := subscribe()
	firstWatch := waitWatch()
	second, releaseSecond := subscribe()
	releaseFirst()
	releaseFirst()
	if first != second || gets.Load() != 1 || firstWatch.Err() != nil {
		t.Fatal("subscribers did not retain one shared watch")
	}
	releaseSecond()
	if firstWatch.Err() == nil || len(r.discovery) != 0 {
		t.Fatal("last subscriber left the watch running")
	}
	third, releaseThird := subscribe()
	thirdWatch := waitWatch()
	legacy, err := r.GetInstances(t.Context(), "orders")
	releaseThird()
	if err != nil || legacy != third || first == third || gets.Load() != 2 || thirdWatch.Err() != nil {
		t.Fatalf("legacy caller did not retain the new shared watch: %v", err)
	}
	_, releaseAfterClose := subscribe()
	if err := r.Close(); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	releaseAfterClose()
	if thirdWatch.Err() == nil {
		t.Fatal("Close left a shared watch running")
	}
	if _, _, err := r.SubscribeInstances(t.Context(), "orders"); !errors.Is(err, context.Canceled) {
		t.Fatalf("subscribe after Close: %v", err)
	}
}

func TestSubscribeInstancesUnsuccessfulLoad(t *testing.T) {
	unavailable := errors.New("unavailable")
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"failed", unavailable},
		{"canceled", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r := newDiscoveryTestRegistry(t, discoveryKV{get: func(query context.Context, _ string, _ ...clientv3.OpOption) (*clientv3.GetResponse, error) {
				if tc.err == context.Canceled {
					cancel()
					<-query.Done()
					return nil, query.Err()
				}
				return nil, unavailable
			}}, discoveryWatcher{})
			set, release, err := r.SubscribeInstances(ctx, "orders")
			if !errors.Is(err, tc.err) || set != nil || release != nil || len(r.discovery) != 0 {
				t.Fatalf("unsuccessful subscription retained state: %v", err)
			}
			r.discoveryWG.Wait()
		})
	}
}

func TestGetInstancesPinnedCacheUsesReadLock(t *testing.T) {
	r := newDiscoveryTestRegistry(t, discoveryKV{get: func(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
		return discoveryResponse(1, nil), nil
	}}, discoveryWatcher{watch: func(context.Context, string, ...clientv3.OpOption) clientv3.WatchChan { return nil }})
	want, err := r.GetInstances(t.Context(), "orders")
	if err != nil {
		t.Fatal(err)
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	done := make(chan bool, 1)
	go func() {
		set, err := r.GetInstances(t.Context(), "orders")
		done <- err == nil && set == want
	}()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("cached lookup lost the pinned set")
		}
	case <-time.After(time.Second):
		t.Fatal("cached lookup blocked behind another reader")
	}
}
