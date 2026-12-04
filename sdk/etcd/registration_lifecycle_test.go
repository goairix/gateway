package etcd

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/goairix/gateway/sdk"
	"go.etcd.io/etcd/api/v3/etcdserverpb"
	clientv3 "go.etcd.io/etcd/client/v3"
)

type registrationKV struct {
	clientv3.KV
	put func(context.Context, string, string, ...clientv3.OpOption) (*clientv3.PutResponse, error)
}

func (kv registrationKV) Put(ctx context.Context, key, val string, opts ...clientv3.OpOption) (*clientv3.PutResponse, error) {
	return kv.put(ctx, key, val, opts...)
}

type leaseStream struct {
	id        clientv3.LeaseID
	ctx       context.Context
	responses chan *clientv3.LeaseKeepAliveResponse
}
type registrationBackend struct {
	clientv3.Lease
	beforeRevoke func(context.Context, clientv3.LeaseID)
	grants       atomic.Int64
	streams      chan leaseStream
	revoked      chan clientv3.LeaseID
	watches      chan chan clientv3.WatchResponse
}

func (b *registrationBackend) Grant(_ context.Context, _ int64) (*clientv3.LeaseGrantResponse, error) {
	return &clientv3.LeaseGrantResponse{ID: clientv3.LeaseID(b.grants.Add(1))}, nil
}
func (b *registrationBackend) KeepAlive(ctx context.Context, id clientv3.LeaseID) (<-chan *clientv3.LeaseKeepAliveResponse, error) {
	ch := make(chan *clientv3.LeaseKeepAliveResponse, 1)
	b.streams <- leaseStream{id, ctx, ch}
	return ch, nil
}
func (b *registrationBackend) Revoke(ctx context.Context, id clientv3.LeaseID) (*clientv3.LeaseRevokeResponse, error) {
	if b.beforeRevoke != nil {
		b.beforeRevoke(ctx, id)
	}
	b.revoked <- id
	return &clientv3.LeaseRevokeResponse{}, nil
}
func (b *registrationBackend) Close() error { return nil }

func registrationFixture(t *testing.T, put func(context.Context, string, string) error, opts ...Option) (*Registry, *registrationBackend) {
	t.Helper()
	b := &registrationBackend{streams: make(chan leaseStream, 16), revoked: make(chan clientv3.LeaseID, 16), watches: make(chan chan clientv3.WatchResponse, 16)}
	client := clientv3.NewCtxClient(context.Background())
	client.Lease = b
	client.KV = registrationKV{put: func(ctx context.Context, key, val string, _ ...clientv3.OpOption) (*clientv3.PutResponse, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("Put missing deadline")
		}
		if err := put(ctx, key, val); err != nil {
			return nil, err
		}
		return &clientv3.PutResponse{Header: &etcdserverpb.ResponseHeader{Revision: 17}}, nil
	}}
	client.Watcher = discoveryWatcher{watch: func(_ context.Context, key string, opts ...clientv3.OpOption) clientv3.WatchChan {
		if clientv3.OpGet(key, opts...).Rev() != 18 {
			t.Error("missing coverage between Put and Watch")
		}
		ch := make(chan clientv3.WatchResponse, 1)
		b.watches <- ch
		return ch
	}}
	o := defaultOptions()
	for _, opt := range opts {
		opt(o)
	}
	r := &Registry{client: client, opts: o}
	t.Cleanup(func() { _ = r.Close() })
	return r, b
}

func TestRegistrationDuplicatesUpdatesAndRepair(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var fail atomic.Bool
		var puts atomic.Int64
		var last atomic.Value
		r, b := registrationFixture(t, func(_ context.Context, _, val string) error {
			puts.Add(1)
			if fail.Swap(false) {
				return errors.New("put failed")
			}
			var v instanceValue
			if err := json.Unmarshal([]byte(val), &v); err != nil {
				return err
			}
			last.Store(v)
			return nil
		})
		inst := sdk.ServiceInstance{Name: "orders", ID: "one", Metadata: map[string]string{"env": "blue"}}
		var wg sync.WaitGroup
		for range 32 {
			wg.Go(func() {
				if _, err := r.Register(t.Context(), inst); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if puts.Load() != 1 || b.grants.Load() != 1 {
			t.Fatalf("duplicate calls: puts %d grants %d", puts.Load(), b.grants.Load())
		}

		inst.Version = "2"
		fail.Store(true)
		if _, err := r.Register(t.Context(), inst); err == nil {
			t.Fatal("expected update error")
		}
		del := clientv3.WatchResponse{Events: []*clientv3.Event{{Type: clientv3.EventTypeDelete}}}
		(<-b.watches) <- del
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if puts.Load() != 3 || last.Load().(instanceValue).Version != "" {
			t.Fatalf("failed update replaced prior value, puts %d", puts.Load())
		}

		got, err := r.Register(t.Context(), inst)
		if err != nil {
			t.Fatal(err)
		}
		got.Metadata["env"] = "red"
		(<-b.watches) <- del
		time.Sleep(4 * time.Second)
		synctest.Wait()
		v := last.Load().(instanceValue)
		if v.Version != "2" || v.Metadata["env"] != "blue" || b.grants.Load() != 1 || puts.Load() != 5 {
			t.Fatalf("repair = %+v, puts=%d grants=%d", v, puts.Load(), b.grants.Load())
		}
		if err := r.Deregister(t.Context(), inst); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if len(b.revoked) != 1 || <-b.revoked != 1 {
			t.Fatal("unexpected revokes")
		}
	})
}

func TestRegistrationHealthAndKeepAliveLoss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var down atomic.Bool
		var puts atomic.Int64
		var fail atomic.Bool
		r, b := registrationFixture(t, func(context.Context, string, string) error {
			puts.Add(1)
			if fail.Swap(false) {
				return errors.New("injected failure")
			}
			return nil
		}, WithHealthChecker(func(ctx context.Context) error {
			if down.Load() {
				return errors.New("down")
			}
			return nil
		}, time.Second))
		inst := sdk.ServiceInstance{Name: "orders", ID: "one"}
		if _, err := r.Register(t.Context(), inst); err != nil {
			t.Fatal(err)
		}
		s := <-b.streams
		down.Store(true)
		time.Sleep(time.Second)
		synctest.Wait()
		if s.ctx.Err() == nil {
			t.Fatal("unhealthy lease stream still running")
		}
		close(s.responses)
		time.Sleep(4 * time.Second)
		synctest.Wait()
		if b.grants.Load() != 1 || <-b.revoked != 1 {
			t.Fatal("republished while unhealthy")
		}
		down.Store(false)
		fail.Store(true)
		time.Sleep(4 * time.Second)
		synctest.Wait()
		s = <-b.streams
		if b.grants.Load() != 3 || s.id != 3 || <-b.revoked != 2 || puts.Load() != 3 {
			t.Fatal("health recovery did not clean failed grant or published twice")
		}
		close(s.responses)
		time.Sleep(4 * time.Second)
		synctest.Wait()
		if b.grants.Load() != 4 || (<-b.streams).id != 4 || <-b.revoked != 3 {
			t.Fatal("keepalive recovery lost ownership")
		}
		if err := r.Deregister(t.Context(), inst); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if b.grants.Load() != 4 || <-b.revoked != 4 {
			t.Fatal("unexpected post-deregister work")
		}
	})
}

func TestRegistrationCloseWhilePublishing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered := make(chan struct{})
		r, b := registrationFixture(t, func(ctx context.Context, key, _ string) error {
			if key == "/services/orders/slow" {
				close(entered)
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		})
		slow := sdk.ServiceInstance{Name: "orders", ID: "slow"}
		pending := make(chan error, 1)
		go func() { _, err := r.Register(t.Context(), slow); pending <- err }()
		<-entered
		timeout, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := r.Deregister(timeout, slow); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("waiting deregister returned %v", err)
		}
		if _, err := r.Register(t.Context(), sdk.ServiceInstance{Name: "orders", ID: "fast"}); err != nil {
			t.Fatal(err)
		}
		_ = r.Close()
		if !errors.Is(<-pending, context.Canceled) {
			t.Fatal("in-flight registration succeeded after close")
		}
		if len(b.revoked) != 2 || b.grants.Load() != 2 {
			t.Fatalf("leaked grants on close: grants %d revoked %d", b.grants.Load(), len(b.revoked))
		}
		if _, err := r.Register(t.Context(), slow); err == nil {
			t.Fatal("accepted after close")
		}
	})
}

func TestRegistrationDeregisterDuringProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		ended := make(chan struct{})
		r, b := registrationFixture(t, func(context.Context, string, string) error { return nil },
			WithHealthChecker(func(ctx context.Context) error { close(started); <-ctx.Done(); close(ended); return ctx.Err() }, time.Minute))
		inst := sdk.ServiceInstance{Name: "orders", ID: "one"}
		if _, err := r.Register(t.Context(), inst); err != nil {
			t.Fatal(err)
		}
		<-started
		before := time.Now()
		if err := r.Deregister(t.Context(), inst); err != nil {
			t.Fatal(err)
		}
		<-ended
		if time.Since(before) != 0 || <-b.revoked != 1 {
			t.Fatal("deregister waited for probe timeout")
		}
	})
}

func TestRegistrationWaitsForDeregister(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, b := registrationFixture(t, func(context.Context, string, string) error { return nil })
		entered, release := make(chan struct{}), make(chan struct{})
		b.beforeRevoke = func(ctx context.Context, id clientv3.LeaseID) {
			if id == 1 {
				close(entered)
				select {
				case <-release:
				case <-ctx.Done():
					t.Error("revoke timed out")
				}
			}
		}
		inst := sdk.ServiceInstance{Name: "orders", ID: "one"}
		if _, err := r.Register(t.Context(), inst); err != nil {
			t.Fatal(err)
		}
		old := <-b.streams
		result := make(chan error, 2)
		go func() { result <- r.Deregister(t.Context(), inst) }()
		<-entered
		if old.ctx.Err() == nil {
			t.Fatal("old lease still renewing")
		}
		go func() { _, err := r.Register(t.Context(), inst); result <- err }()
		synctest.Wait()
		if b.grants.Load() != 1 {
			t.Fatal("new registration started before old owner retired")
		}
		close(release)
		for range 2 {
			if err := <-result; err != nil {
				t.Fatal(err)
			}
		}
		if b.grants.Load() != 2 || (<-b.streams).id != 2 || <-b.revoked != 1 {
			t.Fatal("incorrect lease after reregister")
		}
	})
}

func TestCanceledFirstRegistrationReclaimsCommittedLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered, committed := make(chan struct{}), make(chan struct{})
		r, b := registrationFixture(t, func(context.Context, string, string) error {
			close(entered)
			<-committed
			return nil
		})
		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan error, 1)
		go func() { _, err := r.Register(ctx, sdk.ServiceInstance{Name: "orders"}); result <- err }()
		<-entered
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		close(committed)
		synctest.Wait()
		if len(b.revoked) != 1 || <-b.revoked != 1 || len(r.instances) != 0 {
			t.Fatal("abandoned registration kept its lease")
		}
	})
}

func TestRegistrationCloseFromHealthCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		done := make(chan error, 1)
		var r *Registry
		r, _ = registrationFixture(t, func(context.Context, string, string) error { return nil },
			WithHealthChecker(func(ctx context.Context) error {
				done <- r.Close()
				return ctx.Err()
			}, time.Second))
		if _, err := r.Register(t.Context(), sdk.ServiceInstance{Name: "orders", ID: "one"}); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	})
}
