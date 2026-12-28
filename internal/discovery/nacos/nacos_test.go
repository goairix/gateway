package nacos

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/goairix/gateway/internal/discovery"
	"github.com/nacos-group/nacos-sdk-go/v2/clients/naming_client"
	"github.com/nacos-group/nacos-sdk-go/v2/model"
	"github.com/nacos-group/nacos-sdk-go/v2/vo"
)

type fakeNamingClient struct {
	naming_client.INamingClient

	mu        sync.Mutex
	services  map[string][]model.Instance
	callbacks map[string]func([]model.Instance, error)
	failList  bool
	closed    bool
}

func (f *fakeNamingClient) GetAllServicesInfo(vo.GetAllServiceInfoParam) (model.ServiceList, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failList {
		return model.ServiceList{}, errors.New("nacos unavailable")
	}
	doms := make([]string, 0, len(f.services))
	for name := range f.services {
		doms = append(doms, name)
	}
	return model.ServiceList{Count: int64(len(doms)), Doms: doms}, nil
}

func (f *fakeNamingClient) SelectAllInstances(param vo.SelectAllInstancesParam) ([]model.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]model.Instance(nil), f.services[param.ServiceName]...), nil
}

func (f *fakeNamingClient) Subscribe(param *vo.SubscribeParam) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.callbacks == nil {
		f.callbacks = make(map[string]func([]model.Instance, error))
	}
	f.callbacks[param.ServiceName] = param.SubscribeCallback
	return nil
}

func (f *fakeNamingClient) Unsubscribe(param *vo.SubscribeParam) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.callbacks, param.ServiceName)
	return nil
}

func (f *fakeNamingClient) CloseClient() {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
}

func TestNacosDiscovery_SyncSubscribeAndStop(t *testing.T) {
	client := &fakeNamingClient{
		services: map[string][]model.Instance{
			"order-svc": {
				{InstanceId: "o1", Ip: "10.0.1.1", Port: 8080, Weight: 3, Healthy: true, Enable: true, Metadata: map[string]string{"version": "v2"}},
				{InstanceId: "o2", Ip: "10.0.1.2", Port: 8080, Weight: 1, Healthy: false, Enable: true},
			},
		},
	}

	d, err := newWithClient(client, &Config{RefreshInterval: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("newWithClient() error: %v", err)
	}

	instances, err := d.GetInstances("order-svc")
	if err != nil || len(instances) != 1 || instances[0].ID != "o1" || instances[0].Weight != 3 || instances[0].Version != "v2" {
		t.Fatalf("unexpected instances: %+v, err=%v", instances, err)
	}

	// Simulate real-time push update via SubscribeCallback.
	client.mu.Lock()
	cb := client.callbacks["order-svc"]
	client.mu.Unlock()
	cb([]model.Instance{
		{InstanceId: "o1", Ip: "10.0.1.1", Port: 8080, Weight: 3, Healthy: true, Enable: true},
		{InstanceId: "o2", Ip: "10.0.1.2", Port: 8080, Weight: 2, Healthy: true, Enable: true},
	}, nil)

	pushDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(pushDeadline) {
		instances, err = d.GetInstances("order-svc")
		if err == nil && len(instances) == 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err != nil || len(instances) != 2 {
		t.Fatalf("expected 2 instances after push, got %+v err=%v", instances, err)
	}

	if err := d.Ping(context.Background()); err != nil {
		t.Fatalf("Ping() error: %v", err)
	}

	// Outage preserves cached instances.
	client.mu.Lock()
	client.failList = true
	client.mu.Unlock()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !d.Inventory().Available {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if d.Inventory().Available {
		t.Fatal("expected Available=false during outage")
	}
	if cached, err := d.GetInstances("order-svc"); err != nil || len(cached) != 2 {
		t.Fatalf("cache lost during outage: %+v err=%v", cached, err)
	}

	if err := d.Stop(); err != nil {
		t.Fatalf("Stop() error: %v", err)
	}
	client.mu.Lock()
	closed := client.closed
	subs := len(client.callbacks)
	client.mu.Unlock()
	if closed || subs != 0 {
		t.Fatalf("expected external client preserved and unsubscribed, closed=%v subs=%d", closed, subs)
	}
}

func TestNacosDriverRegistered(t *testing.T) {
	if _, err := discovery.Open("nacos", nil); err == nil {
		t.Fatal("expected error for nil nacos config")
	}
}
