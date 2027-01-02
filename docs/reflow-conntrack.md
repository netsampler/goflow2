# Conntrack input and shared NAT enrichment

The native Linux platform build supports an independent `conntrack` input. It
owns a local Netlink subscription and a bounded cache which other packet inputs
can use after tuple decoding. The input performs its initial dump alongside
packet capture, consumes NEW/UPDATE/DESTROY notifications, and resyncs
periodically. Connections created before subscription can lack kernel event
extensions when `nf_conntrack_events=2`; periodic dumps reconcile these entries
even if no destroy event is delivered. It requires `CAP_NET_ADMIN` in ReFlow's network namespace and
kernel conntrack/ctnetlink support. No firewall rules are installed or changed.

```yaml
sources:
  - network: conntrack
    conntrack:
      name: router
      zone: 0
      max_entries: 65536
      resync_interval_ms: 30000
      receive_buffer: 4194304
      emit_events: false
  - network: af_packet
    type: bytes
    source_id: 0
    capture:
      interface: eth2
      snaplen: 256
      direction: both
processor:
  type: builtin
  builtin:
    conntrack:
      input: router
      tuple_view: pre_nat
```

`receive_buffer` sets the Netlink socket's requested receive buffer in bytes
and defaults to 4 MiB. Linux caps the request at `net.core.rmem_max`. ReFlow
reads back the socket setting and warns if the effective request is smaller.
Set the host limit at least as high as the requested size before opening the
socket. Linux socket diagnostics report twice the requested size for accounting.

This is an excerpt to merge with the existing aggregator, encoder and sink
configuration. Keep NAT fields in aggregation and export, for example with the
existing `-agg nat` preset. The cache works independently of packet sampling;
lookup is performed only for packets reaching the processor. No per-packet
Netlink requests or `/proc` table scans are made.

The first version supports IPv4 TCP and UDP, including translated ports. A cache
is scoped to one configured zone in the process's network namespace. The
processor uses local capture networks by default. Set `networks: [af_packet]` to
limit enrichment, or explicitly include another input network whose tuples are
known to refer to this same local connection table. Avoid applying this cache to
remote exporters with overlapping private address spaces.

`tuple_view: observed` (default) preserves captured addresses and ports.
`tuple_view: pre_nat` normalizes `src_addr`, `dst_addr`, `src_port`, and `dst_port`
to the tuple before NAT **in that packet's direction**, and preserves captured
values in `observed_*` fields. `nat_src_addr`, `nat_dst_addr`, `nat_src_port`, and
`nat_dst_port` describe the post-NAT tuple in the same direction, matching the
standard IPFIX postNAT/postNAPT fields. Unchanged endpoints need no NAT field.

For an outgoing SNAT connection, pre-NAT is private-client -> remote-server and
post-NAT is public-router -> remote-server. For its return traffic, pre-NAT is
remote-server -> public-router and post-NAT is remote-server -> private-client.
Thus pre-NAT does not always mean a private destination on return traffic.
`conntrack_original_src_addr`, `conntrack_original_src_port`, and corresponding
`dst` fields identify the original connection independently of packet direction;
`conntrack_direction` distinguishes original and reply traffic.

`conntrack_match: false` preserves the observed tuple. Mappings can be absent for
untracked connections, late packets after destruction, incomplete subscription
history, expired snapshots, or cache capacity pressure. Nothing is inferred from
public IP addresses alone. Upstream ISP CGNAT mappings are not visible. Mapping
does not require `nf_conntrack_acct`; this source does not replace packet/byte
counters with conntrack accounting.

Periodic `conntrack_health` control events expose cache entries, hits, misses,
and capacity evictions. They need an output that retains controls (such as JSON)
to be visible downstream. `emit_events: true` also emits lifecycle records of
kind `conntrack` on the ordinary pipeline; these have no packet/byte totals and
should be routed independently of packet flow aggregation. Netlink receive loss
invalidates the cache immediately and triggers a fresh dump. ReFlow logs dump
failures and retries with exponential backoff from one second up to 30 seconds.
If the subscription cannot be opened or its socket fails, ReFlow retries with a
fresh socket and rebuilds the cache. During startup and recovery, packet
sources keep exporting observed tuples while the cache is unavailable. NAT
enrichment resumes when a complete dump reconciles the cache.

Live events update the cache as they arrive. The `resync_interval_ms` timer
starts after each successful dump and schedules the next full-table check.

```mermaid
flowchart TD
    Startup["ReFlow starts"] --> Dump["Read full conntrack table"]
    Dump -->|Success| Cache["NAT cache ready"]
    Dump -->|Success| Timer["Wait 30 seconds by default"]
    Timer --> Dump

    Live["Live Netlink events"] -->|"NEW / UPDATE / DESTROY"| Cache

    Dump -->|Transient failure| Retry["Invalidate cache and back off"]
    Retry --> Dump
    Live -->|Receive overflow| Reset["Invalidate cache and resync now"]
    Reset --> Dump

    Packet["Captured packet"] --> Lookup{"Confirmed NAT mapping?"}
    Cache -.-> Lookup
    Lookup -->|Yes| Enriched["Export with NAT enrichment"]
    Lookup -->|No| Observed["Export observed IPs and ports"]
```

For the shared Netlink input, `conntrack.stale_cache_grace_ms` optionally exposes
last-known mappings after a receive or resync failure. For example, set it to
`2000` for a two-second grace period. The default `0` disables stale hints. The
window starts at the first failure and retries do not extend it. Expired kernel
entries and mappings invalidated by a known deletion or replacement are also
excluded.

When a packet matches a last-known mapping, ReFlow adds `conntrack_stale: true`
and `conntrack_stale_pre_nat_*` and `conntrack_stale_post_nat_*` addresses and
ports in the packet's direction. It keeps the observed tuple as the primary
tuple even with `tuple_view: pre_nat`. `conntrack_match` stays false because
the cached mapping is unconfirmed. Stale hints never populate standard `nat_*`
fields.
For example, a WAN record can keep `src_addr: 203.0.113.9` and include
`conntrack_stale_pre_nat_src_addr: 192.168.1.20` as a last-known value.

Canonical JSON can carry these fields directly. With packet aggregation,
include `key:conntrack_stale` and the desired `key:conntrack_stale_pre_nat_*`
and `key:conntrack_stale_post_nat_*` fields in the aggregator, with
`aggregate_missing: true`. Use full field names such as
`key:conntrack_stale_pre_nat_src_addr`. This keeps packets with different hints
in separate buckets. Standard IPFIX and NetFlow templates omit the stale hints.

The older eBPF-only `/proc` enrichment remains available for compatibility. If
a table read fails, ReFlow logs the error, clears the cache, and retries while
capture continues. A successful read replaces the cache. A bound shared input
supplies NAT mappings for matching packet networks. Set eBPF `conntrack: false`
when using the shared input to avoid redundant table scans.
