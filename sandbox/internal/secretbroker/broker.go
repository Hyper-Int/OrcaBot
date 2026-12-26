// Copyright 2026 Rob Macrae. All rights reserved.
// SPDX-License-Identifier: LicenseRef-Proprietary

// REVISION: secretbroker-v1-peercred

//go:build linux

// Package secretbroker serves named credentials over a unix socket. The caller
// is identified by the kernel (SO_PEERCRED), not by anything it sends, and each
// uid has an explicit list of names it may read. An unlisted uid gets nothing.
//
// Credentials are read from a directory (systemd's $CREDENTIALS_DIRECTORY, a
// private tmpfs) on every request, so rotating a file needs no restart and no
// secret is held in this process's environment.
package secretbroker

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func init() {
	log.Printf("[secretbroker] REVISION: secretbroker-v1-peercred loaded at %s", time.Now().Format(time.RFC3339))
}

// Policy maps a uid to the credential names it may read.
type Policy map[int][]string

func (p Policy) allows(uid int, name string) bool {
	for _, n := range p[uid] {
		if n == name {
			return true
		}
	}
	return false
}

var validName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

type ctxKey struct{}

// Server is a running broker.
type Server struct {
	ln   net.Listener
	http *http.Server
}

// Listen creates the socket (mode 0660: owner and group only) and returns a
// server that is ready for Serve.
func Listen(sockPath, credDir string, policy Policy) (*Server, error) {
	_ = os.Remove(sockPath)
	oldMask := syscall.Umask(0o117)
	ln, err := net.Listen("unix", sockPath)
	syscall.Umask(oldMask)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(sockPath, 0o660); err != nil {
		_ = ln.Close()
		return nil, err
	}
	s := &Server{ln: ln}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /secret/{name}", func(w http.ResponseWriter, r *http.Request) {
		uid, ok := r.Context().Value(ctxKey{}).(int)
		if !ok {
			http.Error(w, "no peer credentials", http.StatusForbidden)
			return
		}
		name := r.PathValue("name")
		if !validName.MatchString(name) || strings.Contains(name, "..") {
			http.Error(w, "bad name", http.StatusBadRequest)
			return
		}
		if !policy.allows(uid, name) {
			log.Printf("[secretbroker] denied uid=%d name=%s", uid, name)
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		data, err := os.ReadFile(filepath.Join(credDir, name))
		if err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		log.Printf("[secretbroker] served uid=%d name=%s", uid, name) // name only, never the value
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(strings.TrimRight(string(data), "\r\n")))
	})
	s.http = &http.Server{
		// No ReadHeaderTimeout: no agreed value exists (safety-limits). Exposure is
		// limited to uids that can open the 0660 socket. Upgrade path: add a
		// registered L-NN timeout once the owner agrees a value.
		Handler: mux,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			uc, ok := c.(*net.UnixConn)
			if !ok {
				return ctx
			}
			uid, err := peerUID(uc)
			if err != nil {
				return ctx // no uid in context: every handler answers 403
			}
			return context.WithValue(ctx, ctxKey{}, uid)
		},
	}
	return s, nil
}

// Serve blocks until Close.
func (s *Server) Serve() error {
	err := s.http.Serve(s.ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Close stops the server and removes nothing else.
func (s *Server) Close() error { return s.http.Close() }

func peerUID(uc *net.UnixConn) (int, error) {
	raw, err := uc.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *unix.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if credErr != nil {
		return 0, credErr
	}
	return int(cred.Uid), nil
}
