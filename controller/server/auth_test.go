// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package main

import (
	"context"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/alts"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

type fakeALTSAuthInfo struct {
	alts.AuthInfo
	peerSA string
}

func (f fakeALTSAuthInfo) AuthType() string           { return "alts" }
func (f fakeALTSAuthInfo) PeerServiceAccount() string { return f.peerSA }

type fakeServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (f fakeServerStream) Context() context.Context { return f.ctx }

func TestParseAllowedPeerSAs(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    []string
		wantErr bool
	}{
		{name: "empty", in: "", want: nil},
		{name: "whitespace_only_fails_closed", in: "   ", wantErr: true},
		{name: "commas_and_spaces_fails_closed", in: " , , ", wantErr: true},
		{
			name: "multiple_service_accounts",
			in:   " sa1@example.iam.gserviceaccount.com , sa2@example.iam.gserviceaccount.com ",
			want: []string{"sa1@example.iam.gserviceaccount.com", "sa2@example.iam.gserviceaccount.com"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseAllowedPeerSAs(tc.in)
			if (err != nil) != tc.wantErr {
				t.Fatalf("parseAllowedPeerSAs(%q) err = %v, wantErr = %t", tc.in, err, tc.wantErr)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("parseAllowedPeerSAs(%q) = %v, want %v", tc.in, got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("parseAllowedPeerSAs(%q)[%d] = %q, want %q", tc.in, i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestControllerALTSAuthInterceptors(t *testing.T) {
	allowed, err := parseAllowedPeerSAs("allowed-1@example.iam.gserviceaccount.com,allowed-2@example.iam.gserviceaccount.com")
	if err != nil {
		t.Fatalf("parseAllowedPeerSAs() failed: %v", err)
	}
	unary := altsAuthUnaryInterceptor(allowed)
	stream := altsAuthStreamInterceptor(allowed)

	tests := []struct {
		name     string
		ctx      context.Context
		wantCode codes.Code
	}{
		{
			name:     "no_peer_denied",
			ctx:      context.Background(),
			wantCode: codes.PermissionDenied,
		},
		{
			name:     "unauthorized_peer_denied",
			ctx:      peer.NewContext(context.Background(), &peer.Peer{AuthInfo: fakeALTSAuthInfo{peerSA: "attacker@example.iam.gserviceaccount.com"}}),
			wantCode: codes.PermissionDenied,
		},
		{
			name:     "authorized_first_sa_allowed",
			ctx:      peer.NewContext(context.Background(), &peer.Peer{AuthInfo: fakeALTSAuthInfo{peerSA: "allowed-1@example.iam.gserviceaccount.com"}}),
			wantCode: codes.OK,
		},
		{
			name:     "authorized_second_sa_allowed",
			ctx:      peer.NewContext(context.Background(), &peer.Peer{AuthInfo: fakeALTSAuthInfo{peerSA: "allowed-2@example.iam.gserviceaccount.com"}}),
			wantCode: codes.OK,
		},
	}

	for _, tc := range tests {
		t.Run("unary_"+tc.name, func(t *testing.T) {
			called := false
			_, err := unary(tc.ctx, nil, &grpc.UnaryServerInfo{FullMethod: "/kne.TopologyManager/JoinCluster"}, func(context.Context, any) (any, error) {
				called = true
				return nil, nil
			})
			if status.Code(err) != tc.wantCode {
				t.Fatalf("unary interceptor err = %v (code %v), want %v", err, status.Code(err), tc.wantCode)
			}
			if tc.wantCode == codes.OK && !called {
				t.Errorf("unary handler was not invoked for authorized peer")
			}
			if tc.wantCode != codes.OK && called {
				t.Errorf("unary handler was unexpectedly invoked for unauthorized peer")
			}
		})

		t.Run("stream_"+tc.name, func(t *testing.T) {
			called := false
			err := stream(nil, fakeServerStream{ctx: tc.ctx}, &grpc.StreamServerInfo{FullMethod: "/kne.TopologyManager/CreateTopology"}, func(any, grpc.ServerStream) error {
				called = true
				return nil
			})
			if status.Code(err) != tc.wantCode {
				t.Fatalf("stream interceptor err = %v (code %v), want %v", err, status.Code(err), tc.wantCode)
			}
			if tc.wantCode == codes.OK && !called {
				t.Errorf("stream handler was not invoked for authorized peer")
			}
			if tc.wantCode != codes.OK && called {
				t.Errorf("stream handler was unexpectedly invoked for unauthorized peer")
			}
		})
	}
}
