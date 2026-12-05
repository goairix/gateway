// Command registry-preflight checks effective cross-process service namespaces before deployment.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	registryetcd "github.com/goairix/registry/backend/etcd"
)

type binding struct {
	Process  string `json:"process"`
	Cluster  string `json:"cluster"`
	Protocol string `json:"protocol"`
	Prefix   string `json:"prefix"`
}

func validate(bindings []binding) error {
	if len(bindings) == 0 {
		return fmt.Errorf("expected at least one active registry publisher or subscriber")
	}
	for i, b := range bindings {
		if b.Cluster == "" || b.Cluster != strings.TrimSpace(b.Cluster) || strings.TrimSpace(b.Process) == "" || (b.Protocol != "http" && b.Protocol != "grpc") {
			return fmt.Errorf("entry %d requires cluster, process and protocol (http or grpc)", i+1)
		}
	}
	for _, h := range bindings {
		if h.Protocol != "http" {
			continue
		}
		for _, g := range bindings {
			if g.Cluster != h.Cluster || g.Protocol != "grpc" {
				continue
			}
			if err := registryetcd.ValidatePrefixes(h.Prefix, g.Prefix); err != nil {
				return fmt.Errorf("etcd cluster %q, %s and %s: %w", h.Cluster, h.Process, g.Process, err)
			}
		}
	}
	return nil
}

func run(input io.Reader) error {
	var bindings []binding
	dec := json.NewDecoder(input)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&bindings); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return fmt.Errorf("expected exactly one JSON inventory")
	}
	return validate(bindings)
}

func main() {
	if err := run(os.Stdin); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println("Registry prefixes verified")
}
