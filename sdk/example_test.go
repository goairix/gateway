package sdk_test

import (
	"fmt"

	"github.com/goairix/gateway/sdk"
)

func ExampleInstanceSet() {
	set := sdk.NewInstanceSet([]sdk.ServiceInstance{
		{ID: "user-1", Name: "user-service", Host: "10.0.0.1", Port: 8080, Weight: 1, Status: sdk.StatusUp},
		{ID: "user-2", Name: "user-service", Host: "10.0.0.2", Port: 8080, Weight: 2, Status: sdk.StatusUp},
	})

	host, port, ok, err := set.SelectEndpoint(sdk.RoundRobin)
	if err != nil || !ok {
		fmt.Println("选择实例失败:", err)
		return
	}
	fmt.Printf("%s:%d\n", host, port)
	// Output: 10.0.0.1:8080
}
