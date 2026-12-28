package nacos

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/goairix/gateway/sdk"
	"github.com/nacos-group/nacos-sdk-go/v2/clients/naming_client"
	"github.com/nacos-group/nacos-sdk-go/v2/model"
	"github.com/nacos-group/nacos-sdk-go/v2/vo"
)

type fakeNamingClient struct {
	naming_client.INamingClient

	mu        sync.Mutex
	instances map[string][]model.Instance
	callbacks map[string]func([]model.Instance, error)
	closed    bool
}

func (f *fakeNamingClient) RegisterInstance(param vo.RegisterInstanceParam) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.instances == nil {
		f.instances = make(map[string][]model.Instance)
	}
	f.instances[param.ServiceName] = append(f.instances[param.ServiceName], model.Instance{
		InstanceId: param.Metadata["instance_id"],
		Ip:         param.Ip,
		Port:       param.Port,
		Weight:     param.Weight,
		Enable:     param.Enable,
		Healthy:    param.Healthy,
		Metadata:   param.Metadata,
	})
	return true, nil
}

func (f *fakeNamingClient) UpdateInstance(param vo.UpdateInstanceParam) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	list := f.instances[param.ServiceName]
	for i := range list {
		if list[i].Ip == param.Ip && list[i].Port == param.Port {
			list[i].Enable = param.Enable
			list[i].Weight = param.Weight
			list[i].Metadata = param.Metadata
		}
	}
	f.instances[param.ServiceName] = list
	return true, nil
}

func (f *fakeNamingClient) DeregisterInstance(param vo.DeregisterInstanceParam) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	list := f.instances[param.ServiceName]
	out := list[:0]
	for _, item := range list {
		if item.Ip == param.Ip && item.Port == param.Port {
			continue
		}
		out = append(out, item)
	}
	f.instances[param.ServiceName] = out
	return true, nil
}

func (f *fakeNamingClient) SelectAllInstances(param vo.SelectAllInstancesParam) ([]model.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]model.Instance(nil), f.instances[param.ServiceName]...), nil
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

func TestNacosSDK_RegisterSetStatusSubscribeAndClose(t *testing.T) {
	client := &fakeNamingClient{}
	reg := newWithClient(client, defaultOptions())

	inst, err := reg.Register(context.Background(), sdk.ServiceInstance{
		Name:    "order-svc",
		ID:      "ord-1",
		Host:    "10.0.1.10",
		Port:    8082,
		Weight:  5,
		Version: "v2.0",
	})
	if err != nil {
		t.Fatalf("Register() error: %v", err)
	}

	if err := reg.SetStatus(context.Background(), inst, "invalid"); err == nil {
		t.Fatal("expected error for invalid status")
	}

	set, release, err := reg.SubscribeInstances(context.Background(), "order-svc")
	if err != nil {
		t.Fatalf("SubscribeInstances() error: %v", err)
	}
	all := set.All()
	if len(all) != 1 || all[0].ID != "ord-1" || all[0].Weight != 5 || all[0].Version != "v2.0" {
		t.Fatalf("unexpected initial instances: %+v", all)
	}

	// Callback error must preserve cached instances
	client.mu.Lock()
	cb := client.callbacks["order-svc"]
	client.mu.Unlock()
	cb(nil, errors.New("push glitch"))
	if len(set.All()) != 1 {
		t.Fatalf("cache lost on callback error: %+v", set.All())
	}

	// SetStatus(draining) sets Enable=false and updates metadata
	if err := reg.SetStatus(context.Background(), inst, sdk.StatusDraining); err != nil {
		t.Fatalf("SetStatus(draining) error: %v", err)
	}
	client.mu.Lock()
	cur := append([]model.Instance(nil), client.instances["order-svc"]...)
	client.mu.Unlock()
	if len(cur) != 1 || cur[0].Enable || cur[0].Metadata["status"] != sdk.StatusDraining {
		t.Fatalf("unexpected updated nacos instance: %+v", cur)
	}
	cb(cur, nil)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(set.All()) == 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if len(set.All()) != 0 {
		t.Fatalf("draining instance still in InstanceSet: %+v", set.All())
	}

	release()
	unsubDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(unsubDeadline) {
		client.mu.Lock()
		n := len(client.callbacks)
		client.mu.Unlock()
		if n == 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	client.mu.Lock()
	subsAfterRelease := len(client.callbacks)
	client.mu.Unlock()
	if subsAfterRelease != 0 {
		t.Fatalf("expected unsubscribed after release, got %d", subsAfterRelease)
	}

	if err := reg.Close(); err != nil {
		t.Fatalf("Close() error: %v", err)
	}
	client.mu.Lock()
	closed := client.closed
	remaining := len(client.instances["order-svc"])
	client.mu.Unlock()
	if closed || remaining != 0 {
		t.Fatalf("expected external client preserved & instance deregistered, closed=%v remaining=%d", closed, remaining)
	}
}
