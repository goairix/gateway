package k8s

import (
	"context"
	"testing"
	"time"

	"github.com/goairix/gateway/internal/discovery"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func boolPtr(v bool) *bool    { return &v }
func int32Ptr(v int32) *int32 { return &v }
func strPtr(v string) *string { return &v }

func TestK8sDiscovery_EndpointSliceWatchAndStatus(t *testing.T) {
	slice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "user-svc-abc",
			Namespace: "prod",
			Labels: map[string]string{
				discoveryv1.LabelServiceName: "user-svc",
			},
			Annotations: map[string]string{
				annotationWeight:  "4",
				annotationVersion: "v1.5",
			},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports: []discoveryv1.EndpointPort{
			{Name: strPtr("grpc"), Port: int32Ptr(9090)},
			{Name: strPtr("http"), Port: int32Ptr(8080)},
		},
		Endpoints: []discoveryv1.Endpoint{
			{
				Addresses:  []string{"10.244.0.10"},
				Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(true)},
				TargetRef:  &corev1.ObjectReference{Name: "user-pod-1"},
			},
			{
				Addresses:  []string{"10.244.0.11"},
				Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(false), Serving: boolPtr(true), Terminating: boolPtr(true)},
				TargetRef:  &corev1.ObjectReference{Name: "user-pod-2"},
			},
			{
				Addresses:  []string{"10.244.0.12"},
				Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(false)},
				TargetRef:  &corev1.ObjectReference{Name: "user-pod-3"},
			},
		},
	}

	client := fake.NewSimpleClientset(slice)
	d, err := NewWithClient(client, &Config{
		Namespace: "prod",
		PortName:  "http",
		Timeout:   5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewWithClient() error: %v", err)
	}
	defer d.Stop()

	instances, err := d.GetInstances("user-svc")
	if err != nil || len(instances) != 1 {
		t.Fatalf("expected 1 ready instance, got %+v err=%v", instances, err)
	}
	if instances[0].Host != "10.244.0.10" || instances[0].Port != 8080 || instances[0].Weight != 4 || instances[0].Version != "v1.5" {
		t.Fatalf("unexpected instance: %+v", instances[0])
	}

	// Inventory preserves all 3 endpoints with up/draining/down statuses.
	inv := d.Inventory()
	if inv.Source != "k8s" || !inv.Available || len(inv.Services) != 1 || len(inv.Services[0].Instances) != 3 {
		t.Fatalf("unexpected inventory: %+v", inv)
	}
	statusByID := make(map[string]string)
	for _, inst := range inv.Services[0].Instances {
		statusByID[inst.ID] = inst.Status
	}
	if statusByID["prod/user-pod-1/10.244.0.10:8080"] != discovery.StatusUp ||
		statusByID["prod/user-pod-2/10.244.0.11:8080"] != discovery.StatusDraining ||
		statusByID["prod/user-pod-3/10.244.0.12:8080"] != discovery.StatusDown {
		t.Fatalf("unexpected status mapping: %+v", statusByID)
	}

	// Add a second EndpointSlice dynamically and verify informer updates cache.
	_, err = client.DiscoveryV1().EndpointSlices("prod").Create(context.Background(), &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "order-svc-xyz",
			Namespace: "prod",
			Labels:    map[string]string{discoveryv1.LabelServiceName: "order-svc"},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports:       []discoveryv1.EndpointPort{{Name: strPtr("http"), Port: int32Ptr(8081)}},
		Endpoints:   []discoveryv1.Endpoint{{Addresses: []string{"10.244.0.20"}, Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(true)}}},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("Create EndpointSlice error: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got, err := d.GetInstances("order-svc"); err == nil && len(got) == 1 && got[0].Port == 8081 {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("timed out waiting for dynamically created EndpointSlice")
}

func TestK8sDriverRegistered(t *testing.T) {
	if _, err := discovery.Open("k8s", nil); err == nil {
		t.Fatal("expected error for nil k8s config")
	}
}

func TestK8sDiscovery_AllNamespacePreventsCrossTenantHijack(t *testing.T) {
	prodSlice := &discoveryv1.EndpointSlice{
		ObjectMeta:  metav1.ObjectMeta{Name: "pay-1", Namespace: "prod", Labels: map[string]string{discoveryv1.LabelServiceName: "payment"}},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports:       []discoveryv1.EndpointPort{{Name: strPtr("http"), Port: int32Ptr(8080)}},
		Endpoints:   []discoveryv1.Endpoint{{Addresses: []string{"10.0.1.1"}, Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(true)}}},
	}
	otherSlice := &discoveryv1.EndpointSlice{
		ObjectMeta:  metav1.ObjectMeta{Name: "pay-2", Namespace: "sandbox", Labels: map[string]string{discoveryv1.LabelServiceName: "payment"}},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports:       []discoveryv1.EndpointPort{{Name: strPtr("http"), Port: int32Ptr(8080)}},
		Endpoints:   []discoveryv1.Endpoint{{Addresses: []string{"10.0.9.9"}, Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(true)}}},
	}
	uniqueSlice := &discoveryv1.EndpointSlice{
		ObjectMeta:  metav1.ObjectMeta{Name: "auth-1", Namespace: "prod", Labels: map[string]string{discoveryv1.LabelServiceName: "auth"}},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports:       []discoveryv1.EndpointPort{{Name: strPtr("http"), Port: int32Ptr(8080)}},
		Endpoints:   []discoveryv1.Endpoint{{Addresses: []string{"10.0.2.2"}, Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(true)}}},
	}

	client := fake.NewSimpleClientset(prodSlice, otherSlice, uniqueSlice)
	d, err := NewWithClient(client, &Config{Namespace: "", PortName: "http", Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Stop()

	// Ambiguous bare service name across 2 namespaces must NOT mix endpoints
	if _, err := d.GetInstances("payment"); err == nil {
		t.Fatal("expected ambiguous cross-namespace bare 'payment' lookup to fail")
	}
	prodPay, err := d.GetInstances("payment.prod")
	if err != nil || len(prodPay) != 1 || prodPay[0].Host != "10.0.1.1" {
		t.Fatalf("payment.prod=%+v err=%v", prodPay, err)
	}
	// Unique service name across cluster still resolves by bare name and FQN
	authInsts, err := d.GetInstances("auth")
	if err != nil || len(authInsts) != 1 || authInsts[0].Host != "10.0.2.2" {
		t.Fatalf("unique bare auth=%+v err=%v", authInsts, err)
	}

	// Scale prod/payment down to 0 endpoints (empty Ports/Endpoints): bare "payment" must STILL be blocked
	// so traffic cannot be hijacked into sandbox/payment.
	prodSlice.Ports = nil
	prodSlice.Endpoints = nil
	prodSlice.ResourceVersion = "2"
	if _, err := client.DiscoveryV1().EndpointSlices("prod").Update(context.Background(), prodSlice, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(80 * time.Millisecond)
	if _, err := d.GetInstances("payment"); err == nil {
		t.Fatal("bare 'payment' must stay blocked even when prod/payment scales to 0")
	}
}
