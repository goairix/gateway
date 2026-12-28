package etcd_test

import (
	"context"
	"fmt"
	"net"
	"time"

	"github.com/goairix/gateway/sdk"
	"github.com/goairix/gateway/sdk/etcd"
)

func ExampleNewRegistry() {
	registry, err := etcd.NewRegistry(
		[]string{"127.0.0.1:2379"},
		etcd.WithPrefix("/services/"),
		etcd.WithAuth("root", "123456"),
	)
	if err != nil {
		fmt.Println("连接失败:", err)
		return
	}
	defer func() {
		if err := registry.Close(); err != nil {
			fmt.Println("关闭失败:", err)
		}
	}()

	instance := sdk.ServiceInstance{
		Name:    "user-service",
		Host:    "10.0.0.1",
		Port:    8080,
		Weight:  1,
		Version: "v1.0.0",
		Metadata: map[string]string{
			"env": "production",
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err = registry.Register(ctx, instance); err != nil {
		fmt.Println("注册失败:", err)
		return
	}

	instances, err := registry.GetInstances(ctx, "user-service")
	if err != nil {
		fmt.Println("服务发现失败:", err)
		return
	}
	selected, err := instances.Select()
	if err != nil || selected == nil {
		fmt.Println("暂无可用实例")
		return
	}
	fmt.Println("发现服务", selected.Name)
}

func ExampleWithHealthChecker() {
	healthCheck := func(ctx context.Context) error {
		conn, err := net.DialTimeout("tcp", "10.0.0.1:8080", time.Second)
		if err != nil {
			return err
		}
		return conn.Close()
	}

	registry, err := etcd.NewRegistry(
		[]string{"127.0.0.1:2379"},
		etcd.WithHealthChecker(healthCheck, 5*time.Second),
	)
	if err != nil {
		fmt.Println("连接失败:", err)
		return
	}
	defer registry.Close()

	_, _ = registry.Register(context.Background(), sdk.ServiceInstance{
		Name: "order-service",
		Host: "10.0.0.1",
		Port: 8080,
	})
}
