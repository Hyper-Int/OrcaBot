// Copyright 2026 Rob Macrae. All rights reserved.
// SPDX-License-Identifier: LicenseRef-Proprietary

package secretbroker

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func startBroker(t *testing.T, policy Policy) (*http.Client, string) {
	t.Helper()
	dir := t.TempDir()
	creds := filepath.Join(dir, "creds")
	if err := os.Mkdir(creds, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(creds, "cliproxy-api-key"), []byte("value-123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "broker.sock")
	srv, err := Listen(sock, creds, policy)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	go srv.Serve()
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		},
	}}
	return client, sock
}

func get(t *testing.T, c *http.Client, path string) (int, string) {
	t.Helper()
	resp, err := c.Get("http://broker" + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestAllowedUIDReadsAllowedSecret(t *testing.T) {
	c, _ := startBroker(t, Policy{os.Getuid(): {"cliproxy-api-key"}})
	code, body := get(t, c, "/secret/cliproxy-api-key")
	if code != 200 || body != "value-123" {
		t.Fatalf("got %d %q", code, body)
	}
}

func TestUnlistedUIDIsDenied(t *testing.T) {
	c, _ := startBroker(t, Policy{os.Getuid() + 1: {"cliproxy-api-key"}})
	if code, body := get(t, c, "/secret/cliproxy-api-key"); code != 403 || body == "value-123" {
		t.Fatalf("got %d %q", code, body)
	}
}

func TestUIDCannotReadSecretOutsideItsList(t *testing.T) {
	c, _ := startBroker(t, Policy{os.Getuid(): {"other"}})
	if code, _ := get(t, c, "/secret/cliproxy-api-key"); code != 403 {
		t.Fatalf("got %d", code)
	}
}

func TestUnknownAndTraversalNamesRejected(t *testing.T) {
	c, _ := startBroker(t, Policy{os.Getuid(): {"cliproxy-api-key", "../x", "nope"}})
	if code, _ := get(t, c, "/secret/nope"); code != 404 {
		t.Errorf("unknown: got %d", code)
	}
	if code, _ := get(t, c, "/secret/..%2Fcreds%2Fcliproxy-api-key"); code != 400 {
		t.Errorf("traversal: got %d", code)
	}
}

func TestEmptyPolicyDeniesEverything(t *testing.T) {
	c, _ := startBroker(t, Policy{})
	if code, _ := get(t, c, "/secret/cliproxy-api-key"); code != 403 {
		t.Fatalf("got %d", code)
	}
}

func TestSocketIsNotWorldAccessible(t *testing.T) {
	_, sock := startBroker(t, Policy{os.Getuid(): {"cliproxy-api-key"}})
	fi, err := os.Stat(sock)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm()&0o007 != 0 {
		t.Fatalf("socket mode %v is world accessible", fi.Mode().Perm())
	}
}

func TestOnlyGetIsServed(t *testing.T) {
	c, _ := startBroker(t, Policy{os.Getuid(): {"cliproxy-api-key"}})
	resp, err := c.Post("http://broker/secret/cliproxy-api-key", "text/plain", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 405 {
		t.Fatalf("got %d", resp.StatusCode)
	}
}
