package encode

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/netsampler/goflow2/v3/decoders/netflow"
	"github.com/netsampler/goflow2/v3/decoders/netflowlegacy"
	"github.com/netsampler/goflow2/v3/decoders/sflow"
	flowpb "github.com/netsampler/goflow2/v3/pb"
	"github.com/netsampler/goflow2/v3/pkg/reflow/aggregate"
	"github.com/netsampler/goflow2/v3/pkg/reflow/config"
	"github.com/netsampler/goflow2/v3/pkg/reflow/event"
	"github.com/netsampler/goflow2/v3/pkg/reflow/processor"
	"github.com/netsampler/goflow2/v3/utils/store/templates"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

func TestJSONEncoderDropsConfiguredFieldsFromCanonicalOutput(t *testing.T) {
	enc := NewJSONEncoder(config.EncoderConfig{
		Type: "json",
		JSON: config.JSONConfig{
			Flavor:     "canonical",
			DropFields: []string{"header_data"},
		},
	})

	evt := &event.Event{
		Fields: map[string]any{
			"header_data": []byte{0, 1, 2, 3},
			"src_addr":    "192.0.2.10",
		},
	}

	payloads, err := enc.Encode(evt)
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected 1 payload, got %d", len(payloads))
	}

	var decoded map[string]any
	if err := json.Unmarshal(payloads[0], &decoded); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	fields, ok := decoded["fields"].(map[string]any)
	if !ok {
		t.Fatalf("expected fields object in payload, got %#v", decoded["fields"])
	}
	if _, exists := fields["header_data"]; exists {
		t.Fatalf("expected header_data to be dropped, got %#v", fields)
	}
	if fields["src_addr"] != "192.0.2.10" {
		t.Fatalf("expected src_addr to be preserved, got %#v", fields["src_addr"])
	}

	if _, exists := evt.Fields["header_data"]; !exists {
		t.Fatalf("expected original event fields to remain unchanged")
	}
}

func TestJSONEncoderKeepsConfiguredOutputFields(t *testing.T) {
	evt := &event.Event{
		Kind: "data",
		Fields: map[string]any{
			"src_addr": "192.0.2.10",
			"bytes":    uint64(64),
			"input_if": uint32(7),
		},
	}
	for _, tt := range []struct {
		flavor string
		field  string
		want   any
	}{
		{flavor: "canonical", field: "src_addr", want: "192.0.2.10"},
		{flavor: "vendor", field: "src_addr", want: "192.0.2.10"},
		{flavor: "goflow2v2", field: "in_if", want: float64(7)},
	} {
		t.Run(tt.flavor, func(t *testing.T) {
			enc := NewJSONEncoder(config.EncoderConfig{JSON: config.JSONConfig{
				Flavor: tt.flavor, KeepFields: []string{tt.field, "bytes"}, DropFields: []string{"bytes"},
			}})
			payloads, err := enc.Encode(evt)
			if err != nil || len(payloads) != 1 {
				t.Fatalf("Encode returned %d payloads: %v", len(payloads), err)
			}
			var decoded map[string]any
			if err := json.Unmarshal(payloads[0], &decoded); err != nil {
				t.Fatal(err)
			}
			fields := decoded
			if tt.flavor == "canonical" {
				if decoded["kind"] != evt.Kind {
					t.Fatalf("canonical envelope lost its kind: %#v", decoded)
				}
				fields, _ = decoded["fields"].(map[string]any)
			}
			if len(fields) != 1 || fields[tt.field] != tt.want {
				t.Fatalf("got %#v, want only %s=%v", fields, tt.field, tt.want)
			}
		})
	}
}

func TestJSONEncoderGoFlow2V2PrefersNanosecondTimeFields(t *testing.T) {
	enc := NewJSONEncoder(config.EncoderConfig{
		Type: "json",
		JSON: config.JSONConfig{
			Flavor: "goflow2v2",
		},
	})

	payloads, err := enc.Encode(&event.Event{
		Fields: map[string]any{
			"flow_type":          "sflow",
			"start_time_unix":    int64(1_700_000_000_100),
			"end_time_unix":      int64(1_700_000_000_900),
			"time_flow_start_ns": int64(1_700_000_000_100_123_456),
			"time_flow_end_ns":   int64(1_700_000_000_900_123_456),
		},
	})
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected 1 payload, got %d", len(payloads))
	}

	dec := json.NewDecoder(bytes.NewReader(payloads[0]))
	dec.UseNumber()
	var decoded map[string]any
	if err := dec.Decode(&decoded); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	numberField := func(key string) int64 {
		t.Helper()
		number, ok := decoded[key].(json.Number)
		if !ok {
			t.Fatalf("expected %s to be json.Number, got %T", key, decoded[key])
		}
		value, err := number.Int64()
		if err != nil {
			t.Fatalf("parse %s: %v", key, err)
		}
		return value
	}

	startNS := numberField("time_flow_start_ns")
	if startNS != 1_700_000_000_100_123_456 {
		t.Fatalf("expected nanosecond start time, got %d", startNS)
	}
	endNS := numberField("time_flow_end_ns")
	if endNS != 1_700_000_000_900_123_456 {
		t.Fatalf("expected nanosecond end time, got %d", endNS)
	}
}

func TestJSONEncoderGoFlow2V2UsesSourceSamplingMetadata(t *testing.T) {
	enc := NewJSONEncoder(config.EncoderConfig{
		Type: "json",
		JSON: config.JSONConfig{
			Flavor: "goflow2v2",
		},
	})

	payloads, err := enc.Encode(&event.Event{
		Source: event.SourceMetadata{
			AgentIP: "198.51.100.99",
			Sampling: &event.SamplingMetadata{
				Rate: 250,
			},
		},
		Fields: map[string]any{
			"agent_ip":      "192.0.2.1",
			"sampling_rate": uint32(100),
		},
	})
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}

	dec := json.NewDecoder(bytes.NewReader(payloads[0]))
	dec.UseNumber()
	var decoded map[string]any
	if err := dec.Decode(&decoded); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if decoded["sampler_address"] != encodeIPBytes("198.51.100.99") {
		t.Fatalf("expected source sampler_address, got %#v", decoded["sampler_address"])
	}
	rate, ok := decoded["sampling_rate"].(json.Number)
	if !ok {
		t.Fatalf("expected sampling_rate json.Number, got %T", decoded["sampling_rate"])
	}
	if got, _ := rate.Int64(); got != 250 {
		t.Fatalf("expected source sampling_rate 250, got %d", got)
	}
}

func TestProtobufEncoderEncodesCanonicalFlowMessage(t *testing.T) {
	enc, err := New(config.EncoderConfig{
		Type: "protobuf",
		Protobuf: config.ProtobufConfig{
			Flavor: "canonical",
		},
	})
	if err != nil {
		t.Fatalf("New returned error: %v", err)
	}

	payloads, err := enc.Encode(&event.Event{
		ReceivedAt: time.Unix(1, 200).UTC(),
		Source: event.SourceMetadata{
			AgentIP: "192.0.2.1",
			Sampling: &event.SamplingMetadata{
				Rate: 100,
			},
		},
		Fields: map[string]any{
			"flow_type":          "sflow",
			"start_time_unix":    int64(1700000000100),
			"end_time_unix":      int64(1700000000900),
			"time_flow_start_ns": int64(1_700_000_000_100_123_456),
			"time_flow_end_ns":   int64(1_700_000_000_900_123_456),
			"bytes":              int64(321),
			"packets":            int64(7),
			"src_addr":           "192.0.2.10",
			"dst_addr":           "192.0.2.20",
			"proto":              uint32(17),
			"src_port":           uint32(1234),
			"dst_port":           uint32(4321),
			"input_if":           uint32(9),
			"output_if":          uint32(10),
		},
	})
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected 1 payload, got %d", len(payloads))
	}

	msg := decodeFlowMessage(t, payloads[0])
	if msg.Type != flowpb.FlowMessage_SFLOW_5 {
		t.Fatalf("expected type SFLOW_5, got %v", msg.Type)
	}
	if msg.SamplingRate != 100 {
		t.Fatalf("expected sampling_rate 100, got %d", msg.SamplingRate)
	}
	if !bytes.Equal(msg.SamplerAddress, []byte{192, 0, 2, 1}) {
		t.Fatalf("expected sampler_address 192.0.2.1, got %v", msg.SamplerAddress)
	}
	if msg.Bytes != 321 || msg.Packets != 7 {
		t.Fatalf("expected bytes=321 packets=7, got bytes=%d packets=%d", msg.Bytes, msg.Packets)
	}
	if msg.TimeFlowStartNs != 1_700_000_000_100_123_456 || msg.TimeFlowEndNs != 1_700_000_000_900_123_456 {
		t.Fatalf("expected nanosecond flow window, got start=%d end=%d", msg.TimeFlowStartNs, msg.TimeFlowEndNs)
	}
	if msg.SrcPort != 1234 || msg.DstPort != 4321 {
		t.Fatalf("expected ports 1234/4321, got %d/%d", msg.SrcPort, msg.DstPort)
	}
	original := bytes.Clone(payloads[0])
	for _, tt := range []struct {
		address string
		want    []byte
	}{
		{"192.0.2.10", []byte{192, 0, 2, 10}},
		{"2001:db8::10", []byte{0x20, 1, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x10}},
		{"::ffff:192.0.2.10", []byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, 192, 0, 2, 10}},
	} {
		t.Run(tt.address, func(t *testing.T) {
			encoded, err := enc.Encode(&event.Event{
				Source: event.SourceMetadata{AgentIP: tt.address},
				Fields: map[string]any{"src_addr": tt.address, "dst_addr": tt.address},
			})
			if err != nil {
				t.Fatal(err)
			}
			msg := decodeFlowMessage(t, encoded[0])
			if !bytes.Equal(msg.SamplerAddress, tt.want) || !bytes.Equal(msg.SrcAddr, tt.want) || !bytes.Equal(msg.DstAddr, tt.want) {
				t.Fatalf("IP wire bytes: sampler=%x src=%x dst=%x want=%x", msg.SamplerAddress, msg.SrcAddr, msg.DstAddr, tt.want)
			}
		})
	}
	if !bytes.Equal(payloads[0], original) {
		t.Fatal("later Encode mutated the previous output")
	}
}

func TestProtobufEncoderUsesSourceSamplingMetadata(t *testing.T) {
	enc, err := New(config.EncoderConfig{
		Type: "protobuf",
		Protobuf: config.ProtobufConfig{
			Flavor: "canonical",
		},
	})
	if err != nil {
		t.Fatalf("New returned error: %v", err)
	}

	payloads, err := enc.Encode(&event.Event{
		Source: event.SourceMetadata{
			AgentIP: "198.51.100.99",
			Sampling: &event.SamplingMetadata{
				Rate: 250,
			},
		},
		Fields: map[string]any{
			"agent_ip":      "192.0.2.1",
			"sampling_rate": uint32(100),
		},
	})
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}

	msg := decodeFlowMessage(t, payloads[0])
	if msg.SamplingRate != 250 {
		t.Fatalf("expected source sampling_rate 250, got %d", msg.SamplingRate)
	}
	if !bytes.Equal(msg.SamplerAddress, []byte{198, 51, 100, 99}) {
		t.Fatalf("expected source sampler_address 198.51.100.99, got %v", msg.SamplerAddress)
	}
}

func TestProtobufEncoderSupportsGoFlow2V2Flavor(t *testing.T) {
	enc, err := New(config.EncoderConfig{
		Type: "protobuf",
		Protobuf: config.ProtobufConfig{
			Flavor:         "goflow2v2",
			LengthPrefixed: true,
		},
	})
	if err != nil {
		t.Fatalf("New returned error: %v", err)
	}

	payloads, err := enc.Encode(&event.Event{
		Fields: map[string]any{
			"flow_type": "netflowv9",
			"src_addr":  "192.0.2.10",
			"dst_addr":  "192.0.2.20",
			"bytes":     int64(321),
		},
	})
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}

	msg := decodeDelimitedFlowMessage(t, payloads[0])
	if msg.Type != flowpb.FlowMessage_NETFLOW_V9 {
		t.Fatalf("expected type NETFLOW_V9, got %v", msg.Type)
	}
	if msg.Bytes != 321 {
		t.Fatalf("expected bytes=321, got %d", msg.Bytes)
	}

	enc, err = New(config.EncoderConfig{
		Type:     "protobuf",
		Protobuf: config.ProtobufConfig{Flavor: "goflow2v2", LengthPrefixed: true, ExportAll: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ valueLen, bodyLen, prefixLen int }{
		{117, 127, 1}, {118, 128, 2}, {16371, 16383, 2}, {16372, 16384, 3},
	} {
		t.Run(fmt.Sprintf("body_%d", tt.bodyLen), func(t *testing.T) {
			value := strings.Repeat("x", tt.valueLen)
			encoded, err := enc.Encode(&event.Event{Fields: map[string]any{"pad": value}})
			if err != nil {
				t.Fatal(err)
			}
			size, n := protowire.ConsumeVarint(encoded[0])
			if n != tt.prefixLen || size != uint64(tt.bodyLen) || len(encoded[0]) != n+int(size) {
				t.Fatalf("framing: prefix=%d size=%d length=%d, want prefix=%d body=%d", n, size, len(encoded[0]), tt.prefixLen, tt.bodyLen)
			}
			if extras := decodeProtobufExtraFields(t, encoded[0][n:]); extras["pad"] != value {
				t.Fatalf("framed custom field: got %v", extras)
			}
			original := bytes.Clone(encoded[0])
			if _, err := enc.Encode(&event.Event{Fields: map[string]any{"pad": "next"}}); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(encoded[0], original) {
				t.Fatal("later Encode mutated the previous framed output")
			}
		})
	}
}

func TestGenerateProtobufDefinitionDescribesReFlowFields(t *testing.T) {
	definition, err := GenerateProtobufDefinition(config.ProtobufConfig{Flavor: "canonical"})
	if err != nil {
		t.Fatalf("GenerateProtobufDefinition returned error: %v", err)
	}

	for _, want := range []string{
		"syntax = \"proto3\";",
		"enum FlowType {",
		"FlowType type = 1;",
		"uint64 time_received_ns = 110;",
		"bytes src_addr = 6;",
		"bytes dst_addr = 7;",
		"uint32 proto = 20;",
		"uint32 observation_domain_id = 70;",
	} {
		if !strings.Contains(definition, want) {
			t.Fatalf("expected generated protobuf definition to contain %q:\n%s", want, definition)
		}
	}
}

func TestGenerateProtobufDefinitionRejectsUnsupportedFlavor(t *testing.T) {
	if _, err := GenerateProtobufDefinition(config.ProtobufConfig{Flavor: "custom"}); err == nil {
		t.Fatalf("expected unsupported flavor error")
	}
}

func TestProtobufEncoderExportAllFieldsAsExtraKVs(t *testing.T) {
	enc, err := New(config.EncoderConfig{
		Type: "protobuf",
		Protobuf: config.ProtobufConfig{
			Flavor:    "canonical",
			ExportAll: true,
		},
	})
	if err != nil {
		t.Fatalf("New returned error: %v", err)
	}

	longValue := strings.Repeat("edge-", 200)
	payloads, err := enc.Encode(&event.Event{
		Fields: map[string]any{
			"src_addr":     "192.0.2.10",
			"custom_name":  "edge-a",
			"custom_count": uint64(42),
			"custom_delta": int64(-7),
			"custom_ok":    true,
			"custom_raw":   []byte{0xde, 0xad},
			"custom_load":  float64(1.5),
			"custom_tags":  []string{"wan", "sampled"},
			"custom_long":  longValue,
			"custom_nil":   nil,
			"":             "ignored",
		},
	})
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}
	extras := decodeProtobufExtraFields(t, payloads[0])

	if got := extras["custom_name"]; got != "edge-a" {
		t.Fatalf("expected custom_name=edge-a, got %#v", got)
	}
	if got := extras["custom_count"]; got != uint64(42) {
		t.Fatalf("expected custom_count=42, got %#v", got)
	}
	if got := extras["custom_delta"]; got != int64(-7) {
		t.Fatalf("expected custom_delta=-7, got %#v", got)
	}
	if got := extras["custom_ok"]; got != true {
		t.Fatalf("expected custom_ok=true, got %#v", got)
	}
	if got := extras["custom_raw"]; !bytes.Equal(got.([]byte), []byte{0xde, 0xad}) {
		t.Fatalf("expected custom_raw bytes, got %#v", got)
	}
	if got := extras["custom_load"]; got != float64(1.5) {
		t.Fatalf("expected custom_load=1.5, got %#v", got)
	}
	if got := extras["custom_tags"]; got != `["wan","sampled"]` {
		t.Fatalf("expected custom_tags JSON, got %#v", got)
	}
	if got := extras["src_addr"]; got != "192.0.2.10" {
		t.Fatalf("expected export_all to include src_addr extra, got %#v", got)
	}
	if len(extras) != 10 || extras["custom_nil"] != "null" || extras["custom_long"] != longValue {
		t.Fatalf("expected long and null fields with empty key omitted, got %v", extras)
	}
	original := bytes.Clone(payloads[0])
	next, err := enc.Encode(&event.Event{Fields: map[string]any{"custom_name": "edge-b"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := decodeProtobufExtraFields(t, next[0]); len(got) != 1 || got["custom_name"] != "edge-b" {
		t.Fatalf("unexpected next event extras: %v", got)
	}
	if !bytes.Equal(payloads[0], original) {
		t.Fatal("later Encode mutated the previous export_all output")
	}
}

func TestGenerateProtobufDefinitionIncludesExtraKVSchema(t *testing.T) {
	definition, err := GenerateProtobufDefinition(config.ProtobufConfig{
		Flavor:    "canonical",
		ExportAll: true,
	})
	if err != nil {
		t.Fatalf("GenerateProtobufDefinition returned error: %v", err)
	}

	for _, want := range []string{
		"repeated ExtraField extra = 1000;",
		"message ExtraField {",
		"oneof value {",
		"string string_value = 2;",
		"string json_value = 8;",
	} {
		if !strings.Contains(definition, want) {
			t.Fatalf("expected generated protobuf definition to contain %q:\n%s", want, definition)
		}
	}
}

func TestSFlowEncoderUsesEventAgentIPBeforeConfiguredFallback(t *testing.T) {
	enc := NewSFlowEncoder(config.EncoderConfig{
		Type: "sflow",
		SFlow: config.SFlowConfig{
			AgentIP: "203.0.113.10",
		},
	})

	payloads, err := enc.Encode(testSFlowEvent("198.51.100.10"))
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected 1 payload, got %d", len(payloads))
	}

	packet := decodeSFlowPacket(t, payloads[0])
	got, ok := netip.AddrFromSlice(packet.AgentIP)
	if !ok || got.String() != "198.51.100.10" {
		t.Fatalf("expected event agent_ip 198.51.100.10, got %s", got.String())
	}
}

func TestSFlowEncoderUsesConfiguredAgentIPFallback(t *testing.T) {
	enc := NewSFlowEncoder(config.EncoderConfig{
		Type: "sflow",
		SFlow: config.SFlowConfig{
			AgentIP: "203.0.113.10",
		},
	})

	payloads, err := enc.Encode(&event.Event{
		Fields: map[string]any{
			"protocol":        uint32(1),
			"frame_length":    uint32(60),
			"original_length": uint32(60),
			"header_data":     []byte{0, 1, 2, 3},
		},
	})
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected 1 payload, got %d", len(payloads))
	}

	packet := decodeSFlowPacket(t, payloads[0])
	got, ok := netip.AddrFromSlice(packet.AgentIP)
	if !ok || got.String() != "203.0.113.10" {
		t.Fatalf("expected configured agent_ip fallback 203.0.113.10, got %s", got.String())
	}
}

func TestSFlowEncoderUsesAgentIPv6Field(t *testing.T) {
	enc := NewSFlowEncoder(config.EncoderConfig{
		Type: "sflow",
	})

	payloads, err := enc.Encode(&event.Event{
		Fields: map[string]any{
			"agent_ipv6":      "2001:db8::10",
			"agent_ip":        "192.0.2.10",
			"protocol":        uint32(1),
			"frame_length":    uint32(60),
			"original_length": uint32(60),
			"header_data":     []byte{0, 1, 2, 3},
		},
	})
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected 1 payload, got %d", len(payloads))
	}

	packet := decodeSFlowPacket(t, payloads[0])
	got, ok := netip.AddrFromSlice(packet.AgentIP)
	if !ok || got.String() != "2001:db8::10" {
		t.Fatalf("expected agent_ipv6 field 2001:db8::10, got %s", got.String())
	}
}

func TestSFlowEncoderIgnoresControlEvents(t *testing.T) {
	enc := NewSFlowEncoder(config.EncoderConfig{Type: "sflow"})

	payloads, err := enc.Encode(&event.Event{
		Kind: "control",
		Control: &event.ControlMetadata{
			Type:   "source_init",
			Stream: "options_data",
		},
		Fields: map[string]any{
			"agent_ip":      "192.0.2.1",
			"source_id":     uint32(4),
			"sampling_rate": uint32(1),
			"sample_pool":   uint32(0),
			"drops":         uint32(0),
			"input_if":      uint32(4),
			"output_if":     uint32(4),
		},
	})
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}
	if len(payloads) != 0 {
		t.Fatalf("expected control event to be ignored, got %d payloads", len(payloads))
	}

	payloads, err = enc.Encode(testSFlowEvent("198.51.100.10"))
	if err != nil {
		t.Fatalf("Encode(data) returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected data event to still encode, got %d payloads", len(payloads))
	}
}

func TestSFlowEncoderFallsBackToLoopbackAgentIP(t *testing.T) {
	enc := NewSFlowEncoder(config.EncoderConfig{
		Type: "sflow",
	})

	payloads, err := enc.Encode(&event.Event{
		Fields: map[string]any{
			"protocol":        uint32(1),
			"frame_length":    uint32(60),
			"original_length": uint32(60),
			"header_data":     []byte{0, 1, 2, 3},
		},
	})
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected 1 payload, got %d", len(payloads))
	}

	packet := decodeSFlowPacket(t, payloads[0])
	got, ok := netip.AddrFromSlice(packet.AgentIP)
	if !ok || got.String() != "127.0.0.1" {
		t.Fatalf("expected loopback fallback agent_ip 127.0.0.1, got %s", got.String())
	}
}

func TestSFlowEncoderSplitsBatchByAgentIPWhenConfigured(t *testing.T) {
	batchOverAgent := false
	enc := NewSFlowEncoder(config.EncoderConfig{
		Type: "sflow",
		Batch: config.BatchConfig{
			Enabled: testBoolPtr(true),
		},
		SFlow: config.SFlowConfig{
			BatchOver: config.SFlowBatchOverConfig{
				AgentIP: &batchOverAgent,
			},
		},
	})

	payloads, err := enc.Encode(testSFlowEvent("198.51.100.10"))
	if err != nil {
		t.Fatalf("Encode(first) returned error: %v", err)
	}
	if len(payloads) != 0 {
		t.Fatalf("expected no payload on first buffered encode, got %d", len(payloads))
	}

	payloads, err = enc.Encode(testSFlowEvent("198.51.100.20"))
	if err != nil {
		t.Fatalf("Encode(second) returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected 1 flushed payload on incompatible second encode, got %d", len(payloads))
	}
	firstPacket := decodeSFlowPacket(t, payloads[0])
	firstAgent, ok := netip.AddrFromSlice(firstPacket.AgentIP)
	if !ok || firstAgent.String() != "198.51.100.10" {
		t.Fatalf("expected first flushed packet agent_ip 198.51.100.10, got %v", firstPacket.AgentIP)
	}

	payloads, err = enc.Flush()
	if err != nil {
		t.Fatalf("Flush returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected 1 remaining payload on final flush, got %d", len(payloads))
	}
	secondPacket := decodeSFlowPacket(t, payloads[0])
	secondAgent, ok := netip.AddrFromSlice(secondPacket.AgentIP)
	if !ok || secondAgent.String() != "198.51.100.20" {
		t.Fatalf("expected second flushed packet agent_ip 198.51.100.20, got %v", secondPacket.AgentIP)
	}
}

func TestSFlowEncoderDropsOversizedSampleWithoutError(t *testing.T) {
	enc := NewSFlowEncoder(config.EncoderConfig{
		Type:             "sflow",
		MaxDatagramBytes: 64,
	})

	payloads, err := enc.Encode(&event.Event{
		Fields: map[string]any{
			"agent_ip":        "192.0.2.1",
			"protocol":        uint32(1),
			"frame_length":    uint32(200),
			"original_length": uint32(200),
			"header_data":     bytes.Repeat([]byte{0xaa}, 200),
		},
	})
	if err != nil {
		t.Fatalf("Encode returned error for oversized sample: %v", err)
	}
	if len(payloads) != 0 {
		t.Fatalf("expected oversized sample to be dropped without payload, got %d payloads", len(payloads))
	}
}

func TestSFlowEncoderTruncatesOversizedSampleWhenEnabled(t *testing.T) {
	enc := NewSFlowEncoder(config.EncoderConfig{
		Type:             "sflow",
		MaxDatagramBytes: 96,
		AllowTruncate:    testBoolPtr(true),
	})

	originalHeader := bytes.Repeat([]byte{0xaa}, 200)
	payloads, err := enc.Encode(&event.Event{
		Fields: map[string]any{
			"agent_ip":        "192.0.2.1",
			"protocol":        uint32(1),
			"frame_length":    uint32(200),
			"original_length": uint32(200),
			"header_data":     originalHeader,
		},
	})
	if err != nil {
		t.Fatalf("Encode returned error for truncatable sample: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected one truncated payload, got %d", len(payloads))
	}

	packet := decodeSFlowPacket(t, payloads[0])
	sample := packet.Samples[0].(sflow.FlowSample)
	header := sample.Records[0].Data.(sflow.SampledHeader)
	if len(header.HeaderData) >= len(originalHeader) {
		t.Fatalf("expected truncated header_data length < %d, got %d", len(originalHeader), len(header.HeaderData))
	}
	if int(header.OriginalLength) != len(header.HeaderData) {
		t.Fatalf("expected OriginalLength=%d to match truncated header_data length, got %d", len(header.HeaderData), header.OriginalLength)
	}
}

func TestSFlowEncoderCapsHeadersBeforeBatching(t *testing.T) {
	enc := NewSFlowEncoder(config.EncoderConfig{
		Type:             "sflow",
		MaxDatagramBytes: 400,
		AllowTruncate:    testBoolPtr(true),
		Batch: config.BatchConfig{
			Enabled:    testBoolPtr(true),
			MaxRecords: 2,
		},
		SFlow: config.SFlowConfig{
			MaxHeaderBytes: 64,
		},
	})

	first, err := enc.Encode(&event.Event{
		Fields: map[string]any{
			"agent_ip":        "192.0.2.1",
			"protocol":        uint32(1),
			"frame_length":    uint32(200),
			"original_length": uint32(200),
			"header_data":     bytes.Repeat([]byte{0xaa}, 200),
		},
	})
	if err != nil {
		t.Fatalf("Encode(first) returned error: %v", err)
	}
	if len(first) != 0 {
		t.Fatalf("expected first batched event to stay buffered, got %d payloads", len(first))
	}
	second, err := enc.Encode(&event.Event{
		Fields: map[string]any{
			"agent_ip":        "192.0.2.1",
			"protocol":        uint32(1),
			"frame_length":    uint32(200),
			"original_length": uint32(200),
			"header_data":     bytes.Repeat([]byte{0xbb}, 200),
		},
	})
	if err != nil {
		t.Fatalf("Encode(second) returned error: %v", err)
	}
	if len(second) != 1 {
		t.Fatalf("expected one batched payload, got %d", len(second))
	}

	packet := decodeSFlowPacket(t, second[0])
	if len(packet.Samples) != 2 {
		t.Fatalf("expected two samples in one datagram, got %d", len(packet.Samples))
	}
	for i, raw := range packet.Samples {
		sample := raw.(sflow.FlowSample)
		header := sample.Records[0].Data.(sflow.SampledHeader)
		if len(header.HeaderData) != 64 {
			t.Fatalf("sample %d expected capped header_data length 64, got %d", i, len(header.HeaderData))
		}
		if header.OriginalLength != 64 {
			t.Fatalf("sample %d expected original_length/header_size 64, got %d", i, header.OriginalLength)
		}
		if header.FrameLength != 200 {
			t.Fatalf("sample %d expected frame_length 200, got %d", i, header.FrameLength)
		}
	}
}

func TestSFlowEncoderBatchMaxBytesDoesNotUseFieldEstimate(t *testing.T) {
	enc := NewSFlowEncoder(config.EncoderConfig{
		Type:             "sflow",
		MaxDatagramBytes: 4096,
		AllowTruncate:    testBoolPtr(true),
		Batch: config.BatchConfig{
			Enabled:    testBoolPtr(true),
			MaxRecords: 32,
			MaxBytes:   4096,
		},
		SFlow: config.SFlowConfig{
			MaxHeaderBytes: 128,
		},
	})

	for i := 0; i < 3; i++ {
		evt := testSFlowEvent("198.51.100.10")
		for j := 0; j < 128; j++ {
			evt.Fields[fmt.Sprintf("unused_%03d", j)] = "this field is not encoded into sflow"
		}
		payloads, err := enc.Encode(evt)
		if err != nil {
			t.Fatalf("Encode(%d) returned error: %v", i, err)
		}
		if len(payloads) != 0 {
			t.Fatalf("expected event %d to stay buffered, got %d payloads", i, len(payloads))
		}
	}

	payloads, err := enc.Flush()
	if err != nil {
		t.Fatalf("Flush returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected one flushed sflow packet, got %d", len(payloads))
	}
	packet := decodeSFlowPacket(t, payloads[0])
	if len(packet.Samples) != 3 {
		t.Fatalf("expected three samples after timer-style flush, got %d", len(packet.Samples))
	}
}

func TestSFlowEncoderPacketSequenceAdvancesPerDatagram(t *testing.T) {
	enc := NewSFlowEncoder(config.EncoderConfig{
		Type: "sflow",
		Batch: config.BatchConfig{
			Enabled:    testBoolPtr(true),
			MaxRecords: 2,
		},
	})

	firstPayloads, err := enc.Encode(testSFlowEvent("198.51.100.10"))
	if err != nil {
		t.Fatalf("Encode(first) returned error: %v", err)
	}
	if len(firstPayloads) != 0 {
		t.Fatalf("expected first event to stay buffered, got %d payloads", len(firstPayloads))
	}

	secondPayloads, err := enc.Encode(testSFlowEvent("198.51.100.10"))
	if err != nil {
		t.Fatalf("Encode(second) returned error: %v", err)
	}
	if len(secondPayloads) != 1 {
		t.Fatalf("expected one flushed payload after second event, got %d", len(secondPayloads))
	}

	thirdPayloads, err := enc.Encode(testSFlowEvent("198.51.100.10"))
	if err != nil {
		t.Fatalf("Encode(third) returned error: %v", err)
	}
	if len(thirdPayloads) != 0 {
		t.Fatalf("expected third event to stay buffered, got %d payloads", len(thirdPayloads))
	}

	fourthPayloads, err := enc.Encode(testSFlowEvent("198.51.100.10"))
	if err != nil {
		t.Fatalf("Encode(fourth) returned error: %v", err)
	}
	if len(fourthPayloads) != 1 {
		t.Fatalf("expected one flushed payload after fourth event, got %d", len(fourthPayloads))
	}

	firstPacket := decodeSFlowPacket(t, secondPayloads[0])
	secondPacket := decodeSFlowPacket(t, fourthPayloads[0])
	if firstPacket.SequenceNumber != 1 {
		t.Fatalf("expected first packet sequence 1, got %d", firstPacket.SequenceNumber)
	}
	if secondPacket.SequenceNumber != 2 {
		t.Fatalf("expected second packet sequence 2, got %d", secondPacket.SequenceNumber)
	}
}

func TestSFlowEncoderDefaultsToOwnedPacketSequence(t *testing.T) {
	enc := NewSFlowEncoder(config.EncoderConfig{Type: "sflow"})

	first := testSFlowEvent("198.51.100.10")
	first.SFlow.SequenceNumber = 900
	second := testSFlowEvent("198.51.100.10")
	second.SFlow.SequenceNumber = 900

	firstPayloads, err := enc.Encode(first)
	if err != nil {
		t.Fatalf("Encode(first) returned error: %v", err)
	}
	secondPayloads, err := enc.Encode(second)
	if err != nil {
		t.Fatalf("Encode(second) returned error: %v", err)
	}

	firstPacket := decodeSFlowPacket(t, firstPayloads[0])
	secondPacket := decodeSFlowPacket(t, secondPayloads[0])
	if firstPacket.SequenceNumber != 1 {
		t.Fatalf("expected first packet sequence 1, got %d", firstPacket.SequenceNumber)
	}
	if secondPacket.SequenceNumber != 2 {
		t.Fatalf("expected second packet sequence 2, got %d", secondPacket.SequenceNumber)
	}
}

func TestSFlowEncoderCanUseMetadataPacketSequence(t *testing.T) {
	enc := NewSFlowEncoder(config.EncoderConfig{
		Type: "sflow",
		SFlow: config.SFlowConfig{
			UseMetadataSequenceNumber: true,
		},
	})

	evt := testSFlowEvent("198.51.100.10")
	evt.SFlow.SequenceNumber = 900

	payloads, err := enc.Encode(evt)
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}

	packet := decodeSFlowPacket(t, payloads[0])
	if packet.SequenceNumber != 900 {
		t.Fatalf("expected packet sequence from metadata 900, got %d", packet.SequenceNumber)
	}
}

func TestSFlowEncoderUsesEventSamplingRate(t *testing.T) {
	enc := NewSFlowEncoder(config.EncoderConfig{
		Type: "sflow",
	})

	evt := testSFlowEvent("198.51.100.10")
	evt.SFlow.SamplingRate = 100
	evt.SFlow.SamplePool = 12345
	evt.Fields["sampling_rate"] = uint32(100)
	evt.Fields["sample_pool"] = uint32(12345)

	payloads, err := enc.Encode(evt)
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected 1 payload, got %d", len(payloads))
	}

	packet := decodeSFlowPacket(t, payloads[0])
	sample := packet.Samples[0].(sflow.FlowSample)
	if sample.SamplingRate != 100 {
		t.Fatalf("expected sampling_rate 100, got %d", sample.SamplingRate)
	}
	if sample.SamplePool != 12345 {
		t.Fatalf("expected sample_pool 12345, got %d", sample.SamplePool)
	}
}

func TestSFlowEncoderUsesSourceSamplingMetadata(t *testing.T) {
	enc := NewSFlowEncoder(config.EncoderConfig{
		Type: "sflow",
	})

	evt := testSFlowEvent("198.51.100.10")
	evt.SFlow = nil
	evt.Source.AgentIP = "198.51.100.99"
	evt.Source.SourceID = 42
	evt.Source.Sampling = &event.SamplingMetadata{
		Rate:       250,
		SamplePool: 54321,
		Drops:      7,
	}
	evt.Fields["agent_ip"] = "192.0.2.1"
	evt.Fields["source_id"] = uint32(9)
	evt.Fields["sampling_rate"] = uint32(100)
	evt.Fields["sample_pool"] = uint32(12345)
	evt.Fields["drops"] = uint32(3)

	payloads, err := enc.Encode(evt)
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}

	packet := decodeSFlowPacket(t, payloads[0])
	gotAgent, ok := netip.AddrFromSlice(packet.AgentIP)
	if !ok || gotAgent.String() != "198.51.100.99" {
		t.Fatalf("expected source agent_ip 198.51.100.99, got %s", gotAgent.String())
	}
	sample := packet.Samples[0].(sflow.FlowSample)
	if sample.Header.SourceIdValue != 42 {
		t.Fatalf("expected source_id 42, got %d", sample.Header.SourceIdValue)
	}
	if sample.SamplingRate != 250 {
		t.Fatalf("expected source sampling_rate 250, got %d", sample.SamplingRate)
	}
	if sample.SamplePool != 54321 {
		t.Fatalf("expected source sample_pool 54321, got %d", sample.SamplePool)
	}
	if sample.Drops != 7 {
		t.Fatalf("expected source drops 7, got %d", sample.Drops)
	}
}

func TestSFlowEncoderSynthesizesExtendedNATAndMPLSRecords(t *testing.T) {
	enc := NewSFlowEncoder(config.EncoderConfig{Type: "sflow"})

	payloads, err := enc.Encode(&event.Event{
		Fields: map[string]any{
			"agent_ip":                    "192.0.2.10",
			"src_addr":                    "192.0.2.1",
			"dst_addr":                    "198.51.100.2",
			"proto":                       uint32(6),
			"nat_src_addr":                "203.0.113.10",
			"nat_dst_addr":                "203.0.113.20",
			"mpls_next_hop_addr":          "192.0.2.254",
			"mpls_label_stack_section_1":  []byte{0x00, 0x01, 0x11},
			"mpls_out_label_stack":        []uint32{0x00022200},
			"mpls_tunnel_lsp_name":        "lsp-a",
			"mpls_tunnel_id":              uint32(12),
			"mpls_vc_instance_name":       "vc-a",
			"mpls_vll_vc_id":              uint32(13),
			"mpls_ftn_descr":              "ftn-a",
			"mpls_ftn_mask":               uint32(24),
			"mpls_fec_addr_prefix_length": uint32(25),
		},
	})
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}

	packet := decodeSFlowPacket(t, payloads[0])
	sample := packet.Samples[0].(sflow.FlowSample)
	if len(sample.Records) != 7 {
		t.Fatalf("expected sampled header plus 6 extended records, got %d", len(sample.Records))
	}
	nat, ok := sample.Records[1].Data.(sflow.ExtendedNAT)
	if !ok {
		t.Fatalf("expected record 1 ExtendedNAT, got %T", sample.Records[1].Data)
	}
	if !bytes.Equal(nat.SrcAddress, []byte{203, 0, 113, 10}) || !bytes.Equal(nat.DstAddress, []byte{203, 0, 113, 20}) {
		t.Fatalf("unexpected NAT addresses: %#v", nat)
	}
	mpls, ok := sample.Records[2].Data.(sflow.ExtendedMPLS)
	if !ok {
		t.Fatalf("expected record 2 ExtendedMPLS, got %T", sample.Records[2].Data)
	}
	if !bytes.Equal(mpls.NextHop, []byte{192, 0, 2, 254}) || len(mpls.InLabelStack) != 1 || len(mpls.OutLabelStack) != 1 {
		t.Fatalf("unexpected MPLS record: %#v", mpls)
	}
	if got := sample.Records[3].Data.(sflow.ExtendedMPLSTunnel).TunnelLSPName; got != "lsp-a" {
		t.Fatalf("expected tunnel lsp name, got %q", got)
	}
	if got := sample.Records[4].Data.(sflow.ExtendedMPLSVC).VCInstanceName; got != "vc-a" {
		t.Fatalf("expected vc name, got %q", got)
	}
	if got := sample.Records[5].Data.(sflow.ExtendedMPLSFTN).MPLSFTNDescr; got != "ftn-a" {
		t.Fatalf("expected ftn descr, got %q", got)
	}
	if got := sample.Records[6].Data.(sflow.ExtendedMPLSLDPFEC).MPLSFecAddrPrefixLength; got != 25 {
		t.Fatalf("expected fec prefix length 25, got %d", got)
	}
}

func TestSFlowEncoderCanDisableSyntheticExtendedRecords(t *testing.T) {
	emitExtended := false
	enc := NewSFlowEncoder(config.EncoderConfig{
		Type: "sflow",
		SFlow: config.SFlowConfig{
			EmitExtendedRecords: &emitExtended,
		},
	})

	payloads, err := enc.Encode(&event.Event{
		Fields: map[string]any{
			"agent_ip":     "192.0.2.10",
			"src_addr":     "192.0.2.1",
			"dst_addr":     "198.51.100.2",
			"proto":        uint32(6),
			"nat_src_addr": "203.0.113.10",
			"mpls_label_1": uint32(17),
		},
	})
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}

	packet := decodeSFlowPacket(t, payloads[0])
	sample := packet.Samples[0].(sflow.FlowSample)
	if len(sample.Records) != 1 {
		t.Fatalf("expected only sampled header record, got %d", len(sample.Records))
	}
}

func TestSFlowEncoderForwardsPreservedEnterpriseRecord(t *testing.T) {
	enterpriseFormat := sflow.PackDataFormat(64512, 7)
	enc := NewSFlowEncoder(config.EncoderConfig{Type: "sflow"})

	payloads, err := enc.Encode(&event.Event{
		Fields: map[string]any{
			"agent_ip":        "192.0.2.10",
			"protocol":        uint32(1),
			"frame_length":    uint32(60),
			"original_length": uint32(4),
			"header_data":     []byte{1, 2, 3, 4},
			"nat_src_addr":    "203.0.113.10",
			"nat_dst_addr":    "203.0.113.20",
		},
		Internal: map[string]any{
			sflowFlowRecordsInternalKey: []sflow.FlowRecord{
				{Header: sflow.RecordHeader{DataFormat: enterpriseFormat}, Data: sflow.RawRecord{Data: []byte{0xde, 0xad, 0xbe, 0xef}}},
				{Data: sflow.ExtendedNAT{SrcAddress: []byte{198, 51, 100, 10}, DstAddress: []byte{198, 51, 100, 20}}},
			},
		},
	})
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}

	packet := decodeSFlowPacket(t, payloads[0])
	sample := packet.Samples[0].(sflow.FlowSample)
	if len(sample.Records) != 3 {
		t.Fatalf("expected sampled header plus preserved enterprise/NAT records, got %d", len(sample.Records))
	}
	raw := sample.Records[1].Data.(sflow.RawRecord)
	if sample.Records[1].Header.DataFormat != enterpriseFormat || !bytes.Equal(raw.Data, []byte{0xde, 0xad, 0xbe, 0xef}) {
		t.Fatalf("expected enterprise raw record to be forwarded, got %#v", sample.Records[1])
	}
	natCount := 0
	for _, record := range sample.Records {
		if _, ok := record.Data.(sflow.ExtendedNAT); ok {
			natCount++
		}
	}
	if natCount != 1 {
		t.Fatalf("expected preserved NAT to suppress synthetic duplicate, got %d NAT records", natCount)
	}
}

func TestSFlowEncoderEncodesPublicRawFlowRecordEnvelope(t *testing.T) {
	enterpriseFormat := sflow.PackDataFormat(64512, 7)
	enc := NewSFlowEncoder(config.EncoderConfig{Type: "sflow"})

	payloads, err := enc.Encode(&event.Event{
		Fields: map[string]any{
			"agent_ip":        "192.0.2.10",
			"protocol":        uint32(1),
			"frame_length":    uint32(60),
			"original_length": uint32(4),
			"header_data":     []byte{1, 2, 3, 4},
		},
		SFlow: &event.SFlowMetadata{
			Samples: []event.SFlowSampleMetadata{
				{
					RawFlowRecords: []event.SFlowRawRecord{
						{Enterprise: 64512, Format: 7, Data: []byte{0xde, 0xad, 0xbe, 0xef}},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}

	packet := decodeSFlowPacket(t, payloads[0])
	sample := packet.Samples[0].(sflow.FlowSample)
	if len(sample.Records) != 2 {
		t.Fatalf("expected sampled header plus raw enterprise record, got %d", len(sample.Records))
	}
	raw := sample.Records[1].Data.(sflow.RawRecord)
	if sample.Records[1].Header.DataFormat != enterpriseFormat || !bytes.Equal(raw.Data, []byte{0xde, 0xad, 0xbe, 0xef}) {
		t.Fatalf("expected public enterprise raw record to encode, got %#v", sample.Records[1])
	}
}

func TestSFlowEncoderEncodesPublicRawCounterRecordEnvelope(t *testing.T) {
	enterpriseFormat := sflow.PackDataFormat(64512, 9)
	enc := NewSFlowEncoder(config.EncoderConfig{Type: "sflow"})

	payloads, err := enc.Encode(&event.Event{
		SFlow: &event.SFlowMetadata{
			AgentIP:  "192.0.2.10",
			SourceID: 7,
			Samples: []event.SFlowSampleMetadata{
				{
					RawCounterRecords: []event.SFlowRawRecord{
						{Enterprise: 64512, Format: 9, Data: []byte{0xca, 0xfe, 0xba, 0xbe}},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}

	packet := decodeSFlowPacket(t, payloads[0])
	sample := packet.Samples[0].(sflow.CounterSample)
	if sample.Header.SourceIdValue != 7 {
		t.Fatalf("expected source_id 7, got %d", sample.Header.SourceIdValue)
	}
	if len(sample.Records) != 1 {
		t.Fatalf("expected one raw counter record, got %d", len(sample.Records))
	}
	raw := sample.Records[0].Data.(sflow.RawRecord)
	if sample.Records[0].Header.DataFormat != enterpriseFormat || !bytes.Equal(raw.Data, []byte{0xca, 0xfe, 0xba, 0xbe}) {
		t.Fatalf("expected public enterprise counter record to encode, got %#v", sample.Records[0])
	}
}

func TestSFlowEncoderEncodesPublicRawSampleEnvelope(t *testing.T) {
	enterpriseFormat := sflow.PackDataFormat(64512, 8)
	enc := NewSFlowEncoder(config.EncoderConfig{Type: "sflow"})

	payloads, err := enc.Encode(&event.Event{
		SFlow: &event.SFlowMetadata{
			AgentIP: "192.0.2.10",
			Samples: []event.SFlowSampleMetadata{
				{Enterprise: 64512, Format: 8, Data: []byte{1, 2, 3, 4}},
			},
		},
	})
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}

	packet := decodeSFlowPacket(t, payloads[0])
	sample := packet.Samples[0].(sflow.RawSample)
	if sample.Header.Format != enterpriseFormat || !bytes.Equal(sample.Data, []byte{1, 2, 3, 4}) {
		t.Fatalf("expected public raw sample to encode, got %#v", sample)
	}
}

func TestSFlowEncoderFallsBackWhenStandardRawSampleEnvelopeIsPartial(t *testing.T) {
	enc := NewSFlowEncoder(config.EncoderConfig{Type: "sflow"})
	headerData := mustDecodeHex(t, "00112233445566778899aabb8847000641404500004a00030000402f027ecb007101cb00710200006558aabbccddeeff020000000001810000640800450000200002000040018e93c000020ac633640a0800600d12340001cafebabe")

	// This is the malformed shape reported from reflow-squash: it is tagged as a
	// standard flow sample, but the bytes are only raw flow-record payload bytes.
	partialStandardSampleData := mustDecodeHex(t, "000000010000005c000000000000005c"+
		"00112233445566778899aabb8847000641404500004a00030000402f027ecb007101cb00710200006558aabbccddeeff020000000001810000640800450000200002000040018e93c000020ac633640a0800600d12340001cafebabe"+
		"000003ee0000001000000000000000010006410000000000")

	payloads, err := enc.Encode(&event.Event{
		Fields: map[string]any{
			"agent_ip":        "127.0.0.1",
			"protocol":        uint32(1),
			"frame_length":    uint32(len(headerData)),
			"original_length": uint32(len(headerData)),
			"header_data":     headerData,
		},
		SFlow: &event.SFlowMetadata{
			Samples: []event.SFlowSampleMetadata{
				{Format: sflow.SAMPLE_FORMAT_FLOW, Data: partialStandardSampleData},
			},
		},
	})
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected one payload, got %d", len(payloads))
	}

	packet := decodeSFlowPacket(t, payloads[0])
	sample, ok := packet.Samples[0].(sflow.FlowSample)
	if !ok {
		t.Fatalf("expected valid flow sample, got %T", packet.Samples[0])
	}
	if len(sample.Records) != 1 {
		t.Fatalf("expected one sampled-header record, got %d", len(sample.Records))
	}
	header := sample.Records[0].Data.(sflow.SampledHeader)
	if !bytes.Equal(header.HeaderData, headerData) {
		t.Fatalf("expected sampled header bytes to round-trip")
	}
}

func TestSFlowEncoderBuildsPseudoHeaderFromTuple(t *testing.T) {
	enc := NewSFlowEncoder(config.EncoderConfig{Type: "sflow"})

	evt := &event.Event{
		Fields: map[string]any{
			"agent_ip":  "192.0.2.10",
			"src_addr":  "192.0.2.1",
			"dst_addr":  "198.51.100.2",
			"src_port":  uint32(12345),
			"dst_port":  uint32(443),
			"proto":     uint32(6),
			"input_if":  uint32(10),
			"output_if": uint32(20),
		},
	}

	payloads, err := enc.Encode(evt)
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}

	packet := decodeSFlowPacket(t, payloads[0])
	sample := packet.Samples[0].(sflow.FlowSample)
	header := sample.Records[0].Data.(sflow.SampledHeader)
	if len(header.HeaderData) == 0 {
		t.Fatalf("expected pseudo header data")
	}
	if header.Protocol != 11 {
		t.Fatalf("expected sampled header protocol=11, got %d", header.Protocol)
	}
	if header.FrameLength != uint32(len(header.HeaderData)) {
		t.Fatalf("expected frame length %d, got %d", len(header.HeaderData), header.FrameLength)
	}
	if header.HeaderData[0]>>4 != 4 {
		t.Fatalf("expected direct IPv4 pseudo header, got first byte 0x%02x", header.HeaderData[0])
	}
	if evt.Packet == nil || len(evt.Packet.Layers) == 0 || evt.Packet.Layers[0].Kind != "ipv4" {
		t.Fatalf("expected pseudo packet model to be attached")
	}
}

func TestSFlowEncoderBuildsDirectIPEncapsulatedPseudoHeader(t *testing.T) {
	enc := NewSFlowEncoder(config.EncoderConfig{Type: "sflow"})

	evt := &event.Event{
		Fields: map[string]any{
			"agent_ip": "192.0.2.10",
		},
		Packet: directGRETCPPacketModel(),
	}

	payloads, err := enc.Encode(evt)
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}

	packet := decodeSFlowPacket(t, payloads[0])
	sample := packet.Samples[0].(sflow.FlowSample)
	header := sample.Records[0].Data.(sflow.SampledHeader)
	if header.Protocol != 11 {
		t.Fatalf("expected sampled header protocol=11, got %d", header.Protocol)
	}
	if header.HeaderData[0]>>4 != 4 {
		t.Fatalf("expected direct IPv4 pseudo header, got first byte 0x%02x", header.HeaderData[0])
	}
	if header.HeaderData[9] != 47 {
		t.Fatalf("expected outer IPv4 protocol GRE, got %d", header.HeaderData[9])
	}
	if header.HeaderData[22] != 0x08 || header.HeaderData[23] != 0x00 {
		t.Fatalf("expected GRE inner protocol 0x0800, got %02x%02x", header.HeaderData[22], header.HeaderData[23])
	}
	if evt.Packet == nil || len(evt.Packet.Layers) < 4 || evt.Packet.Layers[0].Kind != "ipv4" {
		t.Fatalf("expected direct nested packet model, got %#v", evt.Packet)
	}
}

func TestSFlowEncoderBuildsDirectIPEncapsulatedPseudoHeaderFromReFlowJSON(t *testing.T) {
	proc := processor.NewBuiltin(config.ProcessorConfig{})
	events, err := proc.Process(&event.Event{
		Source: event.SourceMetadata{
			Type: "json",
			JSON: event.JSONMetadata{Flavor: "reflow"},
		},
		Message: []byte(nestedIPLayersJSON),
	})
	if err != nil {
		t.Fatalf("Process returned error: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(events))
	}

	enc := NewSFlowEncoder(config.EncoderConfig{Type: "sflow"})
	payloads, err := enc.Encode(events[0])
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}
	packet := decodeSFlowPacket(t, payloads[0])
	sample := packet.Samples[0].(sflow.FlowSample)
	header := sample.Records[0].Data.(sflow.SampledHeader)
	if header.Protocol != 11 {
		t.Fatalf("expected sampled header protocol=11, got %d", header.Protocol)
	}
	if header.HeaderData[9] != 47 {
		t.Fatalf("expected outer IPv4 protocol GRE, got %d", header.HeaderData[9])
	}
	if header.HeaderData[22] != 0x08 || header.HeaderData[23] != 0x00 {
		t.Fatalf("expected GRE inner protocol 0x0800, got %02x%02x", header.HeaderData[22], header.HeaderData[23])
	}
}

const nestedIPLayersJSON = `{
  "agent_ip": "192.0.2.10",
  "source_id": 1,
  "sampling_rate": 100,
  "input_if": 10,
  "output_if": 20,
  "packet": {
    "layers": [
      {
        "kind": "ipv4",
        "ipv4": {
          "src_addr": "203.0.113.1",
          "dst_addr": "203.0.113.2",
          "protocol": 47,
          "ttl": 64
        }
      },
      {
        "kind": "gre",
        "gre": {
          "protocol": 2048
        }
      },
      {
        "kind": "ipv4",
        "ipv4": {
          "src_addr": "192.0.2.1",
          "dst_addr": "198.51.100.2",
          "protocol": 6,
          "ttl": 64
        }
      },
      {
        "kind": "tcp",
        "tcp": {
          "src_port": 12345,
          "dst_port": 443,
          "flags": 2,
          "window": 65535
        }
      }
    ]
  },
  "bytes": 96,
  "packets": 1,
  "start_time_unix": 1714483200000,
  "end_time_unix": 1714483200100
}`

func TestSFlowEncoderBuildsEncapsulatedPseudoHeader(t *testing.T) {
	enc := NewSFlowEncoder(config.EncoderConfig{Type: "sflow"})

	evt := &event.Event{
		Fields: map[string]any{
			"agent_ip":        "192.0.2.10",
			"src_mac":         "66:77:88:99:aa:bb",
			"dst_mac":         "00:11:22:33:44:55",
			"vlan_id":         uint32(100),
			"mpls_label":      uint32(17),
			"original_length": uint32(86),
		},
		Packet: encapsulatedGRETCPPacketModel(),
	}

	payloads, err := enc.Encode(evt)
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}

	packet := decodeSFlowPacket(t, payloads[0])
	sample := packet.Samples[0].(sflow.FlowSample)
	header := sample.Records[0].Data.(sflow.SampledHeader)
	if len(header.HeaderData) == 0 {
		t.Fatalf("expected encapsulated pseudo header data")
	}
	if header.Protocol != 1 {
		t.Fatalf("expected sampled header protocol=1, got %d", header.Protocol)
	}
	if header.OriginalLength != 86 {
		t.Fatalf("expected original_length=86, got %d", header.OriginalLength)
	}
	if len(header.HeaderData) < 46 {
		t.Fatalf("expected enough header data for ethernet/vlan/mpls/gre, got %d", len(header.HeaderData))
	}
	if header.HeaderData[12] != 0x81 || header.HeaderData[13] != 0x00 {
		t.Fatalf("expected ethernet type 0x8100 for dot1q, got %02x%02x", header.HeaderData[12], header.HeaderData[13])
	}
	if header.HeaderData[16] != 0x88 || header.HeaderData[17] != 0x47 {
		t.Fatalf("expected vlan inner type 0x8847 for mpls, got %02x%02x", header.HeaderData[16], header.HeaderData[17])
	}
	if header.HeaderData[31] != 47 {
		t.Fatalf("expected outer IPv4 protocol GRE, got %d", header.HeaderData[31])
	}
	if header.HeaderData[44] != 0x08 || header.HeaderData[45] != 0x00 {
		t.Fatalf("expected GRE inner protocol 0x0800, got %02x%02x", header.HeaderData[44], header.HeaderData[45])
	}
	if evt.Packet == nil || len(evt.Packet.Layers) < 4 {
		t.Fatalf("expected nested packet model, got %#v", evt.Packet)
	}
}

func TestSFlowEncoderBuildsVXLANPseudoHeaderFromPorts(t *testing.T) {
	enc := NewSFlowEncoder(config.EncoderConfig{Type: "sflow"})

	evt := &event.Event{
		Fields: map[string]any{
			"agent_ip": "192.0.2.10",
		},
		Packet: vxlanTCPPacketModel(),
	}

	payloads, err := enc.Encode(evt)
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}
	packet := decodeSFlowPacket(t, payloads[0])
	sample := packet.Samples[0].(sflow.FlowSample)
	header := sample.Records[0].Data.(sflow.SampledHeader)
	if len(header.HeaderData) == 0 {
		t.Fatalf("expected vxlan pseudo header data")
	}
	if header.Protocol != 11 {
		t.Fatalf("expected sampled header protocol=11, got %d", header.Protocol)
	}
	if evt.Packet == nil || len(evt.Packet.Layers) < 6 {
		t.Fatalf("expected vxlan pseudo packet model, got %#v", evt.Packet)
	}
	if evt.Packet.Layers[1].Kind != "udp" || evt.Packet.Layers[2].Kind != "vxlan" {
		t.Fatalf("expected outer UDP and VXLAN layers, got %#v", evt.Packet.Layers)
	}
}

func directGRETCPPacketModel() *event.PacketModel {
	return &event.PacketModel{
		Layers: []event.LayerSpec{
			ipv4Layer("203.0.113.1", "203.0.113.2", 47),
			{Kind: "gre", GRE: &event.GRELayer{Protocol: 0x0800}},
			ipv4Layer("192.0.2.1", "198.51.100.2", 6),
			tcpLayer(12345, 443),
		},
	}
}

func encapsulatedGRETCPPacketModel() *event.PacketModel {
	return &event.PacketModel{
		Layers: []event.LayerSpec{
			{Kind: "ethernet", Ethernet: &event.EthernetLayer{SrcMAC: "66:77:88:99:aa:bb", DstMAC: "00:11:22:33:44:55"}},
			{Kind: "dot1q", VLAN: &event.VLANLayer{ID: 100, TPID: 0x8100}},
			{Kind: "mpls", MPLS: &event.MPLSLayer{Label: event.MPLSLabel{Label: 17, BOS: true, TTL: 64}}},
			ipv4Layer("203.0.113.1", "203.0.113.2", 47),
			{Kind: "gre", GRE: &event.GRELayer{Protocol: 0x0800}},
			ipv4Layer("192.0.2.1", "198.51.100.2", 6),
			tcpLayer(12345, 443),
		},
	}
}

func vxlanTCPPacketModel() *event.PacketModel {
	return &event.PacketModel{
		Layers: []event.LayerSpec{
			ipv4Layer("203.0.113.1", "203.0.113.2", 17),
			{Kind: "udp", UDP: &event.UDPLayer{SrcPort: 49152, DstPort: 4789}},
			{Kind: "vxlan", VXLAN: &event.VXLANLayer{}},
			{Kind: "ethernet", Ethernet: &event.EthernetLayer{}},
			ipv4Layer("192.0.2.1", "198.51.100.2", 6),
			tcpLayer(12345, 443),
		},
	}
}

func ipv4Layer(src, dst string, proto uint8) event.LayerSpec {
	return event.LayerSpec{
		Kind: "ipv4",
		IPv4: &event.IPv4Layer{
			SrcAddr:  netip.MustParseAddr(src),
			DstAddr:  netip.MustParseAddr(dst),
			Protocol: proto,
			TTL:      64,
		},
	}
}

func tcpLayer(srcPort, dstPort uint16) event.LayerSpec {
	return event.LayerSpec{
		Kind: "tcp",
		TCP: &event.TCPLayer{
			SrcPort: srcPort,
			DstPort: dstPort,
			Flags:   0x02,
			Window:  65535,
		},
	}
}

func TestSFlowEncoderEmitsInterfaceCounterSample(t *testing.T) {
	enc := NewSFlowEncoder(config.EncoderConfig{
		Type: "sflow",
	})

	payloads, err := enc.Encode(&event.Event{
		Fields: map[string]any{
			"record_kind":         "interface_counter",
			"agent_ip":            "192.0.2.1",
			"sub_agent_id":        uint32(7),
			"source_id":           uint32(8),
			"if_index":            uint32(9),
			"if_type":             uint32(6),
			"if_speed":            uint64(1000),
			"if_direction":        uint32(1),
			"if_status":           uint32(3),
			"if_in_octets":        uint64(100),
			"if_out_octets":       uint64(200),
			"if_in_errors":        uint32(2),
			"if_out_errors":       uint32(4),
			"if_promiscuous_mode": uint32(1),
		},
		SFlow: &event.SFlowMetadata{
			AgentIP:    "192.0.2.1",
			SubAgentID: 7,
			SourceID:   8,
		},
	})
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected 1 payload, got %d", len(payloads))
	}

	packet := decodeSFlowPacket(t, payloads[0])
	sample, ok := packet.Samples[0].(sflow.CounterSample)
	if !ok {
		t.Fatalf("expected counter sample, got %T", packet.Samples[0])
	}
	if sample.Header.SourceIdValue != 8 {
		t.Fatalf("expected source id 8, got %d", sample.Header.SourceIdValue)
	}
	if sample.CounterRecordsCount != 1 {
		t.Fatalf("expected 1 counter record, got %d", sample.CounterRecordsCount)
	}
	record, ok := sample.Records[0].Data.(sflow.IfCounters)
	if !ok {
		t.Fatalf("expected IfCounters record, got %T", sample.Records[0].Data)
	}
	if record.IfIndex != 9 {
		t.Fatalf("expected if_index 9, got %d", record.IfIndex)
	}
	if record.IfOutOctets != 200 {
		t.Fatalf("expected if_out_octets 200, got %d", record.IfOutOctets)
	}
}

func TestSFlowEncoderUsesConfiguredExpandedCounterFormat(t *testing.T) {
	enc := NewSFlowEncoder(config.EncoderConfig{
		Type: "sflow",
		SFlow: config.SFlowConfig{
			CounterFormat: "expanded",
		},
	})

	payloads, err := enc.Encode(&event.Event{
		Fields: map[string]any{
			"record_kind":    "interface_counter",
			"agent_ip":       "192.0.2.1",
			"source_id":      uint32(8),
			"source_id_type": uint32(2),
			"if_index":       uint32(9),
		},
	})
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}

	packet := decodeSFlowPacket(t, payloads[0])
	sample := packet.Samples[0].(sflow.CounterSample)
	if sample.Header.Format != sflow.SAMPLE_FORMAT_EXPANDED_COUNTER {
		t.Fatalf("expected expanded counter sample format, got %d", sample.Header.Format)
	}
	if sample.Header.SourceIdType != 2 {
		t.Fatalf("expected source_id_type 2, got %d", sample.Header.SourceIdType)
	}
}

func TestSFlowCounterEventOverridesConfiguredFormat(t *testing.T) {
	enc := NewSFlowEncoder(config.EncoderConfig{
		Type: "sflow",
		SFlow: config.SFlowConfig{
			CounterFormat: "standard",
		},
	})

	payloads, err := enc.Encode(&event.Event{
		Fields: map[string]any{
			"record_kind":    "interface_counter",
			"counter_format": "expanded",
			"agent_ip":       "192.0.2.1",
			"source_id":      uint32(8),
			"source_id_type": uint32(3),
			"if_index":       uint32(9),
		},
	})
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}

	packet := decodeSFlowPacket(t, payloads[0])
	sample := packet.Samples[0].(sflow.CounterSample)
	if sample.Header.Format != sflow.SAMPLE_FORMAT_EXPANDED_COUNTER {
		t.Fatalf("expected event override to force expanded format, got %d", sample.Header.Format)
	}
	if sample.Header.SourceIdType != 3 {
		t.Fatalf("expected source_id_type 3, got %d", sample.Header.SourceIdType)
	}
}

func TestSFlowEncoderEmitsEthernetCounterSample(t *testing.T) {
	enc := NewSFlowEncoder(config.EncoderConfig{
		Type: "sflow",
	})

	payloads, err := enc.Encode(&event.Event{
		Fields: map[string]any{
			"record_kind":                            "ethernet_counter",
			"agent_ip":                               "192.0.2.1",
			"source_id":                              uint32(8),
			"dot3_stats_fcs_errors":                  uint32(2),
			"dot3_stats_frame_too_longs":             uint32(11),
			"dot3_stats_internal_mac_receive_errors": uint32(12),
			"dot3_stats_symbol_errors":               uint32(13),
		},
	})
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}

	packet := decodeSFlowPacket(t, payloads[0])
	sample, ok := packet.Samples[0].(sflow.CounterSample)
	if !ok {
		t.Fatalf("expected counter sample, got %T", packet.Samples[0])
	}
	record, ok := sample.Records[0].Data.(sflow.EthernetCounters)
	if !ok {
		t.Fatalf("expected EthernetCounters record, got %T", sample.Records[0].Data)
	}
	if record.Dot3StatsFCSErrors != 2 {
		t.Fatalf("expected FCS errors 2, got %d", record.Dot3StatsFCSErrors)
	}
	if record.Dot3StatsSymbolErrors != 13 {
		t.Fatalf("expected symbol errors 13, got %d", record.Dot3StatsSymbolErrors)
	}
}

func TestSFlowEncoderBatchesInterfaceCounterSamples(t *testing.T) {
	enc := NewSFlowEncoder(config.EncoderConfig{
		Type: "sflow",
		Batch: config.BatchConfig{
			Enabled:    testBoolPtr(true),
			MaxRecords: 4,
		},
	})

	for i := 0; i < 5; i++ {
		payloads, err := enc.Encode(&event.Event{
			Fields: map[string]any{
				"record_kind":   "interface_counter",
				"agent_ip":      "192.168.0.172",
				"source_id":     uint32(0),
				"if_index":      uint32(15 + i),
				"if_type":       uint32(6),
				"if_status":     uint32(3),
				"if_in_octets":  uint64(100 + i),
				"if_out_octets": uint64(200 + i),
			},
		})
		if err != nil {
			t.Fatalf("Encode(%d) returned error: %v", i, err)
		}
		if i < 3 && len(payloads) != 0 {
			t.Fatalf("expected event %d to stay buffered, got %d payloads", i, len(payloads))
		}
		if i == 3 {
			if len(payloads) != 1 {
				t.Fatalf("expected fourth event to flush one payload, got %d", len(payloads))
			}
			packet := decodeSFlowPacket(t, payloads[0])
			if len(packet.Samples) != 4 {
				t.Fatalf("expected four counter samples, got %d", len(packet.Samples))
			}
			for j, sample := range packet.Samples {
				counter, ok := sample.(sflow.CounterSample)
				if !ok {
					t.Fatalf("sample %d expected CounterSample, got %T", j, sample)
				}
				if len(counter.Records) != 1 {
					t.Fatalf("sample %d expected one record, got %d", j, len(counter.Records))
				}
				if _, ok := counter.Records[0].Data.(sflow.IfCounters); !ok {
					t.Fatalf("sample %d expected IfCounters, got %T", j, counter.Records[0].Data)
				}
			}
		}
	}
}

func TestIPFIXEncoderEmitsTemplateAndDataRecord(t *testing.T) {
	cfg := testTFlowEncoderConfig("ipfix")
	cfg.TemplatedFlow.ObservationDomainID = 42
	enc := NewIPFIXEncoder(cfg)
	evt := testTemplatedFlowEvent()
	evt.Fields["observation_domain_id"] = uint32(42)

	payloads, err := enc.Encode(evt)
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected 1 payload, got %d", len(payloads))
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	var decoded netflow.IPFIXPacket
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), store, netflow.FlowContext{RouterKey: "test-router"}, nil, &decoded); err != nil {
		t.Fatalf("decode ipfix payload: %v", err)
	}

	if decoded.ObservationDomainId != 42 {
		t.Fatalf("expected observation domain 42, got %d", decoded.ObservationDomainId)
	}
	if decoded.SequenceNumber != 0 {
		t.Fatalf("expected sequence 0, got %d", decoded.SequenceNumber)
	}
	if len(decoded.FlowSets) != 2 {
		t.Fatalf("expected 2 flow sets, got %d", len(decoded.FlowSets))
	}

	dataSet, ok := decoded.FlowSets[1].(netflow.DataFlowSet)
	if !ok {
		t.Fatalf("expected second flow set to be DataFlowSet, got %T", decoded.FlowSets[1])
	}
	if got := dataSet.Records[0].Values[0].Value.([]byte); !bytes.Equal(got, []byte{192, 0, 2, 10}) {
		t.Fatalf("expected src_addr bytes 192.0.2.10, got %v", got)
	}
}

func TestTemplatedFlowEncoderExportsFlowDirection(t *testing.T) {
	tests := []struct {
		name      string
		typ       string
		fieldType uint16
	}{
		{name: "ipfix", typ: "ipfix", fieldType: netflow.IPFIX_FIELD_flowDirection},
		{name: "netflowv9", typ: "netflowv9", fieldType: netflow.NFV9_FIELD_DIRECTION},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testTFlowEncoderConfig(tt.typ)
			cfg.TemplatedFlow.Data.Select = []string{"flow_direction"}
			cfg.TemplatedFlow.Data.Catalog["flow_direction"] = config.IPFIXFieldDefinition{
				ID:     netflow.IPFIX_FIELD_flowDirection,
				Length: 1,
				Type:   "unsigned8",
			}
			evt := testTemplatedFlowEvent()
			evt.Fields["flow_direction"] = uint32(1)

			var payloads [][]byte
			var err error
			store := templates.NewTemplateFlowStore()
			store.Start()
			switch tt.typ {
			case "ipfix":
				payloads, err = NewIPFIXEncoder(cfg).Encode(evt)
				if err != nil {
					t.Fatalf("Encode returned error: %v", err)
				}
				var decoded netflow.IPFIXPacket
				if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), store, netflow.FlowContext{RouterKey: "test-router"}, nil, &decoded); err != nil {
					t.Fatalf("decode ipfix payload: %v", err)
				}
				assertFlowDirectionTemplateAndValue(t, decoded.FlowSets, tt.fieldType)
			case "netflowv9":
				payloads, err = NewNFv9Encoder(cfg).Encode(evt)
				if err != nil {
					t.Fatalf("Encode returned error: %v", err)
				}
				var decoded netflow.NFv9Packet
				if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), store, netflow.FlowContext{RouterKey: "test-router"}, &decoded, nil); err != nil {
					t.Fatalf("decode netflow v9 payload: %v", err)
				}
				assertFlowDirectionTemplateAndValue(t, decoded.FlowSets, tt.fieldType)
			}
		})
	}
}

func TestIPFIXEncoderBatchesCompatibleDataRecords(t *testing.T) {
	cfg := testTFlowEncoderConfig("ipfix")
	cfg.Batch = config.BatchConfig{
		Enabled:    testBoolPtr(true),
		MaxRecords: 2,
	}
	enc := NewIPFIXEncoder(cfg)

	firstPayloads, err := enc.Encode(testTemplatedFlowEvent())
	if err != nil {
		t.Fatalf("Encode(first) returned error: %v", err)
	}
	if len(firstPayloads) != 0 {
		t.Fatalf("expected first IPFIX record to stay buffered, got %d payloads", len(firstPayloads))
	}
	second := testTemplatedFlowEvent()
	second.Fields["bytes"] = int64(654)
	secondPayloads, err := enc.Encode(second)
	if err != nil {
		t.Fatalf("Encode(second) returned error: %v", err)
	}
	if len(secondPayloads) != 1 {
		t.Fatalf("expected batched IPFIX payload, got %d", len(secondPayloads))
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	var decoded netflow.IPFIXPacket
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(secondPayloads[0]), store, netflow.FlowContext{RouterKey: "test-router"}, nil, &decoded); err != nil {
		t.Fatalf("decode ipfix payload: %v", err)
	}
	if decoded.SequenceNumber != 0 {
		t.Fatalf("expected first batched packet sequence 0, got %d", decoded.SequenceNumber)
	}
	if len(decoded.FlowSets) != 2 {
		t.Fatalf("expected template and data flow sets, got %d", len(decoded.FlowSets))
	}
	dataSet, ok := decoded.FlowSets[1].(netflow.DataFlowSet)
	if !ok {
		t.Fatalf("expected second flow set to be DataFlowSet, got %T", decoded.FlowSets[1])
	}
	if len(dataSet.Records) != 2 {
		t.Fatalf("expected two IPFIX data records, got %d", len(dataSet.Records))
	}

	thirdPayloads, err := enc.Encode(testTemplatedFlowEvent())
	if err != nil {
		t.Fatalf("Encode(third) returned error: %v", err)
	}
	if len(thirdPayloads) != 0 {
		t.Fatalf("expected third IPFIX record to stay buffered, got %d payloads", len(thirdPayloads))
	}
	flushed, err := enc.Flush()
	if err != nil {
		t.Fatalf("Flush returned error: %v", err)
	}
	if len(flushed) != 1 {
		t.Fatalf("expected one flushed IPFIX payload, got %d", len(flushed))
	}
	var flushedDecoded netflow.IPFIXPacket
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(flushed[0]), store, netflow.FlowContext{RouterKey: "test-router"}, nil, &flushedDecoded); err != nil {
		t.Fatalf("decode flushed ipfix payload: %v", err)
	}
	if flushedDecoded.SequenceNumber != 2 {
		t.Fatalf("expected flushed packet sequence 2, got %d", flushedDecoded.SequenceNumber)
	}
}

func TestIPFIXEncoderBatchMaxBytesUsesRenderedDataFields(t *testing.T) {
	cfg := testTFlowEncoderConfig("ipfix")
	cfg.TemplatedFlow.Data.Select = []string{"src_port", "dst_port", "proto", "bytes", "packets"}
	cfg.Batch = config.BatchConfig{
		Enabled:    testBoolPtr(true),
		MaxRecords: 32,
		MaxBytes:   100,
	}
	enc := NewIPFIXEncoder(cfg)

	for i := 0; i < 3; i++ {
		evt := testTemplatedFlowEvent()
		evt.Fields["bytes"] = int64(i)
		for j := 0; j < 128; j++ {
			evt.Fields[fmt.Sprintf("unused_%03d", j)] = "this field is not encoded into ipfix"
		}
		payloads, err := enc.Encode(evt)
		if err != nil {
			t.Fatalf("Encode(%d) returned error: %v", i, err)
		}
		if len(payloads) != 0 {
			t.Fatalf("expected event %d to stay buffered, got %d payloads", i, len(payloads))
		}
	}
	if enc.estimatedBytes != 63 {
		t.Fatalf("expected rendered field estimate 63, got %d", enc.estimatedBytes)
	}

	payloads, err := enc.Flush()
	if err != nil {
		t.Fatalf("Flush returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected one flushed IPFIX packet, got %d", len(payloads))
	}
	store := templates.NewTemplateFlowStore()
	store.Start()
	var decoded netflow.IPFIXPacket
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), store, netflow.FlowContext{RouterKey: "test-router"}, nil, &decoded); err != nil {
		t.Fatalf("decode ipfix payload: %v", err)
	}
	dataSet, ok := decoded.FlowSets[1].(netflow.DataFlowSet)
	if !ok {
		t.Fatalf("expected second flow set to be DataFlowSet, got %T", decoded.FlowSets[1])
	}
	if len(dataSet.Records) != 3 {
		t.Fatalf("expected three IPFIX data records, got %d", len(dataSet.Records))
	}
}

func TestIPFIXEncoderCapacityFlushKeepsSmallTailBuffered(t *testing.T) {
	cfg := testTFlowEncoderConfig("ipfix")
	cfg.TemplatedFlow.Data.Select = []string{"src_port", "dst_port", "proto", "bytes", "packets"}
	cfg.MaxDatagramBytes = 150
	cfg.Batch = config.BatchConfig{
		Enabled:    testBoolPtr(true),
		MaxRecords: 4,
		MaxBytes:   70,
	}
	enc := NewIPFIXEncoder(cfg)

	var payloads [][]byte
	for i := 0; i < 5; i++ {
		evt := testTemplatedFlowEvent()
		evt.Fields["bytes"] = int64(i)
		got, err := enc.Encode(evt)
		if err != nil {
			t.Fatalf("Encode(%d) returned error: %v", i, err)
		}
		payloads = append(payloads, got...)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected capacity flush to emit one packet and keep the tail buffered, got %d payloads", len(payloads))
	}
	if len(enc.events) == 0 {
		t.Fatalf("expected small tail to remain buffered")
	}

	flushed, err := enc.Flush()
	if err != nil {
		t.Fatalf("Flush returned error: %v", err)
	}
	if len(flushed) != 1 {
		t.Fatalf("expected timer/shutdown flush to emit buffered tail, got %d payloads", len(flushed))
	}
}

func TestIPFIXEncoderPayloadBatchFlowSetLengthsAreConsistent(t *testing.T) {
	cfg := testTFlowEncoderConfig("ipfix")
	cfg.TemplatedFlow.Data.Catalog["frame_length"] = config.IPFIXFieldDefinition{ID: 312, Length: 2, Type: "unsigned16"}
	cfg.TemplatedFlow.Data.Catalog["header_data"] = config.IPFIXFieldDefinition{ID: 315, Length: 0xffff, Type: "bytes"}
	cfg.Batch = config.BatchConfig{
		Enabled:    testBoolPtr(true),
		MaxRecords: 2,
		MaxBytes:   1200,
	}
	enc := NewIPFIXEncoder(cfg)

	if _, err := enc.Encode(&event.Event{
		Kind: "control",
		Control: &event.ControlMetadata{
			Type:   "schema",
			Stream: "flow_data",
		},
		Payload: event.AggregationSchema{
			Stream: "flow_data",
			Fields: []event.SchemaField{
				{Role: "key", Name: "src_addr", Value: "ip4"},
				{Role: "key", Name: "dst_addr", Value: "ip4"},
				{Role: "current", Name: "frame_length"},
				{Role: "current", Name: "header_data"},
			},
			BaseTemplateID: 256,
		},
	}); err != nil {
		t.Fatalf("schema Encode returned error: %v", err)
	}

	first := testTemplatedFlowEvent()
	firstHeader := append(bytes.Repeat([]byte{0xff}, 6), bytes.Repeat([]byte{0xab}, 90)...)
	first.Fields["frame_length"] = uint32(0xffff)
	first.Fields["header_data"] = firstHeader
	if payloads, err := enc.Encode(first); err != nil {
		t.Fatalf("Encode(first) returned error: %v", err)
	} else if len(payloads) != 0 {
		t.Fatalf("expected first payload record to stay buffered, got %d payloads", len(payloads))
	}

	second := testTemplatedFlowEvent()
	second.Fields["src_addr"] = "2001:db8::10"
	second.Fields["dst_addr"] = "2001:db8::20"
	second.Fields["frame_length"] = uint32(300)
	second.Fields["header_data"] = bytes.Repeat([]byte{0xcd}, 300)
	payloads, err := enc.Encode(second)
	if err != nil {
		t.Fatalf("Encode(second) returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected one batched payload, got %d", len(payloads))
	}

	firstHeaderOffset := 16 + 4 + 4 + 4 + 2
	if payloads[0][firstHeaderOffset] != byte(len(firstHeader)) {
		t.Fatalf("expected first header_data short length prefix %d at offset %d, got %#x", len(firstHeader), firstHeaderOffset, payloads[0][firstHeaderOffset])
	}
	if got := payloads[0][firstHeaderOffset+1 : firstHeaderOffset+7]; !bytes.Equal(got, bytes.Repeat([]byte{0xff}, 6)) {
		t.Fatalf("expected broadcast header_data after length prefix, got %x", got)
	}
	packetLength := int(binary.BigEndian.Uint16(payloads[0][2:4]))
	if packetLength != len(payloads[0]) {
		t.Fatalf("expected IPFIX packet length %d to equal payload bytes %d", packetLength, len(payloads[0]))
	}
	offset := 16
	for flowSet := 0; offset < len(payloads[0]); flowSet++ {
		if offset+4 > len(payloads[0]) {
			t.Fatalf("flowset %d header at offset %d exceeds payload length %d", flowSet, offset, len(payloads[0]))
		}
		length := int(binary.BigEndian.Uint16(payloads[0][offset+2 : offset+4]))
		if length < 4 {
			t.Fatalf("flowset %d at offset %d has invalid length %d", flowSet, offset, length)
		}
		if offset+length > len(payloads[0]) {
			t.Fatalf("flowset %d at offset %d length %d exceeds payload length %d", flowSet, offset, length, len(payloads[0]))
		}
		offset += length
	}
	if offset != len(payloads[0]) {
		t.Fatalf("expected flowset lengths to end at %d, got %d", len(payloads[0]), offset)
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	ctx := netflow.FlowContext{RouterKey: "test-router"}
	templatePayloads, err := enc.encodeSchemaTemplates(enc.dataSchemas["flow_data"])
	if err != nil {
		t.Fatalf("encodeSchemaTemplates returned error: %v", err)
	}
	for _, payload := range templatePayloads {
		var templatePacket netflow.IPFIXPacket
		if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payload), store, ctx, nil, &templatePacket); err != nil {
			t.Fatalf("decode schema template payload: %v", err)
		}
	}
	var decoded netflow.IPFIXPacket
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), store, ctx, nil, &decoded); err != nil {
		t.Fatalf("decode batched payload: %v", err)
	}
	if len(decoded.FlowSets) != 1 {
		t.Fatalf("expected one data set, got %d", len(decoded.FlowSets))
	}
	firstSet := decoded.FlowSets[0].(netflow.DataFlowSet)
	if len(firstSet.Records) != 2 {
		t.Fatalf("expected two records in one data set, got %d", len(firstSet.Records))
	}
	values := firstSet.Records[0].Values
	if got := values[len(values)-1].Value.([]byte); !bytes.Equal(got, firstHeader) {
		t.Fatalf("expected decoded broadcast header_data length %d, got %d", len(firstHeader), len(got))
	}
}

func TestIPFIXEncoderFallbackUsesConfiguredSelectWidth(t *testing.T) {
	enc := NewIPFIXEncoder(testTFlowEncoderConfig("ipfix"))
	evt := testTemplatedFlowEvent()
	delete(evt.Fields, "bytes")
	delete(evt.Fields, "packets")

	payloads, err := enc.Encode(evt)
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected one IPFIX payload, got %d", len(payloads))
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	var decoded netflow.IPFIXPacket
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), store, netflow.FlowContext{RouterKey: "test-router"}, nil, &decoded); err != nil {
		t.Fatalf("decode ipfix payload: %v", err)
	}
	if len(decoded.FlowSets) != 2 {
		t.Fatalf("expected template and data flow sets, got %d", len(decoded.FlowSets))
	}
	templateSet, ok := decoded.FlowSets[0].(netflow.TemplateFlowSet)
	if !ok {
		t.Fatalf("expected first flow set to be TemplateFlowSet, got %T", decoded.FlowSets[0])
	}
	if templateSet.Records[0].FieldCount != 9 {
		t.Fatalf("expected configured 9-field dual-stack template, got %d", templateSet.Records[0].FieldCount)
	}
	dataSet, ok := decoded.FlowSets[1].(netflow.DataFlowSet)
	if !ok {
		t.Fatalf("expected second flow set to be DataFlowSet, got %T", decoded.FlowSets[1])
	}
	values := dataSet.Records[0].Values
	if len(values) != 9 {
		t.Fatalf("expected configured 9-value dual-stack data record, got %d", len(values))
	}
	if got := values[7].Value.([]byte); !bytes.Equal(got, make([]byte, 8)) {
		t.Fatalf("expected missing bytes field to default to zero, got %v", got)
	}
	if got := values[8].Value.([]byte); !bytes.Equal(got, make([]byte, 8)) {
		t.Fatalf("expected missing packets field to default to zero, got %v", got)
	}
}

func TestIPFIXEncoderFallbackUsesConfiguredFieldMatch(t *testing.T) {
	cfg := testTFlowEncoderConfig("ipfix")
	cfg.TemplatedFlow.Data.Select = []string{"source_id"}
	cfg.TemplatedFlow.Data.Matches = []config.TemplatedFlowFieldMatch{
		{Field: "source_id", From: "tid"},
	}
	cfg.TemplatedFlow.Data.Catalog["source_id"] = config.IPFIXFieldDefinition{
		ID:     netflow.IPFIX_FIELD_observationPointId,
		Length: 8,
		Type:   "unsigned64",
	}
	enc := NewIPFIXEncoder(cfg)
	evt := testTemplatedFlowEvent()
	delete(evt.Fields, "source_id")
	evt.Fields["tid"] = uint32(99)

	payloads, err := enc.Encode(evt)
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected one IPFIX payload, got %d", len(payloads))
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	var decoded netflow.IPFIXPacket
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), store, netflow.FlowContext{RouterKey: "test-router"}, nil, &decoded); err != nil {
		t.Fatalf("decode ipfix payload: %v", err)
	}
	dataSet, ok := decoded.FlowSets[1].(netflow.DataFlowSet)
	if !ok {
		t.Fatalf("expected second flow set to be DataFlowSet, got %T", decoded.FlowSets[1])
	}
	values := dataSet.Records[0].Values
	if len(values) != 1 {
		t.Fatalf("expected one matched value, got %#v", values)
	}
	if got := values[0].Value.([]byte); !bytes.Equal(got, encodeU64(99)) {
		t.Fatalf("expected source_id value remapped from tid=99, got %v", got)
	}
}

func TestIPFIXEncoderSchemaUsesConfiguredFieldMatch(t *testing.T) {
	cfg := testTFlowEncoderConfig("ipfix")
	cfg.TemplatedFlow.Data.Matches = []config.TemplatedFlowFieldMatch{
		{Field: "source_id", From: "tid"},
	}
	cfg.TemplatedFlow.Data.Catalog["source_id"] = config.IPFIXFieldDefinition{
		ID:     netflow.IPFIX_FIELD_observationPointId,
		Length: 8,
		Type:   "unsigned64",
	}
	enc := NewIPFIXEncoder(cfg)

	templatePayloads, err := enc.Encode(&event.Event{
		Kind:   "control",
		Stream: "flow_data",
		Control: &event.ControlMetadata{
			Type:   "schema",
			Stream: "flow_data",
		},
		Payload: event.AggregationSchema{
			Stream:         "flow_data",
			BaseTemplateID: 256,
			Fields: []event.SchemaField{
				{Role: "current", Name: "source_id"},
			},
		},
	})
	if err != nil {
		t.Fatalf("schema Encode returned error: %v", err)
	}

	evt := testTemplatedFlowEvent()
	evt.Stream = "flow_data"
	delete(evt.Fields, "source_id")
	evt.Fields["tid"] = uint32(99)
	payloads, err := enc.Encode(evt)
	if err != nil {
		t.Fatalf("data Encode returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected one IPFIX payload, got %d", len(payloads))
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	ctx := netflow.FlowContext{RouterKey: "test-router"}
	for _, payload := range templatePayloads {
		var templateDecoded netflow.IPFIXPacket
		if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payload), store, ctx, nil, &templateDecoded); err != nil {
			t.Fatalf("decode schema payload: %v", err)
		}
	}
	var decoded netflow.IPFIXPacket
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), store, ctx, nil, &decoded); err != nil {
		t.Fatalf("decode data payload: %v", err)
	}
	dataSet, ok := decoded.FlowSets[0].(netflow.DataFlowSet)
	if !ok {
		t.Fatalf("expected data flow set, got %T", decoded.FlowSets[0])
	}
	values := dataSet.Records[0].Values
	if len(values) != 1 {
		t.Fatalf("expected one matched value, got %#v", values)
	}
	if got := values[0].Value.([]byte); !bytes.Equal(got, encodeU64(99)) {
		t.Fatalf("expected source_id value remapped from tid=99, got %v", got)
	}
}

func TestIPFIXEncoderBatchesMultipleDataSetsInOnePacket(t *testing.T) {
	cfg := testTFlowEncoderConfig("ipfix")
	cfg.Batch = config.BatchConfig{
		Enabled:    testBoolPtr(true),
		MaxRecords: 2,
	}
	enc := NewIPFIXEncoder(cfg)

	firstPayloads, err := enc.Encode(testTemplatedFlowEvent())
	if err != nil {
		t.Fatalf("Encode(first) returned error: %v", err)
	}
	if len(firstPayloads) != 0 {
		t.Fatalf("expected first IPFIX record to stay buffered, got %d payloads", len(firstPayloads))
	}

	second := testTemplatedFlowEvent()
	second.Fields["template_id"] = uint32(257)
	secondPayloads, err := enc.Encode(second)
	if err != nil {
		t.Fatalf("Encode(second) returned error: %v", err)
	}
	if len(secondPayloads) != 1 {
		t.Fatalf("expected one batched IPFIX payload, got %d", len(secondPayloads))
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	var decoded netflow.IPFIXPacket
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(secondPayloads[0]), store, netflow.FlowContext{RouterKey: "test-router"}, nil, &decoded); err != nil {
		t.Fatalf("decode ipfix payload: %v", err)
	}
	if decoded.SequenceNumber != 0 {
		t.Fatalf("expected first batched packet sequence 0, got %d", decoded.SequenceNumber)
	}
	if len(decoded.FlowSets) != 3 {
		t.Fatalf("expected template set and two data sets, got %d", len(decoded.FlowSets))
	}
	templateSet, ok := decoded.FlowSets[0].(netflow.TemplateFlowSet)
	if !ok {
		t.Fatalf("expected first flow set to be TemplateFlowSet, got %T", decoded.FlowSets[0])
	}
	if len(templateSet.Records) != 2 {
		t.Fatalf("expected two template records, got %d", len(templateSet.Records))
	}
	firstSet, ok := decoded.FlowSets[1].(netflow.DataFlowSet)
	if !ok {
		t.Fatalf("expected second flow set to be DataFlowSet, got %T", decoded.FlowSets[1])
	}
	secondSet, ok := decoded.FlowSets[2].(netflow.DataFlowSet)
	if !ok {
		t.Fatalf("expected third flow set to be DataFlowSet, got %T", decoded.FlowSets[2])
	}
	if firstSet.Id != 256 || secondSet.Id != 257 {
		t.Fatalf("expected data set ids 256 and 257, got %d and %d", firstSet.Id, secondSet.Id)
	}
	if len(firstSet.Records) != 1 || len(secondSet.Records) != 1 {
		t.Fatalf("expected one record per data set, got %d and %d", len(firstSet.Records), len(secondSet.Records))
	}

	if payloads, err := enc.Encode(testTemplatedFlowEvent()); err != nil {
		t.Fatalf("Encode(third) returned error: %v", err)
	} else if len(payloads) != 0 {
		t.Fatalf("expected third IPFIX record to stay buffered, got %d payloads", len(payloads))
	}
	flushed, err := enc.Flush()
	if err != nil {
		t.Fatalf("Flush returned error: %v", err)
	}
	if len(flushed) != 1 {
		t.Fatalf("expected one flushed IPFIX payload, got %d", len(flushed))
	}
	var flushedDecoded netflow.IPFIXPacket
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(flushed[0]), store, netflow.FlowContext{RouterKey: "test-router"}, nil, &flushedDecoded); err != nil {
		t.Fatalf("decode flushed ipfix payload: %v", err)
	}
	if flushedDecoded.SequenceNumber != 2 {
		t.Fatalf("expected flushed packet sequence 2 after two data records, got %d", flushedDecoded.SequenceNumber)
	}
}

func TestIPFIXEncoderBatchesSchemaDataSetsInOnePacket(t *testing.T) {
	cfg := testTFlowEncoderConfig("ipfix")
	cfg.Batch = config.BatchConfig{
		Enabled:    testBoolPtr(true),
		MaxRecords: 2,
	}
	enc := NewIPFIXEncoder(cfg)

	templatePayloads, err := enc.Encode(&event.Event{
		Kind: "control",
		Control: &event.ControlMetadata{
			Type:   "schema",
			Stream: "flow_data",
		},
		Payload: event.AggregationSchema{
			Stream:         "flow_data",
			FieldNames:     []string{"src_addr", "dst_addr", "src_port", "dst_port", "proto", "bytes", "packets"},
			BaseTemplateID: 256,
		},
	})
	if err != nil {
		t.Fatalf("schema Encode returned error: %v", err)
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	ctx := netflow.FlowContext{RouterKey: "test-router"}
	for _, payload := range templatePayloads {
		var templatePacket netflow.IPFIXPacket
		if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payload), store, ctx, nil, &templatePacket); err != nil {
			t.Fatalf("decode schema template payload: %v", err)
		}
	}

	if payloads, err := enc.Encode(testTemplatedFlowEvent()); err != nil {
		t.Fatalf("Encode(first) returned error: %v", err)
	} else if len(payloads) != 0 {
		t.Fatalf("expected first schema record to stay buffered, got %d payloads", len(payloads))
	}

	second := testTemplatedFlowEvent()
	second.Fields["src_addr"] = "2001:db8::10"
	second.Fields["dst_addr"] = "2001:db8::20"
	payloads, err := enc.Encode(second)
	if err != nil {
		t.Fatalf("Encode(second) returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected one schema batched IPFIX payload, got %d", len(payloads))
	}

	var decoded netflow.IPFIXPacket
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), store, ctx, nil, &decoded); err != nil {
		t.Fatalf("decode schema data payload: %v", err)
	}
	if len(decoded.FlowSets) != 1 {
		t.Fatalf("expected one dual-stack schema data set, got %d", len(decoded.FlowSets))
	}
	dataSet, ok := decoded.FlowSets[0].(netflow.DataFlowSet)
	if !ok {
		t.Fatalf("expected first flow set to be DataFlowSet, got %T", decoded.FlowSets[0])
	}
	if dataSet.Id != 256 || len(dataSet.Records) != 2 {
		t.Fatalf("expected schema data set 256 with two records, got id=%d records=%d", dataSet.Id, len(dataSet.Records))
	}
}

func TestIPFIXEncoderBatchesFallbackAddressFamiliesWithOneDualStackTemplate(t *testing.T) {
	cfg := testTFlowEncoderConfig("ipfix")
	cfg.Batch = config.BatchConfig{
		Enabled:    testBoolPtr(true),
		MaxRecords: 2,
	}
	enc := NewIPFIXEncoder(cfg)

	if payloads, err := enc.Encode(testTemplatedFlowEvent()); err != nil {
		t.Fatalf("Encode(first) returned error: %v", err)
	} else if len(payloads) != 0 {
		t.Fatalf("expected first IPFIX record to stay buffered, got %d payloads", len(payloads))
	}

	second := testTemplatedFlowEvent()
	second.Fields["src_addr"] = "2001:db8::10"
	second.Fields["dst_addr"] = "2001:db8::20"
	payloads, err := enc.Encode(second)
	if err != nil {
		t.Fatalf("Encode(second) returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected one mixed IPv4/IPv6 payload, got %d", len(payloads))
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	ctx := netflow.FlowContext{RouterKey: "test-router"}
	var decoded netflow.IPFIXPacket
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), store, ctx, nil, &decoded); err != nil {
		t.Fatalf("decode ipfix payload: %v", err)
	}
	if len(decoded.FlowSets) != 2 {
		t.Fatalf("expected template set plus one dual-stack data set, got %d", len(decoded.FlowSets))
	}
	templateSet, ok := decoded.FlowSets[0].(netflow.TemplateFlowSet)
	if !ok {
		t.Fatalf("expected first flow set to be TemplateFlowSet, got %T", decoded.FlowSets[0])
	}
	if len(templateSet.Records) != 1 {
		t.Fatalf("expected one dual-stack address-family template, got %d", len(templateSet.Records))
	}
	if templateSet.Records[0].Fields[0].Type != netflow.IPFIX_FIELD_sourceIPv4Address {
		t.Fatalf("expected first template field sourceIPv4Address, got %d", templateSet.Records[0].Fields[0].Type)
	}
	if templateSet.Records[0].Fields[1].Type != netflow.IPFIX_FIELD_sourceIPv6Address {
		t.Fatalf("expected second template field sourceIPv6Address, got %d", templateSet.Records[0].Fields[1].Type)
	}
	dataSet, ok := decoded.FlowSets[1].(netflow.DataFlowSet)
	if !ok {
		t.Fatalf("expected second flow set to be DataFlowSet, got %T", decoded.FlowSets[1])
	}
	if dataSet.Id != 256 || len(dataSet.Records) != 2 {
		t.Fatalf("expected dual-stack data set 256 with two records, got id=%d records=%d", dataSet.Id, len(dataSet.Records))
	}
}

func TestTemplatedEncoderContinuesBatchAfterInvalidEvent(t *testing.T) {
	for _, protocol := range []string{"ipfix", "netflowv9"} {
		t.Run(protocol, func(t *testing.T) {
			cfg := testTFlowEncoderConfig(protocol)
			cfg.Batch = config.BatchConfig{Enabled: testBoolPtr(true), MaxRecords: 2}
			enc, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if payloads, err := enc.Encode(testTemplatedFlowEvent()); err != nil || len(payloads) != 0 {
				t.Fatalf("buffer first flow: payloads=%d err=%v", len(payloads), err)
			}
			if _, err := enc.Encode(&event.Event{Fields: map[string]any{"unmapped_field": 1}}); err == nil {
				t.Fatal("expected invalid event to return an error")
			}
			second := testTemplatedFlowEvent()
			second.Fields["src_port"] = uint16(5678)
			payloads, err := enc.Encode(second)
			if err != nil || len(payloads) != 1 {
				t.Fatalf("complete batch: payloads=%d err=%v", len(payloads), err)
			}

			store := templates.NewTemplateFlowStore()
			store.Start()
			defer store.Close()
			var ipfix netflow.IPFIXPacket
			var v9 netflow.NFv9Packet
			if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), store, netflow.FlowContext{RouterKey: "test-router"}, &v9, &ipfix); err != nil {
				t.Fatalf("decode batch: %v", err)
			}
			flowSets := ipfix.FlowSets
			if protocol == "netflowv9" {
				flowSets = v9.FlowSets
			}
			var ports []uint16
			for _, flowSet := range flowSets {
				if data, ok := flowSet.(netflow.DataFlowSet); ok {
					for _, record := range data.Records {
						for _, field := range record.Values {
							if field.Type == 7 {
								ports = append(ports, binary.BigEndian.Uint16(field.Value.([]byte)))
							}
						}
					}
				}
			}
			if len(ports) != 2 || ports[0] != 1234 || ports[1] != 5678 {
				t.Fatalf("decoded source ports = %v, want [1234 5678]", ports)
			}
			if payloads, err := enc.Encode(testTemplatedFlowEvent()); err != nil || len(payloads) != 0 {
				t.Fatalf("buffer next flow: payloads=%d err=%v", len(payloads), err)
			}
			payloads, err = enc.Encode(&event.Event{Kind: "control", Control: &event.ControlMetadata{Type: "schema"}, Payload: event.AggregationSchema{FieldNames: []string{"unmapped_field"}}})
			if err == nil || len(payloads) != 1 {
				t.Fatalf("preserve flushed flow on schema error: payloads=%d err=%v", len(payloads), err)
			}
			if payloads, err := enc.Flush(); err != nil || len(payloads) != 0 {
				t.Fatalf("flush completed batch: payloads=%d err=%v", len(payloads), err)
			}
		})
	}
}

func TestIPFIXEncoderIgnoresEventObservationDomainID(t *testing.T) {
	enc := NewIPFIXEncoder(testTFlowEncoderConfig("ipfix"))
	evt := testTemplatedFlowEvent()
	evt.Fields["observation_domain_id"] = uint32(777)

	payloads, err := enc.Encode(evt)
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	var decoded netflow.IPFIXPacket
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), store, netflow.FlowContext{RouterKey: "test-router"}, nil, &decoded); err != nil {
		t.Fatalf("decode ipfix payload: %v", err)
	}
	if decoded.ObservationDomainId != 0 {
		t.Fatalf("expected exporter observation domain 0, got %d", decoded.ObservationDomainId)
	}
}

func TestIPFIXEncoderConfigObservationDomainIDOverridesEvent(t *testing.T) {
	cfg := testTFlowEncoderConfig("ipfix")
	cfg.TemplatedFlow.ObservationDomainID = 888
	enc := NewIPFIXEncoder(cfg)
	evt := testTemplatedFlowEvent()
	evt.Fields["observation_domain_id"] = uint32(777)
	evt.Fields["source_id"] = uint32(42)

	payloads, err := enc.Encode(evt)
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	var decoded netflow.IPFIXPacket
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), store, netflow.FlowContext{RouterKey: "test-router"}, nil, &decoded); err != nil {
		t.Fatalf("decode ipfix payload: %v", err)
	}
	if decoded.ObservationDomainId != 888 {
		t.Fatalf("expected observation domain 888, got %d", decoded.ObservationDomainId)
	}
}

func TestIPFIXDataRecordUsesSourceIDAsObservationPointID(t *testing.T) {
	cfg := testTFlowEncoderConfig("ipfix")
	cfg.TemplatedFlow.Data.Select = []string{"source_id", "bytes"}
	cfg.TemplatedFlow.Data.Catalog["source_id"] = config.IPFIXFieldDefinition{ID: netflow.IPFIX_FIELD_observationPointId, Length: 8, Type: "unsigned64"}
	enc := NewIPFIXEncoder(cfg)

	evt := testTemplatedFlowEvent()
	delete(evt.Fields, "source_id")
	evt.Source.SourceID = 0
	evt.Source.SourceIDSet = true
	payloads, err := enc.Encode(evt)
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	var decoded netflow.IPFIXPacket
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), store, netflow.FlowContext{RouterKey: "test-router"}, nil, &decoded); err != nil {
		t.Fatalf("decode ipfix payload: %v", err)
	}
	templateSet, ok := decoded.FlowSets[0].(netflow.TemplateFlowSet)
	if !ok {
		t.Fatalf("expected template flow set, got %T", decoded.FlowSets[0])
	}
	if templateSet.Records[0].Fields[0].Type != netflow.IPFIX_FIELD_observationPointId {
		t.Fatalf("expected observationPointId template field, got %d", templateSet.Records[0].Fields[0].Type)
	}
	dataSet, ok := decoded.FlowSets[1].(netflow.DataFlowSet)
	if !ok {
		t.Fatalf("expected data flow set, got %T", decoded.FlowSets[1])
	}
	if got := dataSet.Records[0].Values[0].Value.([]byte); !bytes.Equal(got, encodeU64(0)) {
		t.Fatalf("expected observation point value 0, got %v", got)
	}
}

func TestIPFIXSourceOptionsUseObservationPointScope(t *testing.T) {
	cfg := testTFlowEncoderConfig("ipfix")
	cfg.TemplatedFlow.ObservationDomainID = 888
	enc := NewIPFIXEncoder(cfg)

	payloads, err := enc.Encode(&event.Event{
		Kind: "control",
		Control: &event.ControlMetadata{
			Type: "source_init",
		},
		Source: event.SourceMetadata{
			AgentIP:  "198.51.100.99",
			SourceID: 42,
			Sampling: &event.SamplingMetadata{
				Rate: 250,
			},
		},
		Fields: map[string]any{
			"observation_domain_id": uint32(777),
		},
		Payload: event.SourceInit{
			ObservationDomainID: 777,
			SourceID:            42,
			SamplingRate:        100,
		},
	})
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected one options payload, got %d", len(payloads))
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	var decoded netflow.IPFIXPacket
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), store, netflow.FlowContext{RouterKey: "test-router"}, nil, &decoded); err != nil {
		t.Fatalf("decode ipfix source options payload: %v", err)
	}
	if decoded.ObservationDomainId != 888 {
		t.Fatalf("expected packet observation domain 888, got %d", decoded.ObservationDomainId)
	}
	optionsTemplate, ok := decoded.FlowSets[0].(netflow.IPFIXOptionsTemplateFlowSet)
	if !ok {
		t.Fatalf("expected options template flow set, got %T", decoded.FlowSets[0])
	}
	scopeField := optionsTemplate.Records[0].Scopes[0]
	if scopeField.Type != netflow.IPFIX_FIELD_observationPointId {
		t.Fatalf("expected observationPointId scope field, got %d", scopeField.Type)
	}
	if scopeField.Length != 8 {
		t.Fatalf("expected observationPointId scope length 8, got %d", scopeField.Length)
	}
	optionsData, ok := decoded.FlowSets[1].(netflow.OptionsDataFlowSet)
	if !ok {
		t.Fatalf("expected options data flow set, got %T", decoded.FlowSets[1])
	}
	scope := optionsData.Records[0].ScopesValues[0]
	if scope.Type != netflow.IPFIX_FIELD_observationPointId {
		t.Fatalf("expected observationPointId scope, got %d", scope.Type)
	}
	if got := scope.Value.([]byte); !bytes.Equal(got, encodeU64(42)) {
		t.Fatalf("expected options observation point scope 42, got %v", got)
	}
	option := optionsData.Records[0].OptionsValues[0]
	if got := option.Value.([]byte); !bytes.Equal(got, encodeU32(250)) {
		t.Fatalf("expected source metadata sampling rate 250, got %v", got)
	}

	dataPayloads, err := enc.Encode(testTemplatedFlowEvent())
	if err != nil {
		t.Fatalf("Encode data returned error: %v", err)
	}
	if len(dataPayloads) != 1 {
		t.Fatalf("expected one data payload, got %d", len(dataPayloads))
	}
	var dataDecoded netflow.IPFIXPacket
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(dataPayloads[0]), store, netflow.FlowContext{RouterKey: "test-router"}, nil, &dataDecoded); err != nil {
		t.Fatalf("decode ipfix data payload: %v", err)
	}
	if dataDecoded.SequenceNumber != 1 {
		t.Fatalf("expected first data packet after options data record sequence 1, got %d", dataDecoded.SequenceNumber)
	}
}

func TestIPFIXAggregationSchemaOptionsDataUsesKeysAsScopes(t *testing.T) {
	cfg := testTFlowEncoderConfig("ipfix")
	cfg.TemplatedFlow.ObservationDomainID = 888
	cfg.TemplatedFlow.Data.Catalog["observation_domain_id"] = config.IPFIXFieldDefinition{ID: 149, Length: 4, Type: "unsigned32"}
	cfg.TemplatedFlow.Data.Catalog["if_index"] = config.IPFIXFieldDefinition{ID: 10, Length: 4, Type: "unsigned32"}
	cfg.TemplatedFlow.Data.Catalog["interface_name"] = config.IPFIXFieldDefinition{ID: 82, Length: 0xffff, Type: "string"}
	enc := NewIPFIXEncoder(cfg)

	schemaPayloads, err := enc.Encode(&event.Event{
		Kind: "control",
		Control: &event.ControlMetadata{
			Type:   "schema",
			Stream: "interface_options",
		},
		Payload: event.AggregationSchema{
			Stream: "interface_options",
			Fields: []event.SchemaField{
				{Role: "static", Name: "tflow_record_type", Value: "options"},
				{Role: "key", Name: "observation_domain_id"},
				{Role: "key", Name: "if_index"},
				{Role: "current", Name: "interface_name"},
			},
			BaseTemplateID: 1300,
		},
	})
	if err != nil {
		t.Fatalf("schema Encode returned error: %v", err)
	}
	if len(schemaPayloads) != 1 {
		t.Fatalf("expected one options schema payload, got %d", len(schemaPayloads))
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	ctx := netflow.FlowContext{RouterKey: "test-router"}
	var schemaDecoded netflow.IPFIXPacket
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(schemaPayloads[0]), store, ctx, nil, &schemaDecoded); err != nil {
		t.Fatalf("decode options schema payload: %v", err)
	}
	optionsTemplate, ok := schemaDecoded.FlowSets[0].(netflow.IPFIXOptionsTemplateFlowSet)
	if !ok {
		t.Fatalf("expected options template flow set, got %T", schemaDecoded.FlowSets[0])
	}
	record := optionsTemplate.Records[0]
	if record.TemplateId != 1300 || record.FieldCount != 3 || record.ScopeFieldCount != 2 {
		t.Fatalf("unexpected options template counts: %#v", record)
	}
	if record.Scopes[0].Type != 149 || record.Scopes[1].Type != 10 || record.Options[0].Type != 82 {
		t.Fatalf("unexpected options template fields: scopes=%#v options=%#v", record.Scopes, record.Options)
	}

	dataPayloads, err := enc.Encode(&event.Event{
		ReceivedAt: testEventTime(),
		Stream:     "interface_options",
		Fields: map[string]any{
			"observation_domain_id": uint32(777),
			"if_index":              uint32(2),
			"interface_name":        "eth0",
		},
	})
	if err != nil {
		t.Fatalf("data Encode returned error: %v", err)
	}
	if len(dataPayloads) != 1 {
		t.Fatalf("expected one options data payload, got %d", len(dataPayloads))
	}
	var dataDecoded netflow.IPFIXPacket
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(dataPayloads[0]), store, ctx, nil, &dataDecoded); err != nil {
		t.Fatalf("decode options data payload: %v", err)
	}
	optionsData, ok := dataDecoded.FlowSets[0].(netflow.OptionsDataFlowSet)
	if !ok {
		t.Fatalf("expected options data flow set, got %T", dataDecoded.FlowSets[0])
	}
	values := optionsData.Records[0]
	if !bytes.Equal(values.ScopesValues[0].Value.([]byte), encodeU32(777)) || !bytes.Equal(values.ScopesValues[1].Value.([]byte), encodeU32(2)) {
		t.Fatalf("unexpected options scope values: %#v", values.ScopesValues)
	}
	if !bytes.Equal(values.OptionsValues[0].Value.([]byte), []byte("eth0")) {
		t.Fatalf("expected interface name option eth0, got %#v", values.OptionsValues[0].Value)
	}
}

func TestIPFIXInterfaceOptionsExampleRoundTrip(t *testing.T) {
	cfg, err := config.Load("../../../cmd/reflow/reflow-json-interface-options-to-ipfix.yaml")
	if err != nil {
		t.Fatal(err)
	}
	agg, err := aggregate.New(cfg.Aggregators[0])
	if err != nil {
		t.Fatal(err)
	}
	enc := NewIPFIXEncoder(cfg.Encoder)
	var payloads [][]byte
	emit := func(events []*event.Event) {
		t.Helper()
		for _, evt := range events {
			packets, err := enc.Encode(evt)
			if err != nil {
				t.Fatal(err)
			}
			payloads = append(payloads, packets...)
		}
	}
	initial, err := agg.InitEvents()
	if err != nil {
		t.Fatal(err)
	}
	emit(initial)
	names := []string{"uplink", "transit", strings.Repeat("x", 300), ""}
	for i, name := range names {
		events, err := agg.Process(&event.Event{
			Kind: "data", ReceivedAt: testEventTime(),
			Fields: map[string]any{
				"record_kind": "interface_option", "observation_domain_id": uint32(777),
				"input_if": uint32(10 + i), "interface_name": name,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		emit(events)
	}
	events, err := agg.Close()
	if err != nil {
		t.Fatal(err)
	}
	emit(events)
	packets, err := enc.Flush()
	if err != nil {
		t.Fatal(err)
	}
	payloads = append(payloads, packets...)

	store := templates.NewTemplateFlowStore()
	store.Start()
	defer store.Close()
	got := make(map[uint32]string)
	for _, payload := range payloads {
		var packet netflow.IPFIXPacket
		if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payload), store, netflow.FlowContext{RouterKey: "test-router"}, nil, &packet); err != nil {
			t.Fatalf("decode options export: %v", err)
		}
		for _, set := range packet.FlowSets {
			switch set := set.(type) {
			case netflow.IPFIXOptionsTemplateFlowSet:
				if len(set.Records) != 1 || set.Records[0].Options[0].Length != 0xffff {
					t.Fatalf("expected variable-length interface name template: %#v", set)
				}
			case netflow.OptionsDataFlowSet:
				for _, record := range set.Records {
					if domain := binary.BigEndian.Uint32(record.ScopesValues[0].Value.([]byte)); domain != 777 {
						t.Fatalf("observation domain = %d, want 777", domain)
					}
					index := binary.BigEndian.Uint32(record.ScopesValues[1].Value.([]byte))
					if _, exists := got[index]; exists {
						t.Fatalf("duplicate interface %d", index)
					}
					got[index] = string(record.OptionsValues[0].Value.([]byte))
				}
			}
		}
	}
	if len(got) != len(names) {
		t.Fatalf("decoded %d interfaces, want %d", len(got), len(names))
	}
	for i, want := range names {
		if got[uint32(10+i)] != want {
			t.Fatalf("interface %d name = %q, want %q", 10+i, got[uint32(10+i)], want)
		}
	}
}

func TestIPFIXSourceOptionsRefreshMergesObservationPointRecords(t *testing.T) {
	cfg := testTFlowEncoderConfig("ipfix")
	cfg.TemplatedFlow.ObservationDomainID = 888
	cfg.TemplatedFlow.OptionsRefresh = 1
	enc := NewIPFIXEncoder(cfg)

	for _, sourceID := range []uint32{42, 43} {
		if _, err := enc.Encode(&event.Event{
			Kind: "control",
			Control: &event.ControlMetadata{
				Type: "source_init",
			},
			Source: event.SourceMetadata{
				SourceID: sourceID,
				Sampling: &event.SamplingMetadata{
					Rate: sourceID + 100,
				},
			},
		}); err != nil {
			t.Fatalf("Encode source_init %d returned error: %v", sourceID, err)
		}
	}
	if len(enc.sourceOptions) != 2 {
		t.Fatalf("expected two source options states, got %d", len(enc.sourceOptions))
	}

	enc.lastOptionsRun = time.Time{}
	payloads, err := enc.Flush()
	if err != nil {
		t.Fatalf("Flush returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected one merged source options payload, got %d", len(payloads))
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	var decoded netflow.IPFIXPacket
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), store, netflow.FlowContext{RouterKey: "test-router"}, nil, &decoded); err != nil {
		t.Fatalf("decode merged source options payload: %v", err)
	}
	optionsData, ok := decoded.FlowSets[1].(netflow.OptionsDataFlowSet)
	if !ok {
		t.Fatalf("expected options data flow set, got %T", decoded.FlowSets[1])
	}
	if len(optionsData.Records) != 2 {
		t.Fatalf("expected two merged options data records, got %d", len(optionsData.Records))
	}
	for i, wantSourceID := range []uint64{42, 43} {
		if got := optionsData.Records[i].ScopesValues[0].Value.([]byte); !bytes.Equal(got, encodeU64(wantSourceID)) {
			t.Fatalf("expected options record %d observation point %d, got %v", i, wantSourceID, got)
		}
	}
}

func TestIPFIXSourceInitBatchSendsOneTemplateAndMultipleDataRecords(t *testing.T) {
	cfg := testTFlowEncoderConfig("ipfix")
	cfg.TemplatedFlow.ObservationDomainID = 888
	enc := NewIPFIXEncoder(cfg)

	payloads, err := enc.Encode(&event.Event{
		Kind: "control",
		Control: &event.ControlMetadata{
			Type: "source_init_batch",
		},
		Payload: []*event.Event{
			{
				Source: event.SourceMetadata{
					SourceID:    0,
					SourceIDSet: true,
					Sampling: &event.SamplingMetadata{
						Rate: 100,
					},
				},
			},
			{
				Source: event.SourceMetadata{
					SourceID:    1,
					SourceIDSet: true,
					Sampling: &event.SamplingMetadata{
						Rate: 200,
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected one source-init batch payload, got %d", len(payloads))
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	var decoded netflow.IPFIXPacket
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), store, netflow.FlowContext{RouterKey: "test-router"}, nil, &decoded); err != nil {
		t.Fatalf("decode source-init batch payload: %v", err)
	}
	optionsTemplate, ok := decoded.FlowSets[0].(netflow.IPFIXOptionsTemplateFlowSet)
	if !ok {
		t.Fatalf("expected options template flow set, got %T", decoded.FlowSets[0])
	}
	if len(optionsTemplate.Records) != 1 || optionsTemplate.Records[0].TemplateId != 1024 {
		t.Fatalf("expected one options template 1024, got %#v", optionsTemplate.Records)
	}
	optionsData, ok := decoded.FlowSets[1].(netflow.OptionsDataFlowSet)
	if !ok {
		t.Fatalf("expected options data flow set, got %T", decoded.FlowSets[1])
	}
	if len(optionsData.Records) != 2 {
		t.Fatalf("expected two options data records, got %d", len(optionsData.Records))
	}
	for i, wantSourceID := range []uint64{0, 1} {
		if got := optionsData.Records[i].ScopesValues[0].Value.([]byte); !bytes.Equal(got, encodeU64(wantSourceID)) {
			t.Fatalf("expected options data record %d observation point %d, got %v", i, wantSourceID, got)
		}
	}
}

func TestNFv9EncoderEmitsTemplateAndDataRecord(t *testing.T) {
	cfg := testTFlowEncoderConfig("netflowv9")
	cfg.TemplatedFlow.ObservationDomainID = 42
	enc := NewNFv9Encoder(cfg)

	payloads, err := enc.Encode(testTemplatedFlowEvent())
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected 1 payload, got %d", len(payloads))
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	var decoded netflow.NFv9Packet
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), store, netflow.FlowContext{RouterKey: "test-router"}, &decoded, nil); err != nil {
		t.Fatalf("decode netflow v9 payload: %v", err)
	}

	if decoded.SourceId != 42 {
		t.Fatalf("expected source id 42, got %d", decoded.SourceId)
	}
	if decoded.SequenceNumber != 0 {
		t.Fatalf("expected sequence 0, got %d", decoded.SequenceNumber)
	}
	if len(decoded.FlowSets) != 2 {
		t.Fatalf("expected 2 flow sets, got %d", len(decoded.FlowSets))
	}

	templateSet, ok := decoded.FlowSets[0].(netflow.TemplateFlowSet)
	if !ok {
		t.Fatalf("expected first flow set to be TemplateFlowSet, got %T", decoded.FlowSets[0])
	}
	if templateSet.Records[0].Fields[0].Type != 8 {
		t.Fatalf("expected first field type 8 for src_addr, got %d", templateSet.Records[0].Fields[0].Type)
	}
}

func TestNFv9EncoderSequenceAdvancesPerExportPacket(t *testing.T) {
	cfg := testTFlowEncoderConfig("netflowv9")
	cfg.TemplatedFlow.ObservationDomainID = 42
	enc := NewNFv9Encoder(cfg)

	store := templates.NewTemplateFlowStore()
	store.Start()
	ctx := netflow.FlowContext{RouterKey: "test-router"}
	decodePacket := func(payload []byte) netflow.NFv9Packet {
		t.Helper()
		var decoded netflow.NFv9Packet
		if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payload), store, ctx, &decoded, nil); err != nil {
			t.Fatalf("decode netflow v9 payload: %v", err)
		}
		return decoded
	}

	templatePayloads, err := enc.Encode(&event.Event{
		Kind: "control",
		Control: &event.ControlMetadata{
			Type:   "schema",
			Stream: "flow_data",
		},
		Payload: event.AggregationSchema{
			Stream:         "flow_data",
			FieldNames:     []string{"bytes"},
			BaseTemplateID: 300,
		},
	})
	if err != nil {
		t.Fatalf("schema Encode returned error: %v", err)
	}
	if len(templatePayloads) != 1 {
		t.Fatalf("expected one template payload, got %d", len(templatePayloads))
	}
	templateDecoded := decodePacket(templatePayloads[0])
	if templateDecoded.SequenceNumber != 0 {
		t.Fatalf("expected template packet sequence 0, got %d", templateDecoded.SequenceNumber)
	}

	optionsPayloads, err := enc.Encode(&event.Event{
		Kind: "control",
		Control: &event.ControlMetadata{
			Type: "source_init",
		},
		Source: event.SourceMetadata{
			SourceID:    7,
			SourceIDSet: true,
			Sampling: &event.SamplingMetadata{
				Rate: 100,
			},
		},
	})
	if err != nil {
		t.Fatalf("source_init Encode returned error: %v", err)
	}
	if len(optionsPayloads) != 1 {
		t.Fatalf("expected one options payload, got %d", len(optionsPayloads))
	}
	optionsDecoded := decodePacket(optionsPayloads[0])
	if optionsDecoded.SequenceNumber != 1 {
		t.Fatalf("expected options packet sequence 1, got %d", optionsDecoded.SequenceNumber)
	}

	dataPayloads, err := enc.Encode(&event.Event{
		ReceivedAt: testEventTime(),
		Stream:     "flow_data",
		Fields: map[string]any{
			"bytes": uint64(64),
		},
	})
	if err != nil {
		t.Fatalf("data Encode returned error: %v", err)
	}
	if len(dataPayloads) != 1 {
		t.Fatalf("expected one data payload, got %d", len(dataPayloads))
	}
	dataDecoded := decodePacket(dataPayloads[0])
	if dataDecoded.SequenceNumber != 2 {
		t.Fatalf("expected data packet sequence 2, got %d", dataDecoded.SequenceNumber)
	}
}

func TestNFv9EncoderBatchesCompatibleDataRecords(t *testing.T) {
	cfg := testTFlowEncoderConfig("netflowv9")
	cfg.Batch = config.BatchConfig{
		Enabled:    testBoolPtr(true),
		MaxRecords: 2,
	}
	enc := NewNFv9Encoder(cfg)

	firstPayloads, err := enc.Encode(testTemplatedFlowEvent())
	if err != nil {
		t.Fatalf("Encode(first) returned error: %v", err)
	}
	if len(firstPayloads) != 0 {
		t.Fatalf("expected first NetFlow v9 record to stay buffered, got %d payloads", len(firstPayloads))
	}
	second := testTemplatedFlowEvent()
	second.Fields["bytes"] = int64(654)
	secondPayloads, err := enc.Encode(second)
	if err != nil {
		t.Fatalf("Encode(second) returned error: %v", err)
	}
	if len(secondPayloads) != 1 {
		t.Fatalf("expected batched NetFlow v9 payload, got %d", len(secondPayloads))
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	var decoded netflow.NFv9Packet
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(secondPayloads[0]), store, netflow.FlowContext{RouterKey: "test-router"}, &decoded, nil); err != nil {
		t.Fatalf("decode netflow v9 payload: %v", err)
	}
	if decoded.SequenceNumber != 0 {
		t.Fatalf("expected first batched packet sequence 0, got %d", decoded.SequenceNumber)
	}
	if decoded.Count != 2 {
		t.Fatalf("expected template and data flow set count 2, got %d", decoded.Count)
	}
	if len(decoded.FlowSets) != 2 {
		t.Fatalf("expected template and data flow sets, got %d", len(decoded.FlowSets))
	}
	dataSet, ok := decoded.FlowSets[1].(netflow.DataFlowSet)
	if !ok {
		t.Fatalf("expected second flow set to be DataFlowSet, got %T", decoded.FlowSets[1])
	}
	if len(dataSet.Records) != 2 {
		t.Fatalf("expected two NetFlow v9 data records, got %d", len(dataSet.Records))
	}

	thirdPayloads, err := enc.Encode(testTemplatedFlowEvent())
	if err != nil {
		t.Fatalf("Encode(third) returned error: %v", err)
	}
	if len(thirdPayloads) != 0 {
		t.Fatalf("expected third NetFlow v9 record to stay buffered, got %d payloads", len(thirdPayloads))
	}
	flushed, err := enc.Flush()
	if err != nil {
		t.Fatalf("Flush returned error: %v", err)
	}
	if len(flushed) != 1 {
		t.Fatalf("expected one flushed NetFlow v9 payload, got %d", len(flushed))
	}
	var flushedDecoded netflow.NFv9Packet
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(flushed[0]), store, netflow.FlowContext{RouterKey: "test-router"}, &flushedDecoded, nil); err != nil {
		t.Fatalf("decode flushed netflow v9 payload: %v", err)
	}
	if flushedDecoded.SequenceNumber != 1 {
		t.Fatalf("expected flushed packet sequence 1, got %d", flushedDecoded.SequenceNumber)
	}
}

func TestNFv9EncoderBatchMaxBytesUsesRenderedDataFields(t *testing.T) {
	cfg := testTFlowEncoderConfig("netflowv9")
	cfg.TemplatedFlow.Data.Select = []string{"src_port", "dst_port", "proto", "bytes", "packets"}
	cfg.Batch = config.BatchConfig{
		Enabled:    testBoolPtr(true),
		MaxRecords: 32,
		MaxBytes:   100,
	}
	enc := NewNFv9Encoder(cfg)

	for i := 0; i < 3; i++ {
		evt := testTemplatedFlowEvent()
		evt.Fields["bytes"] = int64(i)
		for j := 0; j < 128; j++ {
			evt.Fields[fmt.Sprintf("unused_%03d", j)] = "this field is not encoded into netflow v9"
		}
		payloads, err := enc.Encode(evt)
		if err != nil {
			t.Fatalf("Encode(%d) returned error: %v", i, err)
		}
		if len(payloads) != 0 {
			t.Fatalf("expected event %d to stay buffered, got %d payloads", i, len(payloads))
		}
	}
	if enc.estimatedBytes != 63 {
		t.Fatalf("expected rendered field estimate 63, got %d", enc.estimatedBytes)
	}

	payloads, err := enc.Flush()
	if err != nil {
		t.Fatalf("Flush returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected one flushed NetFlow v9 packet, got %d", len(payloads))
	}
	store := templates.NewTemplateFlowStore()
	store.Start()
	var decoded netflow.NFv9Packet
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), store, netflow.FlowContext{RouterKey: "test-router"}, &decoded, nil); err != nil {
		t.Fatalf("decode netflow v9 payload: %v", err)
	}
	dataSet, ok := decoded.FlowSets[1].(netflow.DataFlowSet)
	if !ok {
		t.Fatalf("expected second flow set to be DataFlowSet, got %T", decoded.FlowSets[1])
	}
	if len(dataSet.Records) != 3 {
		t.Fatalf("expected three NetFlow v9 data records, got %d", len(dataSet.Records))
	}
}

func TestNFv9EncoderCapacityFlushKeepsSmallTailBuffered(t *testing.T) {
	cfg := testTFlowEncoderConfig("netflowv9")
	cfg.TemplatedFlow.Data.Select = []string{"src_port", "dst_port", "proto", "bytes", "packets"}
	cfg.MaxDatagramBytes = 150
	cfg.Batch = config.BatchConfig{
		Enabled:    testBoolPtr(true),
		MaxRecords: 4,
		MaxBytes:   70,
	}
	enc := NewNFv9Encoder(cfg)

	var payloads [][]byte
	for i := 0; i < 5; i++ {
		evt := testTemplatedFlowEvent()
		evt.Fields["bytes"] = int64(i)
		got, err := enc.Encode(evt)
		if err != nil {
			t.Fatalf("Encode(%d) returned error: %v", i, err)
		}
		payloads = append(payloads, got...)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected capacity flush to emit one packet and keep the tail buffered, got %d payloads", len(payloads))
	}
	if len(enc.events) == 0 {
		t.Fatalf("expected small tail to remain buffered")
	}

	flushed, err := enc.Flush()
	if err != nil {
		t.Fatalf("Flush returned error: %v", err)
	}
	if len(flushed) != 1 {
		t.Fatalf("expected timer/shutdown flush to emit buffered tail, got %d payloads", len(flushed))
	}
}

func TestNFv9EncoderBatchesMultipleDataSetsInOnePacket(t *testing.T) {
	cfg := testTFlowEncoderConfig("netflowv9")
	cfg.Batch = config.BatchConfig{
		Enabled:    testBoolPtr(true),
		MaxRecords: 2,
	}
	enc := NewNFv9Encoder(cfg)

	if payloads, err := enc.Encode(testTemplatedFlowEvent()); err != nil {
		t.Fatalf("Encode(first) returned error: %v", err)
	} else if len(payloads) != 0 {
		t.Fatalf("expected first NetFlow v9 record to stay buffered, got %d payloads", len(payloads))
	}

	second := testTemplatedFlowEvent()
	second.Fields["template_id"] = uint32(257)
	payloads, err := enc.Encode(second)
	if err != nil {
		t.Fatalf("Encode(second) returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected one batched NetFlow v9 payload, got %d", len(payloads))
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	var decoded netflow.NFv9Packet
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), store, netflow.FlowContext{RouterKey: "test-router"}, &decoded, nil); err != nil {
		t.Fatalf("decode netflow v9 payload: %v", err)
	}
	if len(decoded.FlowSets) != 3 {
		t.Fatalf("expected template set and two data sets, got %d", len(decoded.FlowSets))
	}
	templateSet, ok := decoded.FlowSets[0].(netflow.TemplateFlowSet)
	if !ok {
		t.Fatalf("expected first flow set to be TemplateFlowSet, got %T", decoded.FlowSets[0])
	}
	if len(templateSet.Records) != 2 {
		t.Fatalf("expected two template records, got %d", len(templateSet.Records))
	}
	firstSet, ok := decoded.FlowSets[1].(netflow.DataFlowSet)
	if !ok {
		t.Fatalf("expected second flow set to be DataFlowSet, got %T", decoded.FlowSets[1])
	}
	secondSet, ok := decoded.FlowSets[2].(netflow.DataFlowSet)
	if !ok {
		t.Fatalf("expected third flow set to be DataFlowSet, got %T", decoded.FlowSets[2])
	}
	if firstSet.Id != 256 || secondSet.Id != 257 {
		t.Fatalf("expected data set ids 256 and 257, got %d and %d", firstSet.Id, secondSet.Id)
	}
}

func TestNFv9EncoderBatchedSwitchedTimesUseSharedPacketBase(t *testing.T) {
	cfg := testTFlowEncoderConfig("netflowv9")
	cfg.TemplatedFlow.Data.Select = append(cfg.TemplatedFlow.Data.Select, "start_time_unix", "end_time_unix")
	cfg.Batch = config.BatchConfig{
		Enabled:    testBoolPtr(true),
		MaxRecords: 2,
	}
	enc := NewNFv9Encoder(cfg)

	if payloads, err := enc.Encode(testTemplatedFlowEvent()); err != nil {
		t.Fatalf("Encode(first) returned error: %v", err)
	} else if len(payloads) != 0 {
		t.Fatalf("expected first NetFlow v9 record to stay buffered, got %d payloads", len(payloads))
	}

	second := testTemplatedFlowEvent()
	second.Fields["start_time_unix"] = int64(1_699_999_999_900)
	second.Fields["end_time_unix"] = int64(1_700_000_000_200)
	payloads, err := enc.Encode(second)
	if err != nil {
		t.Fatalf("Encode(second) returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected one batched NetFlow v9 payload, got %d", len(payloads))
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	var decoded netflow.NFv9Packet
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), store, netflow.FlowContext{RouterKey: "test-router"}, &decoded, nil); err != nil {
		t.Fatalf("decode netflow v9 payload: %v", err)
	}
	dataSet := decoded.FlowSets[1].(netflow.DataFlowSet)
	if len(dataSet.Records) != 2 {
		t.Fatalf("expected two records, got %d", len(dataSet.Records))
	}
	decodeV9Time := func(switched uint32) int64 {
		return int64(decoded.UnixSeconds)*1000 - (int64(decoded.SystemUptime) - int64(switched))
	}
	for i, want := range []struct {
		start int64
		end   int64
	}{
		{start: 1_700_000_000_100, end: 1_700_000_000_900},
		{start: 1_699_999_999_900, end: 1_700_000_000_200},
	} {
		values := dataSet.Records[i].Values
		startRaw := values[len(values)-2].Value.([]byte)
		endRaw := values[len(values)-1].Value.([]byte)
		if got := decodeV9Time(binary.BigEndian.Uint32(startRaw)); got != want.start {
			t.Fatalf("record %d start time got %d, want %d", i, got, want.start)
		}
		if got := decodeV9Time(binary.BigEndian.Uint32(endRaw)); got != want.end {
			t.Fatalf("record %d end time got %d, want %d", i, got, want.end)
		}
	}
}

func TestNFv9EncoderUsesSwitchedTimeFields(t *testing.T) {
	cfg := testTFlowEncoderConfig("netflowv9")
	cfg.TemplatedFlow.Data.Select = append(cfg.TemplatedFlow.Data.Select, "start_time_unix", "end_time_unix")
	enc := NewNFv9Encoder(cfg)

	payloads, err := enc.Encode(testTemplatedFlowEvent())
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	var decoded netflow.NFv9Packet
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), store, netflow.FlowContext{RouterKey: "test-router"}, &decoded, nil); err != nil {
		t.Fatalf("decode netflow v9 payload: %v", err)
	}
	if decoded.UnixSeconds != 1_700_000_001 {
		t.Fatalf("expected rounded packet timestamp 1700000001, got %d", decoded.UnixSeconds)
	}
	if decoded.SystemUptime != 900 {
		t.Fatalf("expected system uptime to include packet timestamp rounding remainder, got %d", decoded.SystemUptime)
	}

	templateSet := decoded.FlowSets[0].(netflow.TemplateFlowSet)
	fields := templateSet.Records[0].Fields
	startField := fields[len(fields)-2]
	endField := fields[len(fields)-1]
	if startField.Type != netflow.NFV9_FIELD_FIRST_SWITCHED || startField.Length != 4 {
		t.Fatalf("expected start_time_unix to use FIRST_SWITCHED/4, got type=%d length=%d", startField.Type, startField.Length)
	}
	if endField.Type != netflow.NFV9_FIELD_LAST_SWITCHED || endField.Length != 4 {
		t.Fatalf("expected end_time_unix to use LAST_SWITCHED/4, got type=%d length=%d", endField.Type, endField.Length)
	}

	dataSet := decoded.FlowSets[1].(netflow.DataFlowSet)
	values := dataSet.Records[0].Values
	startValue := values[len(values)-2]
	endValue := values[len(values)-1]
	startRaw, ok := startValue.Value.([]byte)
	if !ok {
		t.Fatalf("expected FIRST_SWITCHED value bytes, got %T", startValue.Value)
	}
	endRaw, ok := endValue.Value.([]byte)
	if !ok {
		t.Fatalf("expected LAST_SWITCHED value bytes, got %T", endValue.Value)
	}
	if got := binary.BigEndian.Uint32(startRaw); got != 0 {
		t.Fatalf("expected FIRST_SWITCHED value 0, got %d", got)
	}
	if got := binary.BigEndian.Uint32(endRaw); got != 800 {
		t.Fatalf("expected LAST_SWITCHED value 800, got %d", got)
	}
	decodeV9Time := func(switched uint32) int64 {
		return int64(decoded.UnixSeconds)*1000 - (int64(decoded.SystemUptime) - int64(switched))
	}
	if got := decodeV9Time(binary.BigEndian.Uint32(startRaw)); got != int64(1_700_000_000_100) {
		t.Fatalf("expected reconstructed start_time_unix=1700000000100, got %d", got)
	}
	if got := decodeV9Time(binary.BigEndian.Uint32(endRaw)); got != int64(1_700_000_000_900) {
		t.Fatalf("expected reconstructed end_time_unix=1700000000900, got %d", got)
	}
}

func TestNFv9EncoderSkipsIPFIXOnlyFallbackFields(t *testing.T) {
	cfg := testTFlowEncoderConfig("netflowv9")
	cfg.TemplatedFlow.Data.Select = append(cfg.TemplatedFlow.Data.Select, "source_id", "header_data", "start_time_unix")
	cfg.TemplatedFlow.Data.Catalog["source_id"] = config.IPFIXFieldDefinition{ID: netflow.IPFIX_FIELD_observationPointId, Length: 8, Type: "unsigned64"}
	cfg.TemplatedFlow.Data.Catalog["header_data"] = config.IPFIXFieldDefinition{ID: netflow.IPFIX_FIELD_dataLinkFrameSection, Length: 0xffff, Type: "bytes"}
	enc := NewNFv9Encoder(cfg)

	evt := testTemplatedFlowEvent()
	evt.Fields["header_data"] = []byte{0xde, 0xad, 0xbe, 0xef}
	payloads, err := enc.Encode(evt)
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	var decoded netflow.NFv9Packet
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), store, netflow.FlowContext{RouterKey: "test-router"}, &decoded, nil); err != nil {
		t.Fatalf("decode netflow v9 payload: %v", err)
	}

	templateSet := decoded.FlowSets[0].(netflow.TemplateFlowSet)
	dataSet := decoded.FlowSets[1].(netflow.DataFlowSet)
	fields := templateSet.Records[0].Fields
	values := dataSet.Records[0].Values
	if len(fields) != len(values) {
		t.Fatalf("expected template/data widths to match, got fields=%d values=%d", len(fields), len(values))
	}
	for _, field := range fields {
		if field.Type == netflow.IPFIX_FIELD_observationPointId || field.Type == netflow.IPFIX_FIELD_dataLinkFrameSection {
			t.Fatalf("expected IPFIX-only field to be skipped, got template field %#v", field)
		}
		if !isNetFlowV9FieldID(field.Type) {
			t.Fatalf("expected only NetFlow v9 field IDs, got %#v", field)
		}
	}
	if got := fields[len(fields)-1]; got.Type != netflow.NFV9_FIELD_FIRST_SWITCHED || got.Length != 4 {
		t.Fatalf("expected supported remapped start_time_unix to remain, got %#v", got)
	}
}

func TestNFv9EncoderSkipsIPFIXOnlySchemaFields(t *testing.T) {
	cfg := testTFlowEncoderConfig("netflowv9")
	cfg.TemplatedFlow.Data.Catalog["source_id"] = config.IPFIXFieldDefinition{ID: netflow.IPFIX_FIELD_observationPointId, Length: 8, Type: "unsigned64"}
	cfg.TemplatedFlow.Data.Catalog["header_data"] = config.IPFIXFieldDefinition{ID: netflow.IPFIX_FIELD_dataLinkFrameSection, Length: 0xffff, Type: "bytes"}
	enc := NewNFv9Encoder(cfg)

	templatePayloads, err := enc.Encode(&event.Event{
		Kind: "control",
		Control: &event.ControlMetadata{
			Type:   "schema",
			Stream: "flow_data",
		},
		Payload: event.AggregationSchema{
			Stream:         "flow_data",
			FieldNames:     []string{"source_id", "header_data", "bytes"},
			BaseTemplateID: 300,
		},
	})
	if err != nil {
		t.Fatalf("schema Encode returned error: %v", err)
	}
	if len(templatePayloads) != 1 {
		t.Fatalf("expected one schema template payload, got %d", len(templatePayloads))
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	ctx := netflow.FlowContext{RouterKey: "test-router"}
	var templateDecoded netflow.NFv9Packet
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(templatePayloads[0]), store, ctx, &templateDecoded, nil); err != nil {
		t.Fatalf("decode netflow v9 schema payload: %v", err)
	}
	templateSet := templateDecoded.FlowSets[0].(netflow.TemplateFlowSet)
	if got := templateSet.Records[0].Fields; len(got) != 1 || got[0].Type != netflow.NFV9_FIELD_IN_BYTES {
		t.Fatalf("expected only supported bytes template field, got %#v", got)
	}

	evt := testTemplatedFlowEvent()
	evt.Stream = "flow_data"
	evt.Fields["header_data"] = []byte{0xde, 0xad, 0xbe, 0xef}
	payloads, err := enc.Encode(evt)
	if err != nil {
		t.Fatalf("data Encode returned error: %v", err)
	}
	var decoded netflow.NFv9Packet
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), store, ctx, &decoded, nil); err != nil {
		t.Fatalf("decode netflow v9 data payload: %v", err)
	}
	dataSet := decoded.FlowSets[0].(netflow.DataFlowSet)
	if got := dataSet.Records[0].Values; len(got) != 1 || got[0].Type != netflow.NFV9_FIELD_IN_BYTES {
		t.Fatalf("expected only supported bytes data value, got %#v", got)
	}
}

func TestTemplatedEncoderEncodesMacAddressFields(t *testing.T) {
	cfg := config.TemplatedFlowDataConfig{
		Select: []string{"src_mac"},
		Catalog: map[string]config.IPFIXFieldDefinition{
			"src_mac": {ID: 56, Length: 6, Type: "macAddress"},
		},
	}
	template, record, err := buildTemplatedDataRecord(cfg, map[string]any{
		"src_mac": "66:77:88:99:aa:bb",
	}, 256, false)
	if err != nil {
		t.Fatalf("buildTemplatedDataRecord returned error: %v", err)
	}
	if template.Fields[0].Type != netflow.IPFIX_FIELD_sourceMacAddress || template.Fields[0].Length != 6 {
		t.Fatalf("expected sourceMacAddress/6 template field, got %#v", template.Fields[0])
	}
	got, ok := record.Values[0].Value.([]byte)
	if !ok {
		t.Fatalf("expected encoded MAC bytes, got %T", record.Values[0].Value)
	}
	want := []byte{0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb}
	if !bytes.Equal(got, want) {
		t.Fatalf("expected MAC %x, got %x", want, got)
	}
}

func TestNFv5EncoderEmitsRecord(t *testing.T) {
	enc := NewNFv5Encoder(config.EncoderConfig{Type: "netflowv5"})

	payloads, err := enc.Encode(testTemplatedFlowEvent())
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected 1 payload, got %d", len(payloads))
	}

	var decoded netflowlegacy.PacketNetFlowV5
	if err := netflowlegacy.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), &decoded); err != nil {
		t.Fatalf("decode netflow v5 payload: %v", err)
	}

	if decoded.FlowSequence != 1 {
		t.Fatalf("expected flow sequence 1, got %d", decoded.FlowSequence)
	}
	if len(decoded.Records) != 1 {
		t.Fatalf("expected 1 record, got %d", len(decoded.Records))
	}
	if decoded.Records[0].SrcPort != 1234 {
		t.Fatalf("expected src port 1234, got %d", decoded.Records[0].SrcPort)
	}
	if decoded.Records[0].DOctets != 321 {
		t.Fatalf("expected bytes 321, got %d", decoded.Records[0].DOctets)
	}
}

func TestNFv5EncoderIgnoresControlEvents(t *testing.T) {
	enc := NewNFv5Encoder(config.EncoderConfig{Type: "netflowv5"})

	payloads, err := enc.Encode(&event.Event{
		Kind: "control",
		Control: &event.ControlMetadata{
			Type:   "schema",
			Stream: "flow_data",
		},
	})
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}
	if len(payloads) != 0 {
		t.Fatalf("expected no payloads for control event, got %d", len(payloads))
	}
}

func TestSourceOptionsUseSourceSamplingMetadata(t *testing.T) {
	state := sourceOptionsFromEvent(&event.Event{
		Source: event.SourceMetadata{
			AgentIP:  "198.51.100.99",
			SourceID: 42,
			Sampling: &event.SamplingMetadata{
				Rate:       250,
				SamplePool: 54321,
				Drops:      7,
			},
		},
		Fields: map[string]any{
			"agent_ip":      "192.0.2.1",
			"source_id":     uint32(9),
			"sampling_rate": uint32(100),
			"sample_pool":   uint32(12345),
			"drops":         uint32(3),
		},
		Payload: event.SourceInit{
			AgentIP:      "192.0.2.2",
			SourceID:     10,
			SamplingRate: 101,
			SamplePool:   12346,
			Drops:        4,
		},
	})

	if state.agentIP != "198.51.100.99" {
		t.Fatalf("expected source agent_ip 198.51.100.99, got %q", state.agentIP)
	}
	if state.sourceID != 42 {
		t.Fatalf("expected source_id 42, got %d", state.sourceID)
	}
	if state.samplingRate != 250 {
		t.Fatalf("expected source sampling_rate 250, got %d", state.samplingRate)
	}
	if state.samplePool != 54321 {
		t.Fatalf("expected source sample_pool 54321, got %d", state.samplePool)
	}
	if state.drops != 7 {
		t.Fatalf("expected source drops 7, got %d", state.drops)
	}
}

func TestIPFIXSchemaDataUsesSourceSamplingMetadata(t *testing.T) {
	cfg := testTFlowEncoderConfig("ipfix")
	cfg.TemplatedFlow.Data.Catalog["sampling_rate"] = config.IPFIXFieldDefinition{ID: 34, Length: 4, Type: "unsigned32"}
	cfg.TemplatedFlow.Data.Catalog["sample_pool"] = config.IPFIXFieldDefinition{ID: 310, Length: 4, Type: "unsigned32"}
	cfg.TemplatedFlow.Data.Catalog["drops"] = config.IPFIXFieldDefinition{ID: 133, Length: 8, Type: "unsigned64"}
	cfg.TemplatedFlow.Data.Catalog["source_id"] = config.IPFIXFieldDefinition{ID: netflow.IPFIX_FIELD_observationPointId, Length: 8, Type: "unsigned64"}
	enc := NewIPFIXEncoder(cfg)

	if _, err := enc.Encode(&event.Event{
		Kind: "control",
		Control: &event.ControlMetadata{
			Type:   "schema",
			Stream: "flow_data",
		},
		Payload: event.AggregationSchema{
			Stream:         "flow_data",
			FieldNames:     []string{"source_id", "sampling_rate", "sample_pool", "drops"},
			BaseTemplateID: 300,
		},
	}); err != nil {
		t.Fatalf("schema Encode returned error: %v", err)
	}

	evt := &event.Event{
		ReceivedAt: testEventTime(),
		Stream:     "flow_data",
		Source: event.SourceMetadata{
			SourceID: 42,
			Sampling: &event.SamplingMetadata{
				Rate:       250,
				SamplePool: 54321,
				Drops:      7,
			},
		},
		Fields: map[string]any{
			"bytes":         uint64(64),
			"sampling_rate": uint32(100),
			"sample_pool":   uint32(12345),
			"drops":         uint32(3),
		},
	}
	fields := eventFieldsWithMetadataForSchema(evt, enc.dataSchemas["flow_data"].fields)
	if fields["source_id"] != uint32(42) || fields["sampling_rate"] != uint32(250) || fields["sample_pool"] != uint32(54321) || fields["drops"] != uint32(7) {
		t.Fatalf("expected source sampling metadata to materialize for schema, got %#v", fields)
	}
	payloads, err := enc.Encode(evt)
	if err != nil {
		t.Fatalf("data Encode returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected one data payload, got %d", len(payloads))
	}
	record := enc.dataSchemas["flow_data"].templateForFields(nil)
	if record.Fields[0].Type != netflow.IPFIX_FIELD_observationPointId || record.Fields[1].Type != 34 || record.Fields[2].Type != 310 || record.Fields[3].Type != 133 {
		t.Fatalf("unexpected metadata template fields: %#v", record.Fields)
	}
}

func TestIPFIXSchemaDataUsesAgentIPv6Metadata(t *testing.T) {
	cfg := testTFlowEncoderConfig("ipfix")
	cfg.TemplatedFlow.Data.Catalog["agent_ip"] = config.IPFIXFieldDefinition{ID: netflow.IPFIX_FIELD_exporterIPv4Address, Length: 4, Type: "ipv4Address"}
	cfg.TemplatedFlow.Data.Catalog["agent_ipv6"] = config.IPFIXFieldDefinition{ID: netflow.IPFIX_FIELD_exporterIPv6Address, Length: 16, Type: "ipv6Address"}
	enc := NewIPFIXEncoder(cfg)

	if _, err := enc.Encode(&event.Event{
		Kind: "control",
		Control: &event.ControlMetadata{
			Type:   "schema",
			Stream: "flow_data",
		},
		Payload: event.AggregationSchema{
			Stream:         "flow_data",
			FieldNames:     []string{"agent_ip", "agent_ipv6"},
			BaseTemplateID: 300,
		},
	}); err != nil {
		t.Fatalf("schema Encode returned error: %v", err)
	}

	evt := &event.Event{
		ReceivedAt: testEventTime(),
		Stream:     "flow_data",
		Source: event.SourceMetadata{
			AgentIP: "2001:db8::99",
		},
		Fields: map[string]any{
			"bytes": uint64(64),
		},
	}
	fields := eventFieldsWithMetadataForSchema(evt, enc.dataSchemas["flow_data"].fields)
	if _, ok := fields["agent_ip"]; ok {
		t.Fatalf("expected IPv6 metadata not to materialize as agent_ip, got %#v", fields)
	}
	if fields["agent_ipv6"] != "2001:db8::99" {
		t.Fatalf("expected agent_ipv6 metadata, got %#v", fields)
	}
	payloads, err := enc.Encode(evt)
	if err != nil {
		t.Fatalf("data Encode returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected one data payload, got %d", len(payloads))
	}
	record := enc.dataSchemas["flow_data"].templateForFields(nil)
	if record.Fields[0].Type != netflow.IPFIX_FIELD_exporterIPv4Address || record.Fields[1].Type != netflow.IPFIX_FIELD_exporterIPv6Address {
		t.Fatalf("unexpected agent address template fields: %#v", record.Fields)
	}
}

func TestNFv9EncoderPassesThroughOptionsTemplate(t *testing.T) {
	enc := NewNFv9Encoder(config.EncoderConfig{Type: "netflowv9"})
	evt := &event.Event{
		Fields: map[string]any{
			"source_id": uint32(9),
		},
		Payload: netflow.NFv9OptionsTemplateRecord{
			TemplateId:   300,
			ScopeLength:  4,
			OptionLength: 4,
			Scopes:       []netflow.Field{{Type: 1, Length: 4}},
			Options:      []netflow.Field{{Type: 34, Length: 4}},
		},
	}

	payloads, err := enc.Encode(evt)
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	var decoded netflow.NFv9Packet
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), store, netflow.FlowContext{RouterKey: "test-router"}, &decoded, nil); err != nil {
		t.Fatalf("decode netflow v9 payload: %v", err)
	}

	if _, ok := decoded.FlowSets[0].(netflow.NFv9OptionsTemplateFlowSet); !ok {
		t.Fatalf("expected options template flow set, got %T", decoded.FlowSets[0])
	}
}

func TestNFv9AggregationSchemaOptionsDataUsesScopeIDs(t *testing.T) {
	cfg := testTFlowEncoderConfig("netflowv9")
	cfg.TemplatedFlow.ObservationDomainID = 888
	cfg.TemplatedFlow.Data.Catalog["observation_domain_id"] = config.IPFIXFieldDefinition{ID: 149, Length: 4, Type: "unsigned32"}
	cfg.TemplatedFlow.Data.Catalog["if_index"] = config.IPFIXFieldDefinition{ID: 10, Length: 4, Type: "unsigned32"}
	cfg.TemplatedFlow.Data.Catalog["interface_name"] = config.IPFIXFieldDefinition{ID: 82, Length: 0xffff, Type: "string"}
	enc := NewNFv9Encoder(cfg)

	schemaPayloads, err := enc.Encode(&event.Event{
		Kind: "control",
		Control: &event.ControlMetadata{
			Type:   "schema",
			Stream: "interface_options",
		},
		Payload: event.AggregationSchema{
			Stream: "interface_options",
			Fields: []event.SchemaField{
				{Role: "static", Name: "tflow_record_type", Value: "options"},
				{Role: "key", Name: "observation_domain_id"},
				{Role: "key", Name: "if_index"},
				{Role: "current", Name: "interface_name"},
			},
			BaseTemplateID: 1300,
		},
	})
	if err != nil {
		t.Fatalf("schema Encode returned error: %v", err)
	}
	if len(schemaPayloads) != 1 {
		t.Fatalf("expected one options schema payload, got %d", len(schemaPayloads))
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	ctx := netflow.FlowContext{RouterKey: "test-router"}
	var schemaDecoded netflow.NFv9Packet
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(schemaPayloads[0]), store, ctx, &schemaDecoded, nil); err != nil {
		t.Fatalf("decode options schema payload: %v", err)
	}
	optionsTemplate, ok := schemaDecoded.FlowSets[0].(netflow.NFv9OptionsTemplateFlowSet)
	if !ok {
		t.Fatalf("expected options template flow set, got %T", schemaDecoded.FlowSets[0])
	}
	record := optionsTemplate.Records[0]
	if record.TemplateId != 1300 || record.ScopeLength != 8 || record.OptionLength != 4 {
		t.Fatalf("unexpected options template lengths: %#v", record)
	}
	if record.Scopes[0].Type != 1 || record.Scopes[1].Type != 2 || record.Options[0].Type != 82 {
		t.Fatalf("unexpected options template fields: scopes=%#v options=%#v", record.Scopes, record.Options)
	}

	dataPayloads, err := enc.Encode(&event.Event{
		ReceivedAt: testEventTime(),
		Stream:     "interface_options",
		Fields: map[string]any{
			"observation_domain_id": uint32(777),
			"if_index":              uint32(2),
			"interface_name":        "eth0",
		},
	})
	if err != nil {
		t.Fatalf("data Encode returned error: %v", err)
	}
	if len(dataPayloads) != 1 {
		t.Fatalf("expected one options data payload, got %d", len(dataPayloads))
	}
	var dataDecoded netflow.NFv9Packet
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(dataPayloads[0]), store, ctx, &dataDecoded, nil); err != nil {
		t.Fatalf("decode options data payload: %v", err)
	}
	optionsData, ok := dataDecoded.FlowSets[0].(netflow.OptionsDataFlowSet)
	if !ok {
		t.Fatalf("expected options data flow set, got %T", dataDecoded.FlowSets[0])
	}
	values := optionsData.Records[0]
	if !bytes.Equal(values.ScopesValues[0].Value.([]byte), encodeU32(777)) || !bytes.Equal(values.ScopesValues[1].Value.([]byte), encodeU32(2)) {
		t.Fatalf("unexpected options scope values: %#v", values.ScopesValues)
	}
	if !bytes.Equal(values.OptionsValues[0].Value.([]byte), []byte("eth0")) {
		t.Fatalf("expected interface name option eth0, got %#v", values.OptionsValues[0].Value)
	}
}

func TestIPFIXTemplatePacketDoesNotAdvanceSequence(t *testing.T) {
	enc := NewIPFIXEncoder(testTFlowEncoderConfig("ipfix"))

	templatePayloads, err := enc.Encode(&event.Event{
		Fields: map[string]any{
			"source_id": uint32(42),
		},
		Payload: netflow.TemplateRecord{
			TemplateId: 256,
			FieldCount: 1,
			Fields:     []netflow.Field{{Type: netflow.IPFIX_FIELD_octetDeltaCount, Length: 8}},
		},
	})
	if err != nil {
		t.Fatalf("template Encode returned error: %v", err)
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	var templateDecoded netflow.IPFIXPacket
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(templatePayloads[0]), store, netflow.FlowContext{RouterKey: "test-router"}, nil, &templateDecoded); err != nil {
		t.Fatalf("decode ipfix template payload: %v", err)
	}
	if templateDecoded.SequenceNumber != 0 {
		t.Fatalf("expected template sequence 0, got %d", templateDecoded.SequenceNumber)
	}

	dataPayloads, err := enc.Encode(testTemplatedFlowEvent())
	if err != nil {
		t.Fatalf("data Encode returned error: %v", err)
	}

	var dataDecoded netflow.IPFIXPacket
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(dataPayloads[0]), store, netflow.FlowContext{RouterKey: "test-router"}, nil, &dataDecoded); err != nil {
		t.Fatalf("decode ipfix data payload: %v", err)
	}
	if dataDecoded.SequenceNumber != 0 {
		t.Fatalf("expected first data packet sequence 0 after template set, got %d", dataDecoded.SequenceNumber)
	}
}

func TestIPFIXSchemaDrivenDataRecordKeepsTemplateWidth(t *testing.T) {
	cfg := testTFlowEncoderConfig("ipfix")
	cfg.TemplatedFlow.ObservationDomainID = 42
	enc := NewIPFIXEncoder(cfg)

	_, err := enc.Encode(&event.Event{
		Kind: "control",
		Control: &event.ControlMetadata{
			Type:   "schema",
			Stream: "flow_data",
		},
		Payload: event.AggregationSchema{
			Stream:         "flow_data",
			FieldNames:     []string{"src_addr", "dst_addr", "src_port", "dst_port", "proto", "bytes", "packets", "start_time_unix", "end_time_unix"},
			BaseTemplateID: 256,
		},
	})
	if err != nil {
		t.Fatalf("schema Encode returned error: %v", err)
	}

	evt := testTemplatedFlowEvent()
	delete(evt.Fields, "end_time_unix")
	evt.Fields["observation_domain_id"] = uint32(42)

	payloads, err := enc.Encode(evt)
	if err != nil {
		t.Fatalf("data Encode returned error: %v", err)
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	ctx := netflow.FlowContext{RouterKey: "test-router"}

	// Prime the decode-side template store with the same schema packet.
	templatePayloads, err := enc.encodeSchemaTemplates(enc.dataSchemas["flow_data"])
	if err != nil {
		t.Fatalf("encodeSchemaTemplates returned error: %v", err)
	}
	for _, payload := range templatePayloads {
		var templatePacket netflow.IPFIXPacket
		if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payload), store, ctx, nil, &templatePacket); err != nil {
			t.Fatalf("decode schema template payload: %v", err)
		}
	}

	var decoded netflow.IPFIXPacket
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), store, ctx, nil, &decoded); err != nil {
		t.Fatalf("decode ipfix data payload: %v", err)
	}
	dataSet := decoded.FlowSets[0].(netflow.DataFlowSet)
	if len(dataSet.Records[0].Values) != 11 {
		t.Fatalf("expected 11 values in dual-stack data record, got %d", len(dataSet.Records[0].Values))
	}
}

func TestIPFIXSchemaDrivenVariableLengthDataIsLengthPrefixed(t *testing.T) {
	cfg := testTFlowEncoderConfig("ipfix")
	cfg.TemplatedFlow.Data.Catalog["header_data"] = config.IPFIXFieldDefinition{ID: 315, Length: 0xffff, Type: "bytes"}
	enc := NewIPFIXEncoder(cfg)

	_, err := enc.Encode(&event.Event{
		Kind: "control",
		Control: &event.ControlMetadata{
			Type:   "schema",
			Stream: "flow_data",
		},
		Payload: event.AggregationSchema{
			Stream:         "flow_data",
			FieldNames:     []string{"header_data", "bytes"},
			BaseTemplateID: 256,
		},
	})
	if err != nil {
		t.Fatalf("schema Encode returned error: %v", err)
	}

	headerData := append([]byte{0x01}, bytes.Repeat([]byte{0xab}, 299)...)
	payloads, err := enc.Encode(&event.Event{
		ReceivedAt: testEventTime(),
		Stream:     "flow_data",
		Fields: map[string]any{
			"header_data": headerData,
			"bytes":       uint64(300),
		},
	})
	if err != nil {
		t.Fatalf("data Encode returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected one data payload, got %d", len(payloads))
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	ctx := netflow.FlowContext{RouterKey: "test-router"}
	templatePayloads, err := enc.encodeSchemaTemplates(enc.dataSchemas["flow_data"])
	if err != nil {
		t.Fatalf("encodeSchemaTemplates returned error: %v", err)
	}
	for _, payload := range templatePayloads {
		var templatePacket netflow.IPFIXPacket
		if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payload), store, ctx, nil, &templatePacket); err != nil {
			t.Fatalf("decode schema template payload: %v", err)
		}
	}

	var decoded netflow.IPFIXPacket
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), store, ctx, nil, &decoded); err != nil {
		t.Fatalf("decode ipfix data payload: %v", err)
	}
	dataSet := decoded.FlowSets[0].(netflow.DataFlowSet)
	if len(dataSet.Records) != 1 {
		t.Fatalf("expected one data record, got %d", len(dataSet.Records))
	}
	values := dataSet.Records[0].Values
	if len(values) != 2 {
		t.Fatalf("expected two values, got %d", len(values))
	}
	if got := values[0].Value.([]byte); !bytes.Equal(got, headerData) {
		t.Fatalf("expected decoded header_data length %d, got %d", len(headerData), len(got))
	}
	if got := values[1].Value.([]byte); !bytes.Equal(got, []byte{0, 0, 0, 0, 0, 0, 0x01, 0x2c}) {
		t.Fatalf("expected decoded bytes value 300, got %v", got)
	}
}

func TestIPFIXSchemaDrivenLayerAddressFieldsDefaultToDualStackFields(t *testing.T) {
	cfg := testTFlowEncoderConfig("ipfix")
	cfg.TemplatedFlow.Data.Catalog["ip_1_src_addr"] = config.IPFIXFieldDefinition{ID: 8, Length: 4, Type: "ipv4Address"}
	cfg.TemplatedFlow.Data.Catalog["ip_1_dst_addr"] = config.IPFIXFieldDefinition{ID: 12, Length: 4, Type: "ipv4Address"}
	cfg.TemplatedFlow.Data.Catalog["ip_2_src_addr"] = config.IPFIXFieldDefinition{ID: 8, Length: 4, Type: "ipv4Address"}
	cfg.TemplatedFlow.Data.Catalog["ip_2_dst_addr"] = config.IPFIXFieldDefinition{ID: 12, Length: 4, Type: "ipv4Address"}
	enc := NewIPFIXEncoder(cfg)

	templatePayloads, err := enc.Encode(&event.Event{
		Kind: "control",
		Control: &event.ControlMetadata{
			Type:   "schema",
			Stream: "flow_data",
		},
		Payload: event.AggregationSchema{
			Stream:         "flow_data",
			FieldNames:     []string{"ip_1_src_addr", "ip_1_dst_addr", "ip_2_src_addr", "ip_2_dst_addr"},
			BaseTemplateID: 300,
		},
	})
	if err != nil {
		t.Fatalf("schema Encode returned error: %v", err)
	}
	if len(templatePayloads) != 1 {
		t.Fatalf("expected one dual-stack template, got %d", len(templatePayloads))
	}

	evt := &event.Event{
		ReceivedAt: testEventTime(),
		Fields: map[string]any{
			"ip_1_src_addr": "203.0.113.1",
			"ip_1_dst_addr": "203.0.113.2",
			"ip_2_src_addr": "2001:db8::1",
			"ip_2_dst_addr": "2001:db8::2",
		},
	}
	template := enc.dataSchemas["flow_data"].templateForFields(evt.Fields)
	if template.TemplateId != 300 {
		t.Fatalf("expected single template id 300, got %d", template.TemplateId)
	}
	if len(template.Fields) != 8 {
		t.Fatalf("expected v4/v6 field pair per logical address, got %#v", template.Fields)
	}
	if template.Fields[0].Type != netflow.IPFIX_FIELD_sourceIPv4Address || template.Fields[1].Type != netflow.IPFIX_FIELD_sourceIPv6Address {
		t.Fatalf("expected first source layer to use IPv4/IPv6 fields, got %#v", template.Fields[:2])
	}
	if template.Fields[4].Type != netflow.IPFIX_FIELD_sourceIPv4Address || template.Fields[5].Type != netflow.IPFIX_FIELD_sourceIPv6Address {
		t.Fatalf("expected second source layer to use IPv4/IPv6 fields, got %#v", template.Fields[4:6])
	}
	if _, err := enc.Encode(evt); err != nil {
		t.Fatalf("data Encode returned error: %v", err)
	}
}

func TestIPFIXSchemaDrivenFixedFamilyEmitsSingleTemplate(t *testing.T) {
	cfg := testTFlowEncoderConfig("ipfix")
	enc := NewIPFIXEncoder(cfg)

	ipv4Templates, err := enc.Encode(&event.Event{
		Kind: "control",
		Control: &event.ControlMetadata{
			Type:   "schema",
			Stream: "flow_data_ipv4",
		},
		Payload: event.AggregationSchema{
			Stream: "flow_data_ipv4",
			Fields: []event.SchemaField{
				{Role: "key", Name: "src_addr", Value: "ip4"},
				{Role: "key", Name: "dst_addr", Value: "ip4"},
				{Role: "sum", Name: "bytes"},
			},
			FieldNames:     []string{"src_addr", "dst_addr", "bytes"},
			BaseTemplateID: 256,
		},
	})
	if err != nil {
		t.Fatalf("ipv4 schema Encode returned error: %v", err)
	}
	if len(ipv4Templates) != 1 {
		t.Fatalf("expected one ipv4 template, got %d", len(ipv4Templates))
	}

	ipv6Templates, err := enc.Encode(&event.Event{
		Kind: "control",
		Control: &event.ControlMetadata{
			Type:   "schema",
			Stream: "flow_data_ipv6",
		},
		Payload: event.AggregationSchema{
			Stream: "flow_data_ipv6",
			Fields: []event.SchemaField{
				{Role: "key", Name: "src_addr", Value: "ip6"},
				{Role: "key", Name: "dst_addr", Value: "ip6"},
				{Role: "sum", Name: "bytes"},
			},
			FieldNames:     []string{"src_addr", "dst_addr", "bytes"},
			BaseTemplateID: 258,
		},
	})
	if err != nil {
		t.Fatalf("ipv6 schema Encode returned error: %v", err)
	}
	if len(ipv6Templates) != 1 {
		t.Fatalf("expected one ipv6 template, got %d", len(ipv6Templates))
	}

	if template := enc.dataSchemas["flow_data_ipv4"].templates()[0]; template.TemplateId != 256 {
		t.Fatalf("expected ipv4 template id 256, got %d", template.TemplateId)
	} else if template.Fields[0].Type != netflow.IPFIX_FIELD_sourceIPv4Address || template.Fields[1].Type != netflow.IPFIX_FIELD_destinationIPv4Address {
		t.Fatalf("expected ipv4 template to use IPv4 source/destination fields, got %#v", template.Fields[:2])
	}
	if template := enc.dataSchemas["flow_data_ipv6"].templates()[0]; template.TemplateId != 258 {
		t.Fatalf("expected ipv6 template id 258, got %d", template.TemplateId)
	} else if template.Fields[0].Type != netflow.IPFIX_FIELD_sourceIPv6Address || template.Fields[1].Type != netflow.IPFIX_FIELD_destinationIPv6Address {
		t.Fatalf("expected ipv6 template to use IPv6 source/destination fields, got %#v", template.Fields[:2])
	}
}

func TestIPFIXSchemaFieldFamiliesDriveWireDefinitions(t *testing.T) {
	cfg := testTFlowEncoderConfig("ipfix")
	cfg.TemplatedFlow.Data.Catalog["nat_src_addr"] = config.IPFIXFieldDefinition{ID: netflow.IPFIX_FIELD_postNATSourceIPv4Address, Length: 4, Type: "ipv4Address"}
	enc := NewIPFIXEncoder(cfg)

	if _, err := enc.Encode(&event.Event{
		Kind: "control",
		Control: &event.ControlMetadata{
			Type:   "schema",
			Stream: "flow_data",
		},
		Payload: event.AggregationSchema{
			Stream: "flow_data",
			Fields: []event.SchemaField{
				{Role: "key", Name: "src_addr", Value: "ip4in6"},
				{Role: "current", Name: "nat_src_addr", Value: "ip4in6"},
				{Role: "sum", Name: "bytes"},
			},
			FieldNames:     []string{"src_addr", "nat_src_addr", "bytes"},
			BaseTemplateID: 300,
		},
	}); err != nil {
		t.Fatalf("schema Encode returned error: %v", err)
	}

	state := enc.dataSchemas["flow_data"]
	template := state.templates()[0]
	if template.Fields[0].Type != netflow.IPFIX_FIELD_sourceIPv6Address {
		t.Fatalf("expected src_addr:ip4in6 to use sourceIPv6Address, got %d", template.Fields[0].Type)
	}
	if template.Fields[1].Type != netflow.IPFIX_FIELD_postNATSourceIPv6Address {
		t.Fatalf("expected nat_src_addr:ip4in6 to use postNATSourceIPv6Address, got %d", template.Fields[1].Type)
	}

	record, err := buildTemplatedValuesFromSchemaFields(cfg.TemplatedFlow.Data, map[string]any{
		"src_addr":     "192.0.2.10",
		"nat_src_addr": "198.51.100.20",
		"bytes":        uint64(64),
	}, state.fields, templatedEncodingContext{})
	if err != nil {
		t.Fatalf("buildTemplatedValuesFromSchemaFields returned error: %v", err)
	}
	if got := record.Values[0].Value.([]byte); !bytes.Equal(got, netip.MustParseAddr("::ffff:192.0.2.10").AsSlice()) {
		t.Fatalf("expected src_addr to be IPv4-mapped IPv6, got %x", got)
	}
	if got := record.Values[1].Value.([]byte); !bytes.Equal(got, netip.MustParseAddr("::ffff:198.51.100.20").AsSlice()) {
		t.Fatalf("expected nat_src_addr to be IPv4-mapped IPv6, got %x", got)
	}
}

func TestIPFIXSchemaRejectsFamilyModifierOnNonAddressField(t *testing.T) {
	enc := NewIPFIXEncoder(testTFlowEncoderConfig("ipfix"))
	_, err := enc.Encode(&event.Event{
		Kind: "control",
		Control: &event.ControlMetadata{
			Type:   "schema",
			Stream: "flow_data",
		},
		Payload: event.AggregationSchema{
			Stream: "flow_data",
			Fields: []event.SchemaField{
				{Role: "sum", Name: "bytes", Value: "ip6"},
			},
			FieldNames:     []string{"bytes"},
			BaseTemplateID: 300,
		},
	})
	if err == nil {
		t.Fatalf("expected schema with non-address family modifier to fail")
	}
}

func TestIPFIXSchemaDrivenNATFieldsDefaultToDualStackFields(t *testing.T) {
	cfg := testTFlowEncoderConfig("ipfix")
	cfg.TemplatedFlow.Data.Catalog["nat_src_addr"] = config.IPFIXFieldDefinition{ID: netflow.IPFIX_FIELD_postNATSourceIPv4Address, Length: 4, Type: "ipv4Address"}
	cfg.TemplatedFlow.Data.Catalog["nat_dst_addr"] = config.IPFIXFieldDefinition{ID: netflow.IPFIX_FIELD_postNATDestinationIPv4Address, Length: 4, Type: "ipv4Address"}
	enc := NewIPFIXEncoder(cfg)

	payloads, err := enc.Encode(&event.Event{
		Kind: "control",
		Control: &event.ControlMetadata{
			Type:   "schema",
			Stream: "flow_data",
		},
		Payload: event.AggregationSchema{
			Stream:         "flow_data",
			FieldNames:     []string{"src_addr", "dst_addr", "nat_src_addr", "nat_dst_addr"},
			BaseTemplateID: 256,
		},
	})
	if err != nil {
		t.Fatalf("schema Encode returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected one NAT dual-stack template, got %d", len(payloads))
	}

	templates := enc.dataSchemas["flow_data"].templates()
	if len(templates) != 1 {
		t.Fatalf("expected one template, got %d", len(templates))
	}
	template := templates[0]
	if template.TemplateId != 256 || len(template.Fields) != 8 {
		t.Fatalf("expected template 256 with 8 address fields, got id=%d fields=%#v", template.TemplateId, template.Fields)
	}
	if template.Fields[4].Type != netflow.IPFIX_FIELD_postNATSourceIPv4Address || template.Fields[5].Type != netflow.IPFIX_FIELD_postNATSourceIPv6Address {
		t.Fatalf("expected NAT source to use post-NAT IPv4/IPv6 fields, got %#v", template.Fields[4:6])
	}
	if template.Fields[6].Type != netflow.IPFIX_FIELD_postNATDestinationIPv4Address || template.Fields[7].Type != netflow.IPFIX_FIELD_postNATDestinationIPv6Address {
		t.Fatalf("expected NAT destination to use post-NAT IPv4/IPv6 fields, got %#v", template.Fields[6:8])
	}
}

func TestIPFIXDefaultMPLSStackSectionUsesThreeByteField(t *testing.T) {
	cfg := testTFlowEncoderConfig("ipfix")
	cfg.TemplatedFlow.Data.Catalog["mpls_label_stack_section_1"] = config.IPFIXFieldDefinition{ID: 70, Length: 3, Type: "bytes"}
	def := cfg.TemplatedFlow.Data.Catalog["mpls_label_stack_section_1"]
	if def.ID != 70 || def.Length != 3 || def.Type != "bytes" {
		t.Fatalf("expected MPLS stack section IE 70 length 3 bytes, got %#v", def)
	}

	template, record, err := buildTemplatedDataRecordWithNames(
		cfg.TemplatedFlow.Data,
		map[string]any{"mpls_label_stack_section_1": []byte{0x00, 0x01, 0x31}},
		[]string{"mpls_label_stack_section_1"},
		256,
		templatedEncodingContext{},
	)
	if err != nil {
		t.Fatalf("buildTemplatedDataRecordWithNames returned error: %v", err)
	}
	if template.Fields[0].Type != 70 || template.Fields[0].Length != 3 {
		t.Fatalf("expected template field IE 70 length 3, got %#v", template.Fields[0])
	}
	if got, ok := record.Values[0].Value.([]byte); !ok || !bytes.Equal(got, []byte{0x00, 0x01, 0x31}) {
		t.Fatalf("expected three MPLS stack-section bytes, got %#v", got)
	}
}

func TestIPFIXSchemaFieldsUseEncoderCatalogForEnterpriseMapping(t *testing.T) {
	cfg := testTFlowEncoderConfig("ipfix")
	cfg.TemplatedFlow.ObservationDomainID = 42
	cfg.TemplatedFlow.Data.Catalog["tenant_id"] = config.IPFIXFieldDefinition{
		Name:             "tenantId",
		ID:               12345,
		PEN:              32473,
		Length:           4,
		Type:             "unsigned32",
		EnterpriseScoped: true,
	}
	enc := NewIPFIXEncoder(cfg)

	payloads, err := enc.Encode(&event.Event{
		Kind: "control",
		Control: &event.ControlMetadata{
			Type:   "schema",
			Stream: "flow_data",
		},
		Payload: event.AggregationSchema{
			Stream: "flow_data",
			Fields: []event.SchemaField{
				{Role: "current", Name: "tenant_id"},
			},
			FieldNames:     []string{"tenant_id"},
			BaseTemplateID: 300,
		},
	})
	if err != nil {
		t.Fatalf("schema Encode returned error: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("expected one schema payload, got %d", len(payloads))
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	var decoded netflow.IPFIXPacket
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), store, netflow.FlowContext{RouterKey: "test-router"}, nil, &decoded); err != nil {
		t.Fatalf("decode schema payload: %v", err)
	}
	templateSet := decoded.FlowSets[0].(netflow.TemplateFlowSet)
	field := templateSet.Records[0].Fields[0]
	if !field.PenProvided || field.Pen != 32473 || field.Type != 12345 || field.Length != 4 {
		t.Fatalf("expected enterprise field 12345/32473 length 4, got %#v", field)
	}
}

func TestIPFIXEncoderUsesDualStackInformationElementsForUnmodifiedAddresses(t *testing.T) {
	enc := NewIPFIXEncoder(testTFlowEncoderConfig("ipfix"))
	evt := testTemplatedFlowEvent()
	evt.Fields["src_addr"] = "2001:db8::10"
	evt.Fields["dst_addr"] = "2001:db8::20"

	payloads, err := enc.Encode(evt)
	if err != nil {
		t.Fatalf("Encode returned error: %v", err)
	}

	store := templates.NewTemplateFlowStore()
	store.Start()
	var decoded netflow.IPFIXPacket
	if err := netflow.DecodeMessageVersion(bytes.NewBuffer(payloads[0]), store, netflow.FlowContext{RouterKey: "test-router"}, nil, &decoded); err != nil {
		t.Fatalf("decode ipfix payload: %v", err)
	}

	templateSet := decoded.FlowSets[0].(netflow.TemplateFlowSet)
	if templateSet.Records[0].Fields[0].Type != netflow.IPFIX_FIELD_sourceIPv4Address {
		t.Fatalf("expected IPv4 src IE, got %d", templateSet.Records[0].Fields[0].Type)
	}
	if templateSet.Records[0].Fields[1].Type != netflow.IPFIX_FIELD_sourceIPv6Address {
		t.Fatalf("expected IPv6 src IE, got %d", templateSet.Records[0].Fields[1].Type)
	}
	dataSet := decoded.FlowSets[1].(netflow.DataFlowSet)
	values := dataSet.Records[0].Values
	if got := values[0].Value.([]byte); !bytes.Equal(got, make([]byte, 4)) {
		t.Fatalf("expected IPv4 source slot to be zero-filled, got %x", got)
	}
	if got := values[1].Value.([]byte); !bytes.Equal(got, netip.MustParseAddr("2001:db8::10").AsSlice()) {
		t.Fatalf("expected IPv6 source slot to contain address, got %x", got)
	}
}

func TestEncodeIPFIXBooleanValue(t *testing.T) {
	def := config.IPFIXFieldDefinition{ID: 388, Length: 1, Type: "boolean"}
	encoded, err := encodeIPFIXValue(def, true)
	if err != nil {
		t.Fatalf("encodeIPFIXValue returned error: %v", err)
	}
	if !bytes.Equal(encoded, []byte{1}) {
		t.Fatalf("expected true boolean to encode as 1, got %x", encoded)
	}

	encoded, err = encodeIPFIXValue(def, false)
	if err != nil {
		t.Fatalf("encodeIPFIXValue returned error: %v", err)
	}
	if !bytes.Equal(encoded, []byte{0}) {
		t.Fatalf("expected false boolean to encode as 0, got %x", encoded)
	}
}

func TestAggregatorReturnsErrorForPacketsMissingConfiguredKeys(t *testing.T) {
	agg, err := aggregate.New(config.AggregatorConfig{
		KeyFields: []string{"src_addr", "dst_addr"},
	})
	if err != nil {
		t.Fatalf("New aggregator returned error: %v", err)
	}

	events, err := agg.Process(&event.Event{
		Fields: map[string]any{
			"bytes": int64(64),
		},
	})
	if err == nil || !strings.Contains(err.Error(), `missing aggregation key field "src_addr"`) {
		t.Fatalf("expected missing key error, got events=%d err=%v", len(events), err)
	}
}

func testSFlowEvent(agentIP string) *event.Event {
	return &event.Event{
		Fields: map[string]any{
			"agent_ip":        "192.0.2.1",
			"protocol":        uint32(1),
			"frame_length":    uint32(60),
			"original_length": uint32(60),
			"header_data":     []byte{0, 1, 2, 3},
		},
		SFlow: &event.SFlowMetadata{
			AgentIP: agentIP,
		},
	}
}

func decodeSFlowPacket(t *testing.T, payload []byte) *sflow.Packet {
	t.Helper()
	packet := &sflow.Packet{}
	if err := sflow.DecodeMessageVersion(bytes.NewBuffer(payload), packet); err != nil {
		t.Fatalf("decode sflow payload: %v", err)
	}
	return packet
}

func mustDecodeHex(t *testing.T, value string) []byte {
	t.Helper()
	data, err := hex.DecodeString(value)
	if err != nil {
		t.Fatalf("decode hex: %v", err)
	}
	return data
}

func decodeDelimitedFlowMessage(t *testing.T, payload []byte) *flowpb.FlowMessage {
	t.Helper()
	size, n := protowire.ConsumeVarint(payload)
	if n < 0 {
		t.Fatalf("failed to decode protobuf length prefix")
	}
	msg := &flowpb.FlowMessage{}
	if err := proto.Unmarshal(payload[n:n+int(size)], msg); err != nil {
		t.Fatalf("unmarshal flow message: %v", err)
	}
	return msg
}

func decodeFlowMessage(t *testing.T, payload []byte) *flowpb.FlowMessage {
	t.Helper()
	msg := &flowpb.FlowMessage{}
	if err := proto.Unmarshal(payload, msg); err != nil {
		t.Fatalf("unmarshal flow message: %v", err)
	}
	return msg
}

func decodeProtobufExtraFields(t *testing.T, payload []byte) map[string]any {
	t.Helper()
	extras := map[string]any{}
	for len(payload) > 0 {
		num, typ, n := protowire.ConsumeTag(payload)
		if n < 0 {
			t.Fatalf("consume top-level tag: %v", protowire.ParseError(n))
		}
		payload = payload[n:]
		if num != 1000 {
			n = protowire.ConsumeFieldValue(num, typ, payload)
			if n < 0 {
				t.Fatalf("consume top-level field %d: %v", num, protowire.ParseError(n))
			}
			payload = payload[n:]
			continue
		}
		if typ != protowire.BytesType {
			t.Fatalf("expected extra field bytes type, got %v", typ)
		}
		raw, n := protowire.ConsumeBytes(payload)
		if n < 0 {
			t.Fatalf("consume extra field message: %v", protowire.ParseError(n))
		}
		payload = payload[n:]
		key, value := decodeProtobufExtraField(t, raw)
		extras[key] = value
	}
	return extras
}

func decodeProtobufExtraField(t *testing.T, payload []byte) (string, any) {
	t.Helper()
	var key string
	var value any
	for len(payload) > 0 {
		num, typ, n := protowire.ConsumeTag(payload)
		if n < 0 {
			t.Fatalf("consume extra tag: %v", protowire.ParseError(n))
		}
		payload = payload[n:]
		switch num {
		case 1:
			if typ != protowire.BytesType {
				t.Fatalf("expected extra key bytes type, got %v", typ)
			}
			key, n = protowire.ConsumeString(payload)
		case 2:
			if typ != protowire.BytesType {
				t.Fatalf("expected extra string bytes type, got %v", typ)
			}
			value, n = protowire.ConsumeString(payload)
		case 3:
			if typ != protowire.VarintType {
				t.Fatalf("expected extra uint64 varint type, got %v", typ)
			}
			value, n = protowire.ConsumeVarint(payload)
		case 4:
			if typ != protowire.VarintType {
				t.Fatalf("expected extra int64 varint type, got %v", typ)
			}
			var raw uint64
			raw, n = protowire.ConsumeVarint(payload)
			value = protowire.DecodeZigZag(raw)
		case 5:
			if typ != protowire.VarintType {
				t.Fatalf("expected extra bool varint type, got %v", typ)
			}
			var raw uint64
			raw, n = protowire.ConsumeVarint(payload)
			value = raw != 0
		case 6:
			if typ != protowire.BytesType {
				t.Fatalf("expected extra bytes type, got %v", typ)
			}
			value, n = protowire.ConsumeBytes(payload)
		case 7:
			if typ != protowire.Fixed64Type {
				t.Fatalf("expected extra double fixed64 type, got %v", typ)
			}
			var raw uint64
			raw, n = protowire.ConsumeFixed64(payload)
			value = math.Float64frombits(raw)
		case 8:
			if typ != protowire.BytesType {
				t.Fatalf("expected extra JSON bytes type, got %v", typ)
			}
			value, n = protowire.ConsumeString(payload)
		default:
			n = protowire.ConsumeFieldValue(num, typ, payload)
		}
		if n < 0 {
			t.Fatalf("consume extra field %d: %v", num, protowire.ParseError(n))
		}
		payload = payload[n:]
	}
	if key == "" {
		t.Fatalf("decoded extra field without key")
	}
	return key, value
}

func testBoolPtr(v bool) *bool {
	return &v
}

func assertFlowDirectionTemplateAndValue(t *testing.T, flowSets []interface{}, fieldType uint16) {
	t.Helper()
	if len(flowSets) != 2 {
		t.Fatalf("expected template and data flow sets, got %d", len(flowSets))
	}
	templateSet, ok := flowSets[0].(netflow.TemplateFlowSet)
	if !ok {
		t.Fatalf("expected first flow set to be TemplateFlowSet, got %T", flowSets[0])
	}
	if len(templateSet.Records) != 1 || len(templateSet.Records[0].Fields) != 1 {
		t.Fatalf("expected one-field template, got %#v", templateSet.Records)
	}
	field := templateSet.Records[0].Fields[0]
	if field.Type != fieldType || field.Length != 1 {
		t.Fatalf("expected flow direction field type=%d length=1, got type=%d length=%d", fieldType, field.Type, field.Length)
	}
	dataSet, ok := flowSets[1].(netflow.DataFlowSet)
	if !ok {
		t.Fatalf("expected second flow set to be DataFlowSet, got %T", flowSets[1])
	}
	if len(dataSet.Records) < 1 || len(dataSet.Records[0].Values) != 1 {
		t.Fatalf("expected first flow direction value, got %#v", dataSet.Records)
	}
	if got := dataSet.Records[0].Values[0].Value.([]byte); !bytes.Equal(got, []byte{1}) {
		t.Fatalf("expected flow direction value 1, got %v", got)
	}
}

func testTFlowEncoderConfig(typ string) config.EncoderConfig {
	return config.EncoderConfig{
		Type: typ,
		TemplatedFlow: config.TemplatedFlowConfig{
			OptionsTemplateBaseID: 1024,
			Data: config.TemplatedFlowDataConfig{
				Select: []string{"src_addr", "dst_addr", "src_port", "dst_port", "proto", "bytes", "packets"},
				Catalog: map[string]config.IPFIXFieldDefinition{
					"src_addr":        {ID: 8, Length: 4, Type: "ipv4Address"},
					"dst_addr":        {ID: 12, Length: 4, Type: "ipv4Address"},
					"src_port":        {ID: 7, Length: 2, Type: "unsigned16"},
					"dst_port":        {ID: 11, Length: 2, Type: "unsigned16"},
					"proto":           {ID: 4, Length: 1, Type: "unsigned8"},
					"bytes":           {ID: 1, Length: 8, Type: "unsigned64"},
					"packets":         {ID: 2, Length: 8, Type: "unsigned64"},
					"start_time_unix": {ID: 152, Length: 8, Type: "unsigned64"},
					"end_time_unix":   {ID: 153, Length: 8, Type: "unsigned64"},
				},
			},
		},
	}
}

func testTemplatedFlowEvent() *event.Event {
	return &event.Event{
		ReceivedAt: testEventTime(),
		Fields: map[string]any{
			"source_id":       uint32(42),
			"src_addr":        "192.0.2.10",
			"dst_addr":        "192.0.2.20",
			"src_port":        uint32(1234),
			"dst_port":        uint32(4321),
			"proto":           uint32(17),
			"bytes":           int64(321),
			"packets":         int64(7),
			"start_time_unix": int64(1_700_000_000_100),
			"end_time_unix":   int64(1_700_000_000_900),
		},
	}
}

func testEventTime() time.Time {
	return time.Unix(1_700_000_001, 0).UTC()
}
