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
	"net"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
	"k8s.io/klog/v2"
)

const tcpCongestionBBR = "bbr"

var bbrWarnOnce sync.Once

// ListenConfig returns a net.ListenConfig that requests BBR TCP congestion
// control per-socket so WAN gRPC Wire streams ramp up reliably without
// changing the host's default congestion control for router pods.
func ListenConfig() *net.ListenConfig {
	return &net.ListenConfig{
		Control: func(_, _ string, c syscall.RawConn) error {
			return setTCPCongestion(c, tcpCongestionBBR, &bbrWarnOnce)
		},
	}
}

// Dialer returns a net.Dialer that requests BBR TCP congestion control
// per-socket on outbound gRPC Wire connections.
func Dialer() *net.Dialer {
	return &net.Dialer{
		Control: func(_, _ string, c syscall.RawConn) error {
			return setTCPCongestion(c, tcpCongestionBBR, &bbrWarnOnce)
		},
	}
}

// setTCPCongestion requests the named TCP congestion control algorithm on c on
// a best-effort basis. If the kernel does not have the algorithm available
// (e.g. tcp_bbr is not loaded), it logs a warning once and leaves the kernel
// default in place rather than failing socket setup.
func setTCPCongestion(c syscall.RawConn, algo string, warnOnce *sync.Once) error {
	var sockErr error
	if err := c.Control(func(fd uintptr) {
		sockErr = unix.SetsockoptString(int(fd), unix.IPPROTO_TCP, unix.TCP_CONGESTION, algo)
	}); err != nil {
		return err
	}
	if sockErr != nil && warnOnce != nil {
		warnOnce.Do(func() {
			klog.Warningf("Failed to enable TCP %s congestion control (%v); falling back to kernel default", algo, sockErr)
		})
	}
	return nil
}
