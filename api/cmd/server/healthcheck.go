package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/config"
)

func runHealthcheck() int {
	port := config.LoadPort()
	address := net.JoinHostPort("127.0.0.1", port)
	client := &http.Client{Timeout: 4 * time.Second}
	resp, err := client.Get("http://" + address + "/health")
	if err != nil {
		fmt.Fprintf(os.Stderr, "healthcheck: %v\n", err)
		return 1
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "healthcheck: unexpected status %s\n", resp.Status)
		return 1
	}
	return 0
}
