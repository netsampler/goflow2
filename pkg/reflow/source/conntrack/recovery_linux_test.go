//go:build linux && !reflow_pcap && !reflow_dpdk

package conntrack_test

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/netsampler/goflow2/v3/pkg/reflow/config"
	"github.com/netsampler/goflow2/v3/pkg/reflow/encode"
	"github.com/netsampler/goflow2/v3/pkg/reflow/event"
	"github.com/netsampler/goflow2/v3/pkg/reflow/processor"
	"github.com/netsampler/goflow2/v3/pkg/reflow/sink"
	"github.com/netsampler/goflow2/v3/pkg/reflow/source/conntrack"
	"github.com/netsampler/goflow2/v3/pkg/reflow/source/netlinkcapture"
	"golang.org/x/sys/unix"
)

func TestConntrackFailuresKeepExporting(t *testing.T) {
	t.Run("default", func(t *testing.T) { testConntrackFailuresKeepExporting(t, 0) })
	t.Run("with stale hints", func(t *testing.T) { testConntrackFailuresKeepExporting(t, 60000) })
}

func testConntrackFailuresKeepExporting(t *testing.T, staleCacheGraceMS int) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	first := &scriptedNetlink{ctx: ctx, dumps: make(chan uint32, 1), replies: make(chan netlinkRead)}
	second := &scriptedNetlink{ctx: ctx, dumps: make(chan uint32, 1), replies: make(chan netlinkRead)}
	nl := first
	var opens int
	src := conntrack.NewTestSource(staleCacheGraceMS, func() (conntrack.TestNetlinkConn, error) {
		opens++
		switch opens {
		case 1:
			return nil, unix.ENOMEM
		case 2:
			return first, nil
		case 3:
			return second, nil
		default:
			return nil, io.EOF
		}
	})
	stopped := make(chan struct{})
	var sourceErr error
	go func() {
		defer close(stopped)
		sourceErr = src.Start(ctx, func(*event.Event) error { return nil })
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
		if sourceErr != nil {
			t.Errorf("conntrack source stopped with error: %v", sourceErr)
		}
	})

	nextDump := func() uint32 {
		t.Helper()
		select {
		case seq := <-nl.dumps:
			return seq
		case <-stopped:
			t.Fatalf("conntrack source stopped before next dump: %v", sourceErr)
		case <-ctx.Done():
			t.Fatal("timed out waiting for conntrack dump")
		}
		return 0
	}
	reply := func(err error, messages ...netlinkcapture.Message) {
		t.Helper()
		read := netlinkRead{messages: messages, err: err, processed: make(chan struct{})}
		select {
		case nl.replies <- read:
		case <-stopped:
			t.Fatalf("conntrack source stopped before reading Netlink: %v", sourceErr)
		case <-ctx.Done():
			t.Fatal("timed out sending Netlink reply")
		}
		select {
		case <-read.processed:
		case <-stopped:
			t.Fatalf("conntrack source stopped after reading Netlink: %v", sourceErr)
		case <-ctx.Done():
			t.Fatal("timed out processing Netlink reply")
		}
	}

	entry := conntrack.Entry{
		ID:       42,
		Original: conntrack.Tuple{Src: netip.MustParseAddr("192.168.1.20"), Dst: netip.MustParseAddr("198.51.100.20"), SrcPort: 51000, DstPort: 443, Protocol: 6},
		Reply:    conntrack.Tuple{Src: netip.MustParseAddr("198.51.100.20"), Dst: netip.MustParseAddr("203.0.113.9"), SrcPort: 443, DstPort: 62000, Protocol: 6},
	}
	observed := entry.Reply.Reverse()
	export := newFlowExporter(t, src, observed)
	checkFallback := func(previous *conntrack.Entry) {
		t.Helper()
		fields := export(observed.Src.String(), observed.SrcPort, false)
		if staleCacheGraceMS == 0 || previous == nil {
			if fields["conntrack_stale"] != nil || fields["conntrack_stale_pre_nat_src_addr"] != nil {
				t.Fatalf("unexpected last-known mapping: %v", fields)
			}
			return
		}
		if fields["conntrack_stale"] != true ||
			fields["conntrack_stale_pre_nat_src_addr"] != previous.Original.Src.String() ||
			fields["conntrack_stale_pre_nat_src_port"] != float64(previous.Original.SrcPort) ||
			fields["conntrack_stale_post_nat_src_addr"] != observed.Src.String() ||
			fields["conntrack_stale_post_nat_src_port"] != float64(observed.SrcPort) {
			t.Fatalf("wrong last-known mapping: %v", fields)
		}
	}
	checkFallback(nil)

	// An error in the first dump's completion message still permits exports.
	seq := nextDump()
	status := make([]byte, 4)
	errno := -int32(unix.ENOBUFS)
	binary.NativeEndian.PutUint32(status, uint32(errno))
	reply(nil, netlinkcapture.Message{Sequence: seq, Type: unix.NLMSG_DONE, Data: status})
	checkFallback(nil)

	seq = nextDump()
	reply(nil, conntrack.EncodeTestEntry(entry, seq), netlinkcapture.Message{Sequence: seq, Type: unix.NLMSG_DONE})
	export(entry.Original.Src.String(), entry.Original.SrcPort, true)

	// Lose multicast events, then lose part of the immediate recovery dump.
	reply(unix.ENOBUFS)
	failedSeq := nextDump()
	reply(nil, conntrack.EncodeTestEntry(entry, failedSeq))
	checkFallback(&entry)
	reply(unix.ENOBUFS)
	checkFallback(&entry)

	// A different client reuses the observed NAT tuple. A late reply from the
	// failed attempt must neither restore the old alias nor finish this dump.
	replacement := entry
	replacement.ID++
	replacement.Original.Src = netip.MustParseAddr("192.168.1.21")
	replacement.Original.SrcPort++
	seq = nextDump()
	reply(nil, conntrack.EncodeTestEntry(replacement, seq), conntrack.EncodeTestEntry(entry, failedSeq),
		netlinkcapture.Message{Sequence: failedSeq, Type: unix.NLMSG_DONE})
	checkFallback(nil)
	reply(nil, netlinkcapture.Message{Sequence: seq, Type: unix.NLMSG_DONE})
	export(replacement.Original.Src.String(), replacement.Original.SrcPort, true)

	// A broken subscription must also fall back to observed tuples. The new
	// socket starts with an empty cache and its own sequence numbers.
	reply(io.EOF)
	nl = second
	checkFallback(&replacement)
	seq = nextDump()
	reply(nil, conntrack.EncodeTestEntry(entry, seq), netlinkcapture.Message{Sequence: seq, Type: unix.NLMSG_DONE})
	export(entry.Original.Src.String(), entry.Original.SrcPort, true)
}

// Run captured bytes through ReFlow's processor and encoder and assert what
// arrives at the collector socket after sending through its UDP sink.
func newFlowExporter(t *testing.T, src *conntrack.Source, observed conntrack.Tuple) func(string, uint16, bool) map[string]any {
	t.Helper()
	collector, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = collector.Close() })
	out, err := sink.New(config.SinkConfig{Type: "udp", Address: collector.LocalAddr().String()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = out.Close() })
	p := processor.NewBuiltin(config.ProcessorConfig{Builtin: config.BuiltinProcessorConfig{
		Conntrack: config.ConntrackProcessorConfig{Input: src.Name(), TupleView: "pre_nat"},
	}})
	if err := p.BindConntrackInput(src); err != nil {
		t.Fatal(err)
	}
	encoder := encode.NewJSONEncoder(config.EncoderConfig{})
	frame := make([]byte, 54)
	frame[12], frame[14], frame[17], frame[23], frame[46] = 8, 0x45, 40, 6, 0x50
	copy(frame[26:30], observed.Src.AsSlice())
	copy(frame[30:34], observed.Dst.AsSlice())
	binary.BigEndian.PutUint16(frame[34:36], observed.SrcPort)
	binary.BigEndian.PutUint16(frame[36:38], observed.DstPort)

	return func(srcAddr string, srcPort uint16, enriched bool) map[string]any {
		t.Helper()
		flows, err := p.Process(&event.Event{Source: event.SourceMetadata{Network: "af_packet", Type: "bytes"}, Payload: frame})
		if err != nil || len(flows) != 1 {
			t.Fatalf("processing returned %d flows: %v", len(flows), err)
		}
		payloads, err := encoder.Encode(flows[0])
		if err != nil || len(payloads) != 1 {
			t.Fatalf("encoding returned %d payloads: %v", len(payloads), err)
		}
		if err := out.Send(payloads[0]); err != nil {
			t.Fatal(err)
		}
		if err := collector.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		packet := make([]byte, 8192)
		n, _, err := collector.ReadFrom(packet)
		if err != nil {
			t.Fatal(err)
		}
		var got event.Event
		if err := json.Unmarshal(packet[:n], &got); err != nil {
			t.Fatal(err)
		}
		fields := got.Fields
		if fields["src_addr"] != srcAddr || fields["src_port"] != float64(srcPort) ||
			fields["conntrack_match"] != enriched || fields["packets"] != float64(1) {
			t.Fatalf("exported fields = %v, want src %s:%d, conntrack_match=%t, packets=1", fields, srcAddr, srcPort, enriched)
		}
		if enriched {
			if fields["nat_src_addr"] != observed.Src.String() || fields["nat_src_port"] != float64(observed.SrcPort) {
				t.Fatalf("enriched export missing translated endpoint: %v", fields)
			}
			if fields["conntrack_stale"] != nil {
				t.Fatalf("confirmed mapping marked stale: %v", fields)
			}
		} else if fields["nat_src_addr"] != nil || fields["nat_src_port"] != nil {
			t.Fatalf("unenriched export contains stale NAT fields: %v", fields)
		}
		return fields
	}
}

type netlinkRead struct {
	messages  []netlinkcapture.Message
	err       error
	processed chan struct{}
}

type scriptedNetlink struct {
	ctx       context.Context
	dumps     chan uint32
	replies   chan netlinkRead
	processed chan struct{}
	sequence  uint32
}

func (s *scriptedNetlink) Send(uint16, uint16, []byte) (uint32, error) {
	s.sequence++
	select {
	case s.dumps <- s.sequence:
		return s.sequence, nil
	case <-s.ctx.Done():
		return 0, s.ctx.Err()
	}
}

func (s *scriptedNetlink) Read(ctx context.Context) ([]netlinkcapture.Message, error) {
	s.acknowledgeRead()
	select {
	case reply := <-s.replies:
		s.processed = reply.processed
		return reply.messages, reply.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *scriptedNetlink) Close() error {
	s.acknowledgeRead()
	return nil
}

func (s *scriptedNetlink) acknowledgeRead() {
	if s.processed != nil {
		close(s.processed)
		s.processed = nil
	}
}
