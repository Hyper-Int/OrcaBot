// Copyright 2026 Rob Macrae. All rights reserved.
// SPDX-License-Identifier: LicenseRef-Proprietary

// REVISION: secretbroker-v1-peercred

//go:build linux

// Command secret-broker serves systemd credentials over a unix socket to the
// uids listed in a policy file. See sandbox/deploy/systemd/README.md.
package main

import (
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/Hyper-Int/OrcaBot/sandbox/internal/secretbroker"
)

func main() {
	credDir := os.Getenv("CREDENTIALS_DIRECTORY") // set by systemd for LoadCredential=
	sock := os.Getenv("SECRET_BROKER_SOCKET")
	policyPath := os.Getenv("SECRET_BROKER_POLICY")
	if credDir == "" || sock == "" || policyPath == "" {
		log.Fatal("CREDENTIALS_DIRECTORY, SECRET_BROKER_SOCKET and SECRET_BROKER_POLICY are required")
	}
	policy, err := secretbroker.LoadPolicy(policyPath)
	if err != nil {
		log.Fatalf("policy: %v", err)
	}
	srv, err := secretbroker.Listen(sock, credDir, policy)
	if err != nil {
		log.Fatalf("listen: %v", err)
	}
	go func() {
		c := make(chan os.Signal, 1)
		signal.Notify(c, syscall.SIGINT, syscall.SIGTERM)
		<-c
		_ = srv.Close()
	}()
	log.Printf("[secret-broker] serving %s", sock)
	if err := srv.Serve(); err != nil {
		log.Fatal(err)
	}
}
