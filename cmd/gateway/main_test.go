package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestOccupiedListenerDoesNotAcknowledgeStartup(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("CONFIG_CENTER_TYPE", "static")
	statusPath := filepath.Join(dir, "receipt.json")
	t.Setenv("GOAIRIX_CONFIG_STATUS_FILE", statusPath)
	reserved, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer reserved.Close()
	settings := fmt.Sprintf("server: {listen: %q}\ndiscovery: {type: static, static: {services: {test: [{host: localhost, port: 8080}]}}}", reserved.Addr())
	if err := os.WriteFile("gateway.yaml", []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
	err = run(t.Context(), "gateway.yaml", "")
	var bindErr *net.OpError
	if !errors.As(err, &bindErr) || bindErr.Op != "listen" {
		t.Fatalf("expected listener failure, got %v", err)
	}
	if _, err := os.Stat(statusPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected receipt after failed startup: %v", err)
	}
}
