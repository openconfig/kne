# Performance and System Tuning in KNE

This document details host kernel tunables, interface queue configurations, and
gRPC overlay settings recommended for running high-density emulated topologies
and bursty control-plane traffic (such as large BGP table exchanges and
high-throughput IS-IS meshes) in KNE.

---

## 1. Host Kernel Sysctl Tunables

When running large-scale or multi-vendor network topologies in KNE, default Linux
networking buffers and device backlog limits can lead to silent packet dropouts
under sudden traffic bursts.

### Recommended Sysctl Configuration

Create `/etc/sysctl.d/99-kne.conf` on K8s worker nodes:

```ini
# Increase maximum network device input queue backlog for bursty packet creation
net.core.netdev_max_backlog = 10000

# Increase maximum OS socket receive and send buffer sizes to 16 MB
net.core.rmem_max = 16777216
net.core.wmem_max = 16777216

# Raise IPv4/IPv6 neighbor (ARP/NDP) table GC thresholds (64x kernel defaults)
# for high-density multi-pod topologies sharing a single host kernel
net.ipv4.neigh.default.gc_thresh1 = 8192
net.ipv4.neigh.default.gc_thresh2 = 32768
net.ipv4.neigh.default.gc_thresh3 = 65536
net.ipv6.neigh.default.gc_thresh1 = 8192
net.ipv6.neigh.default.gc_thresh2 = 32768
net.ipv6.neigh.default.gc_thresh3 = 65536
```

Load the `tcp_bbr` kernel module at boot (so the packet bridge and IPv6
NodePort proxy can opt into BBR per-socket without changing the host-wide
default), and apply the sysctl configuration immediately:

```bash
echo tcp_bbr | sudo tee /etc/modules-load.d/tcp_bbr.conf
sudo modprobe tcp_bbr
sudo sysctl --system
```

### Why These Tunables Matter

- **`net.core.netdev_max_backlog = 10000`**: The default Linux backlog queue
  (`1000`) can fill up rapidly when hundreds of virtual interfaces
  simultaneously receive bursty control-plane frames (e.g., initial link-state
  advertisements or topology convergence events). Increasing the backlog queue
  prevents kernel-level packet drops before frames reach container sockets.
- **`net.core.rmem_max` / `wmem_max = 16777216` (16 MB)**:
  Default Linux maximum socket buffer ceilings can be insufficient for large
  BGP updates, routing snapshots, or high-volume telemetry streams across
  emulated nodes. Increasing `rmem_max` and `wmem_max` allows high-performance
  applications and emulated network OS containers to request larger socket buffers
  (e.g., via `SO_RCVBUF` / `SO_SNDBUF`) up to 16 MB without raising default memory
  consumption for every socket. Default buffer sizes (`rmem_default` and `wmem_default`)
  remain at standard Linux defaults (~212 KB) to prevent microservices containers
  from exhausting memory when opening numerous internal IPC sockets.
- **`net.ipv{4,6}.neigh.default.gc_thresh{1,2,3} = 8192 / 32768 / 65536`**:
  Linux maintains a single kernel-global IPv4 ARP table (`arp_tbl`) and a single
  IPv6 Neighbor Discovery table (`nd_tbl`) shared across all network namespaces
  on a host, with stock defaults of `128 / 512 / 1024`. In large-scale topologies
  packing many high-port-count router pods onto each node (such as dozens of pods
  with hundreds of active point-to-point interfaces running BGP unnumbered or
  numbered L3 peering), the total number of directly connected neighbors per node
  can easily exceed `1024`, causing `neighbor table overflow!` errors and stalled
  or flapping routing sessions. Scaling the defaults uniformly by 64x preserves
  the kernel's `1:4:8` ratio, keeps forced garbage collection (`gc_thresh2`) and
  the hard ceiling (`gc_thresh3`) well above dense per-node link counts, and
  still allows periodic cleanup (`gc_thresh1`) of stale or failed entries at
  scale. Neighbor entries are allocated on demand, so small topologies incur no
  extra memory overhead (and a full 65,536-entry table consumes only a few tens
  of MB).
- **`tcp_bbr` kernel module (per-socket BBR)**:
  gRPC Wire streams to peers outside the cluster (e.g. to a FORWARD node's
  packet bridge, including through the `external_ipv6` `socat` proxy) can cross
  a WAN path with tens of milliseconds of RTT, with the node as the TCP sender
  for frames leaving the emulation. With the default CUBIC, slow start
  occasionally ends early and the stream takes well over a second to reach the
  offered rate, which can overflow the packet bridge's queue. Rather than
  setting `net.ipv4.tcp_congestion_control = bbr` globally—which is inherited
  by every emulated router pod's network namespace and can break vendor NOS
  control planes—the host only loads `tcp_bbr`, and the packet bridge and
  `external_ipv6` proxy opt into `TCP_CONGESTION = bbr` on their own sockets
  (on modern Linux kernels, BBR paces itself internally without needing a
  global `fq` qdisc).

> **Note**: These sysctl settings are pre-baked into KNE GCE VM images built via
> CloudBuild/Packer (`cloudbuild/internal.pkr.hcl` and
> `cloudbuild/external.pkr.hcl`). For custom Kubernetes clusters or bare-metal
> setups, apply `/etc/sysctl.d/99-kne.conf` manually on each node.

---

## 2. Link Interface Queue Length (`txqueuelen`)

Virtual Ethernet (`vEth`), TAP, and vxLAN links created by Meshnet carry full
line-rate inter-container traffic. The default Linux `txqueuelen` for virtual
interfaces is often small (`1000` or `0`), which can drop packets when container
workloads burst faster than context switching can drain the virtual device.

- Meshnet configures `txqueuelen = 10000` on created TAP, vEth, and vxLAN
  interfaces.
- You can override the default queue length via the `LINK_TXQUEUELEN` environment
  variable on the `meshnet` daemon pod if desired:

```yaml
env:
  - name: LINK_TXQUEUELEN
    value: "10000"
```

---

## 3. gRPC Overlay Stream & Connection Flow Control

When using gRPC wire overlay (`INTER_NODE_LINK_TYPE: "GRPC"`) for cross-node mesh
tunneling, Meshnet communicates via multiplexed bidirectional gRPC streams.

To avoid HTTP/2 stream-level flow control stalls and handle bursty control-plane
traffic:

- **Stream Initial Window Size (`InitialWindowSize`)**: `4 MB` (overrides
  standard HTTP/2 64 KB window to allow large packet bursts per stream).
- **Connection Initial Window Size (`InitialConnWindowSize`)**: `16 MB`
  (overrides default connection window to provide multiplexed stream headroom).
- **Max Message Size (`MaxRecvMsgSize` / `MaxSendMsgSize`)**: `64 MB` (ensures
  frames, Jumbo packets, and batch RPCs are never rejected).

---

## 4. MTU and Jumbo Frames

KNE and Meshnet support standard MTU (`1500`) as well as Jumbo frames (`9216`
bytes) for IS-IS LSPs, BGP Jumbo frames, and encapsulated overlay traffic:

- Interface MTU can be specified per-interface in the KNE topology definition
  (under `interfaces.mtu`). KNE passes it to Meshnet, which sets it on the
  Linux interface in the pod:

  ```textproto
  nodes: {
    name: "r1"
    interfaces: {
      key: "eth1"
      value: { mtu: 9500 }
    }
  }
  ```

- Both ends of a link always get the same MTU, because a veth pair drops frames
  larger than the MTU of either end. If the two ends request different MTUs,
  the larger one wins, so setting it on one end is enough.
- Links whose topology sets no MTU get the value of the `LINK_MTU` environment
  variable on the `meshnet` daemon pod, or the kernel default (`1500`) if it is
  not set:

  ```yaml
  env:
    - name: LINK_MTU
      value: "9500"
  ```

- Meshnet sets the MTU when it creates an interface and does not reset it
  afterwards, so a NOS may change the MTU of its own interfaces.
- Same-node (veth) and gRPC (`INTER_NODE_LINK_TYPE: "GRPC"`) links carry any
  MTU. A vxLAN link cannot exceed the MTU of the node interface less the
  vxLAN overhead (about 50 bytes); Meshnet logs a warning and keeps the default
  MTU when the requested one does not fit. Use gRPC links for Jumbo frames
  across nodes.
- Meshnet internal packet buffers allocate up to `65535` bytes, fully preventing
  frame truncation for Jumbo frames.
- The MTU is the Linux interface MTU, i.e. the largest IP packet, excluding the
  Ethernet header. Set it at least as large as the largest IP MTU configured on
  the devices of the link.
