package k8s

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/goairix/gateway/sdk"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func boolPtr(v bool) *bool    { return &v }
func int32Ptr(v int32) *int32 { return &v }
func strPtr(v string) *string { return &v }

func TestK8sSDK_DiscoveryAndReadOnlyRegistration(t *testing.T) {
	slice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "user-svc-1",
			Namespace:   "prod",
			Labels:      map[string]string{discoveryv1.LabelServiceName: "user-svc"},
			Annotations: map[string]string{annotationWeight: "3", annotationVersion: "v1.2"},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports: []discoveryv1.EndpointPort{
			{Name: strPtr("grpc"), Port: int32Ptr(9090)},
			{Name: strPtr("http"), Port: int32Ptr(8080)},
		},
		Endpoints: []discoveryv1.Endpoint{
			{
				Addresses:  []string{"10.244.1.10"},
				Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(true)},
				TargetRef:  &corev1.ObjectReference{Name: "user-pod-1"},
			},
			{
				Addresses:  []string{"10.244.1.11"},
				Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(false), Serving: boolPtr(true), Terminating: boolPtr(true)},
				TargetRef:  &corev1.ObjectReference{Name: "user-pod-2"},
			},
		},
	}

	client := fake.NewSimpleClientset(slice)
	reg, err := NewWithClient(client, WithNamespace("prod"), WithPortName("http"), WithTimeout(5*time.Second))
	if err != nil {
		t.Fatalf("NewWithClient() error: %v", err)
	}
	defer reg.Close()

	// Registration mutations must return ErrRegistrationNotSupported.
	if _, err := reg.Register(context.Background(), sdk.ServiceInstance{Name: "user-svc"}); !errors.Is(err, sdk.ErrRegistrationNotSupported) {
		t.Fatalf("Register() got %v, want ErrRegistrationNotSupported", err)
	}
	if err := reg.Deregister(context.Background(), sdk.ServiceInstance{Name: "user-svc", ID: "x"}); !errors.Is(err, sdk.ErrRegistrationNotSupported) {
		t.Fatalf("Deregister() got %v, want ErrRegistrationNotSupported", err)
	}
	if err := reg.SetStatus(context.Background(), sdk.ServiceInstance{Name: "user-svc", ID: "x"}, sdk.StatusDraining); !errors.Is(err, sdk.ErrRegistrationNotSupported) {
		t.Fatalf("SetStatus() got %v, want ErrRegistrationNotSupported", err)
	}

	set, err := reg.GetInstances(context.Background(), "user-svc")
	if err != nil {
		t.Fatalf("GetInstances() error: %v", err)
	}
	all := set.All()
	if len(all) != 1 || all[0].Host != "10.244.1.10" || all[0].Port != 8080 || all[0].Weight != 3 || all[0].Version != "v1.2" {
		t.Fatalf("unexpected initial instances: %+v", all)
	}

	// Dynamic EndpointSlice update propagates to existing InstanceSet.
	_, err = client.DiscoveryV1().EndpointSlices("prod").Create(context.Background(), &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "user-svc-2",
			Namespace: "prod",
			Labels:    map[string]string{discoveryv1.LabelServiceName: "user-svc"},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports:       []discoveryv1.EndpointPort{{Name: strPtr("http"), Port: int32Ptr(8080)}},
		Endpoints:   []discoveryv1.Endpoint{{Addresses: []string{"10.244.1.20"}, Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(true)}}},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("Create EndpointSlice error: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(set.All()) == 2 {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for 2 instances, got %+v", set.All())
}
