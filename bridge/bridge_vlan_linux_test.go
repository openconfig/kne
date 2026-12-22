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

package bridge

import (
	"bytes"
	"encoding/binary"
	"os"
	"runtime"
	"testing"
	"time"
	"unsafe"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

// ethFrame returns an Ethernet frame with the given tags (each a TPID and a TCI) between the MAC
// addresses and an experimental EtherType, padded to the minimum frame size.
func ethFrame(tags ...[2]uint16) []byte {
	b := []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x02, 0x00, 0x00, 0x00, 0x00, 0x01}
	for _, tag := range tags {
		b = binary.BigEndian.AppendUint16(b, tag[0])
		b = binary.BigEndian.AppendUint16(b, tag[1])
	}
	b = binary.BigEndian.AppendUint16(b, 0x88b5)
	return append(b, bytes.Repeat([]byte{0xab}, 46)...)
}

var vlanTestFrames = []struct {
	desc  string
	frame []byte
}{
	{"untagged", ethFrame()},
	{"802.1Q VLAN 100 PCP 5", ethFrame([2]uint16{unix.ETH_P_8021Q, 5<<13 | 100})},
	{"802.1Q VLAN 0 (no priority)", ethFrame([2]uint16{unix.ETH_P_8021Q, 0})},
	{"802.1Q VLAN 4094", ethFrame([2]uint16{unix.ETH_P_8021Q, 4094})},
	{"802.1ad S-VLAN 200 over C-VLAN 100", ethFrame([2]uint16{unix.ETH_P_8021AD, 200}, [2]uint16{unix.ETH_P_8021Q, 100})},
}

// auxdataCmsg returns a PACKET_AUXDATA control message reporting the given status, TCI and TPID.
func auxdataCmsg(status uint32, tci, tpid uint16) []byte {
	oob := make([]byte, unix.CmsgSpace(sizeofTpacketAuxdata))
	h := (*unix.Cmsghdr)(unsafe.Pointer(&oob[0]))
	h.Level = unix.SOL_PACKET
	h.Type = unix.PACKET_AUXDATA
	h.SetLen(unix.CmsgLen(sizeofTpacketAuxdata))
	aux := (*unix.TpacketAuxdata)(unsafe.Pointer(&oob[unix.CmsgLen(0)]))
	aux.Status = status
	aux.Vlan_tci = tci
	aux.Vlan_tpid = tpid
	return oob
}

func TestVLANFromAuxdata(t *testing.T) {
	tests := []struct {
		desc     string
		oob      []byte
		wantTPID uint16
		wantTCI  uint16
		wantOK   bool
	}{
		{"no control message", nil, 0, 0, false},
		{"no tag", auxdataCmsg(unix.TP_STATUS_USER, 0, 0), 0, 0, false},
		{"tag with TPID", auxdataCmsg(unix.TP_STATUS_VLAN_VALID|unix.TP_STATUS_VLAN_TPID_VALID, 100, unix.ETH_P_8021AD), unix.ETH_P_8021AD, 100, true},
		{"tag with TCI 0", auxdataCmsg(unix.TP_STATUS_VLAN_VALID|unix.TP_STATUS_VLAN_TPID_VALID, 0, unix.ETH_P_8021Q), unix.ETH_P_8021Q, 0, true},
		{"tag without TP_STATUS_VLAN_TPID_VALID", auxdataCmsg(unix.TP_STATUS_VLAN_VALID, 100, 0), unix.ETH_P_8021Q, 100, true},
		{"TCI without TP_STATUS_VLAN_VALID", auxdataCmsg(unix.TP_STATUS_USER, 7, 0), 0, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			tpid, tci, ok := vlanFromAuxdata(tt.oob)
			if tpid != tt.wantTPID || tci != tt.wantTCI || ok != tt.wantOK {
				t.Errorf("vlanFromAuxdata() = (%#x, %d, %v), want (%#x, %d, %v)", tpid, tci, ok, tt.wantTPID, tt.wantTCI, tt.wantOK)
			}
		})
	}
}

func TestInsertVLANTag(t *testing.T) {
	untagged := ethFrame()
	buf := append(make([]byte, vlanTagLen), untagged...)
	got := insertVLANTag(buf, unix.ETH_P_8021Q, 3<<13|100)
	if want := ethFrame([2]uint16{unix.ETH_P_8021Q, 3<<13 | 100}); !bytes.Equal(got, want) {
		t.Errorf("insertVLANTag() = %x, want %x", got, want)
	}
}

// TestSocketHandlerKeepsVLANTags sends frames through a real veth pair in a throwaway network
// namespace, from one SocketHandler to another, and checks that they arrive unchanged: the kernel
// takes the VLAN tag off on receive and SocketHandler must put it back. It needs CAP_NET_ADMIN and
// CAP_NET_RAW, e.g. `sudo go test` or `unshare -rn` on the test binary.
func TestSocketHandlerKeepsVLANTags(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("Test requires root privileges (or run the test binary under unshare -rn)")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	orig, err := netns.Get()
	if err != nil {
		t.Fatalf("netns.Get() failed: %v", err)
	}
	defer func() { _ = orig.Close() }()
	ns, err := netns.New() // also switches this thread into it
	if err != nil {
		t.Skipf("cannot create a network namespace: %v", err)
	}
	defer func() {
		_ = netns.Set(orig)
		_ = ns.Close()
	}()

	if err := netlink.LinkAdd(&netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: "vla"}, PeerName: "vlz"}); err != nil {
		t.Fatalf("creating veth pair failed: %v", err)
	}
	for _, name := range []string{"vla", "vlz"} {
		l, err := netlink.LinkByName(name)
		if err != nil {
			t.Fatalf("LinkByName(%s) failed: %v", name, err)
		}
		if err := netlink.LinkSetUp(l); err != nil {
			t.Fatalf("LinkSetUp(%s) failed: %v", name, err)
		}
	}
	tx, err := NewSocketHandler("vla")
	if err != nil {
		t.Fatalf("NewSocketHandler(vla) failed: %v", err)
	}
	defer func() { _ = tx.Close() }()
	rx, err := NewSocketHandler("vlz")
	if err != nil {
		t.Fatalf("NewSocketHandler(vlz) failed: %v", err)
	}
	defer func() { _ = rx.Close() }()

	got := make(chan []byte, 16)
	go func() {
		for {
			pkt, err := rx.ReadPacket()
			if err != nil {
				return
			}
			// Ignore anything the kernel sends on its own, e.g. IPv6 router solicitations.
			if len(pkt) >= macAddrsLen && pkt[6] == 0x02 && pkt[11] == 0x01 {
				got <- pkt
			}
		}
	}()

	for _, tt := range vlanTestFrames {
		t.Run(tt.desc, func(t *testing.T) {
			if err := tx.WritePacket(tt.frame); err != nil {
				t.Fatalf("WritePacket() failed: %v", err)
			}
			select {
			case pkt := <-got:
				if !bytes.Equal(pkt, tt.frame) {
					t.Errorf("ReadPacket() = %x, want %x", pkt, tt.frame)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("ReadPacket() returned nothing")
			}
		})
	}
}
