// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build linux

package bridge

import (
	"context"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func bbrAllowed() bool {
	data, err := os.ReadFile("/proc/sys/net/ipv4/tcp_allowed_congestion_control")
	if err != nil {
		return false
	}
	return slices.Contains(strings.Fields(string(data)), tcpCongestionBBR)
}

func connTCPCongestion(t *testing.T, conn net.Conn) string {
	t.Helper()
	sc, ok := conn.(syscall.Conn)
	if !ok {
		t.Fatalf("conn %T does not implement syscall.Conn", conn)
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		t.Fatalf("SyscallConn() failed: %v", err)
	}
	var algo string
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		algo, sockErr = unix.GetsockoptString(int(fd), unix.IPPROTO_TCP, unix.TCP_CONGESTION)
	}); err != nil {
		t.Fatalf("Control() failed: %v", err)
	}
	if sockErr != nil {
		t.Fatalf("GetsockoptString(TCP_CONGESTION) failed: %v", sockErr)
	}
	return strings.TrimRight(algo, "\x00")
}

func TestListenConfigAndDialerBBR(t *testing.T) {
	ctx := context.Background()
	lis, err := ListenConfig().Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenConfig().Listen() failed: %v", err)
	}
	defer func() { _ = lis.Close() }()

	acceptedCh := make(chan net.Conn, 1)
	errCh := make(chan error, 1)
	go func() {
		c, err := lis.Accept()
		if err != nil {
			errCh <- err
			return
		}
		acceptedCh <- c
	}()

	clientConn, err := Dialer().DialContext(ctx, "tcp", lis.Addr().String())
	if err != nil {
		t.Fatalf("Dialer().DialContext() failed: %v", err)
	}
	defer func() { _ = clientConn.Close() }()

	var serverConn net.Conn
	select {
	case serverConn = <-acceptedCh:
		defer func() { _ = serverConn.Close() }()
	case err := <-errCh:
		t.Fatalf("Accept() failed: %v", err)
	}

	gotClient := connTCPCongestion(t, clientConn)
	gotServer := connTCPCongestion(t, serverConn)
	if bbrAllowed() {
		if gotClient != tcpCongestionBBR {
			t.Errorf("client TCP_CONGESTION = %q, want %q", gotClient, tcpCongestionBBR)
		}
		if gotServer != tcpCongestionBBR {
			t.Errorf("server accepted TCP_CONGESTION = %q, want %q", gotServer, tcpCongestionBBR)
		}
	} else {
		t.Logf("bbr not in tcp_allowed_congestion_control; verified fallback succeeded (client=%q, server=%q)", gotClient, gotServer)
	}
}

func TestSetTCPCongestionFallbackOnUnavailableAlgo(t *testing.T) {
	var warnOnce sync.Once
	lc := &net.ListenConfig{
		Control: func(_, _ string, c syscall.RawConn) error {
			return setTCPCongestion(c, "nonexistent_cc_algo", &warnOnce)
		},
	}
	lis, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen with unavailable congestion control should fall back, got error: %v", err)
	}
	_ = lis.Close()
}
