package protoproducer

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProcessEthernet(t *testing.T) {
	dataStr := "005300000001" + // src mac
		"005300000002" + // dst mac
		"86dd" // etype
	data, _ := hex.DecodeString(dataStr)
	var flowMessage ProtoProducerMessage
	_, err := ParseEthernet(&flowMessage, data, ParseConfig{})
	assert.NoError(t, err)

	b, _ := json.Marshal(&flowMessage.FlowMessage)
	t.Log(string(b))

	assert.Equal(t, uint32(0x86dd), flowMessage.Etype)
}

func TestProcessDot1Q(t *testing.T) {
	dataStr := "00140800"
	data, _ := hex.DecodeString(dataStr)
	var flowMessage ProtoProducerMessage
	_, err := Parse8021Q(&flowMessage, data, ParseConfig{})
	assert.NoError(t, err)

	b, _ := json.Marshal(&flowMessage.FlowMessage)
	t.Log(string(b))

	assert.Equal(t, uint32(20), flowMessage.VlanId)
	assert.Equal(t, uint32(0x0800), flowMessage.Etype)
}

func TestProcessMPLS(t *testing.T) {
	dataStr := "000120ff" + // label 1
		"000101ff" // label 2
	data, _ := hex.DecodeString(dataStr)
	var flowMessage ProtoProducerMessage
	_, err := ParseMPLS(&flowMessage, data, ParseConfig{})
	assert.NoError(t, err)

	b, _ := json.Marshal(&flowMessage.FlowMessage)
	t.Log(string(b))

	assert.Equal(t, []uint32{18, 16}, flowMessage.MplsLabel)
	assert.Equal(t, []uint32{255, 255}, flowMessage.MplsTtl)
	//assert.Equal(t, uint32(0x800), flowMessage.Etype) // tested with next byte in whole packet
}

func TestProcessIPv4(t *testing.T) {
	dataStr := "45000064" +
		"abab" + // id
		"0000ff01" + // flag, ttl, proto
		"aaaa" + // csum
		"0a000001" + // src
		"0a000002" // dst
	data, _ := hex.DecodeString(dataStr)
	var flowMessage ProtoProducerMessage
	_, err := ParseIPv4(&flowMessage, data, ParseConfig{})
	assert.NoError(t, err)

	b, _ := json.Marshal(&flowMessage.FlowMessage)
	t.Log(string(b))

	assert.Equal(t, []byte{10, 0, 0, 1}, flowMessage.SrcAddr)
	assert.Equal(t, []byte{10, 0, 0, 2}, flowMessage.DstAddr)
	assert.Equal(t, uint32(0xabab), flowMessage.FragmentId)
	assert.Equal(t, uint32(0xff), flowMessage.IpTtl)
	assert.Equal(t, uint32(1), flowMessage.Proto)
}

func TestProcessIPv6(t *testing.T) {
	dataStr := "6001010104d83a40" + // ipv6
		"fd010000000000000000000000000001" + // src
		"fd010000000000000000000000000002" // dst
	data, _ := hex.DecodeString(dataStr)
	var flowMessage ProtoProducerMessage
	_, err := ParseIPv6(&flowMessage, data, ParseConfig{})
	assert.NoError(t, err)

	b, _ := json.Marshal(&flowMessage.FlowMessage)
	t.Log(string(b))

	assert.Equal(t, []byte{0xfd, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x01}, flowMessage.SrcAddr)
	assert.Equal(t, []byte{0xfd, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x02}, flowMessage.DstAddr)
	assert.Equal(t, uint32(0x40), flowMessage.IpTtl)
	assert.Equal(t, uint32(0x3a), flowMessage.Proto)
	assert.Equal(t, uint32(0x010101), flowMessage.Ipv6FlowLabel)
}

func TestProcessIPv6HeaderFragment(t *testing.T) {
	dataStr := "3a000001a7882ea9"

	data, _ := hex.DecodeString(dataStr)
	var flowMessage ProtoProducerMessage
	_, err := ParseIPv6HeaderFragment(&flowMessage, data, ParseConfig{})
	assert.NoError(t, err)

	b, _ := json.Marshal(&flowMessage.FlowMessage)
	t.Log(string(b))

	assert.Equal(t, uint32(2810719913), flowMessage.FragmentId)
	assert.Equal(t, uint32(0), flowMessage.FragmentOffset)
}

func TestProcessIPv6HeaderRouting(t *testing.T) {
	dataStr := "29060401020300102001baba0002e00200000000000000002001baba0001000000000000000000002001baba0003e0070000000000000000"

	data, _ := hex.DecodeString(dataStr)
	var flowMessage ProtoProducerMessage
	_, err := ParseIPv6HeaderRouting(&flowMessage, data, ParseConfig{})
	assert.NoError(t, err)

	b, _ := json.Marshal(&flowMessage.FlowMessage)
	t.Log(string(b))
}

func TestProcessPacketIPv4Options(t *testing.T) {
	dataStr := "005300000001" + // src mac
		"005300000002" + // dst mac
		"0800" + // etype

		"46000038" + // ipv4, ihl 6
		"abab" + // id
		"0000ff06" + // flag, ttl, proto
		"aaaa" + // csum
		"0a000001" + // src
		"0a000002" + // dst
		"01010101" + // options: NOP NOP NOP NOP

		// tcp
		"c350" + "01bb" + // ports
		"00000001" + "00000002" + // seq, ack
		"5018" + // data offset 5, flags PSH|ACK
		"ffff" + "0000" + "0000" + // window, csum, urgent

		"deadbeef" // payload

	data, err := hex.DecodeString(dataStr)
	require.NoError(t, err)

	var flowMessage ProtoProducerMessage
	require.NoError(t, ParsePacket(&flowMessage, data, nil, nil))

	b, _ := json.Marshal(&flowMessage.FlowMessage)
	t.Log(string(b))

	assert.Equal(t, []uint32{14, 24, 20}, flowMessage.LayerSize)
	assert.Equal(t, uint32(50000), flowMessage.SrcPort)
	assert.Equal(t, uint32(443), flowMessage.DstPort)
	assert.Equal(t, uint32(0x18), flowMessage.TcpFlags)
}

func TestProcessPacketTCPLayerSize(t *testing.T) {
	dataStr := "005300000001" + // src mac
		"005300000002" + // dst mac
		"0800" + // etype

		"45000064" + // ipv4
		"abab" + // id
		"0000ff06" + // flag, ttl, proto
		"aaaa" + // csum
		"0a000001" + // src
		"0a000002" + // dst

		// tcp
		"c350" + "01bb" + // ports
		"00000001" + "00000002" + // seq, ack
		"8018" + // data offset 8, flags PSH|ACK
		"ffff" + "0000" + "0000" + // window, csum, urgent
		"0101080a" + "00000001" + "00000002" + // NOP NOP timestamps

		"deadbeef" // payload

	data, err := hex.DecodeString(dataStr)
	require.NoError(t, err)

	var payload []byte
	pe := NewBaseParserEnvironment()
	require.NoError(t, pe.RegisterPort("tcp", PortDirDst, 443, ParserInfo{
		Parser: func(flowMessage *ProtoProducerMessage, data []byte, pc ParseConfig) (res ParseResult, err error) {
			payload = data
			flowMessage.AddLayer("Custom")
			res.Size = len(data)
			return res, err
		},
	}))

	var flowMessage ProtoProducerMessage
	require.NoError(t, ParsePacket(&flowMessage, data, nil, pe))

	assert.Equal(t, []uint32{14, 20, 32, 4}, flowMessage.LayerSize)
	assert.Equal(t, []byte{0xde, 0xad, 0xbe, 0xef}, payload)
	assert.Equal(t, uint32(0x18), flowMessage.TcpFlags)
}

func TestProcessICMP(t *testing.T) {
	dataStr := "01018cf7000627c4"

	data, _ := hex.DecodeString(dataStr)
	var flowMessage ProtoProducerMessage
	_, err := ParseICMP(&flowMessage, data, ParseConfig{})
	assert.NoError(t, err)

	b, _ := json.Marshal(&flowMessage.FlowMessage)
	t.Log(string(b))

	assert.Equal(t, uint32(1), flowMessage.IcmpType)
	assert.Equal(t, uint32(1), flowMessage.IcmpCode)
}

func TestProcessICMPv6(t *testing.T) {
	dataStr := "8080f96508a4"

	data, _ := hex.DecodeString(dataStr)
	var flowMessage ProtoProducerMessage
	_, err := ParseICMPv6(&flowMessage, data, ParseConfig{})
	assert.NoError(t, err)

	b, _ := json.Marshal(&flowMessage.FlowMessage)
	t.Log(string(b))

	assert.Equal(t, uint32(128), flowMessage.IcmpType)
	assert.Equal(t, uint32(128), flowMessage.IcmpCode)
}

func TestProcessPacketBase(t *testing.T) {
	dataStr := "005300000001" + // src mac
		"005300000002" + // dst mac
		"8100" + // etype
		"00008847" + // 8021q
		"000120ff" + // mpls label 1
		"000101ff" + // mpls label 2
		"6000000004d83a40" + // ipv6
		"fd010000000000000000000000000001" + // src
		"fd010000000000000000000000000002" + // dst
		"8000f96508a4" // icmpv6

	data, _ := hex.DecodeString(dataStr)
	var flowMessage ProtoProducerMessage

	err := ParsePacket(&flowMessage, data, nil, nil)
	assert.NoError(t, err)

	b, _ := json.Marshal(&flowMessage.FlowMessage)
	t.Log(string(b))

	layers := []uint32{0, 6, 5, 2, 8}
	assert.Equal(t, len(layers), len(flowMessage.LayerStack))

	for i, layer := range layers {
		assert.Equal(t, layer, uint32(flowMessage.LayerStack[i]))
	}

	assert.Equal(t, uint32(0x86dd), flowMessage.Etype)
	assert.Equal(t, uint32(128), flowMessage.IcmpType)
	assert.Equal(t, uint32(0), flowMessage.IcmpCode)

}

func TestProcessPacketGRE(t *testing.T) {
	outer := "005300000001" + // src mac
		"005300000002" + // dst mac
		"86dd" + // etype

		"6000000004d82f40" + // ipv6
		"fd010000000000000000000000000001" + // src
		"fd010000000000000000000000000002" // dst

	inner := "45000064" + // ipv4
		"abab" + // id
		"0000ff01" + // flag, ttl, proto
		"aaaa" + // csum
		"0a000001" + // src
		"0a000002" + // dst

		"01018cf7000627c4" // icmp

	for _, tc := range []struct {
		name string
		gre  string
		size uint32
	}{
		{"no flags", "00000800", 4},
		{"key", "20000800" + "00007ecd", 8},
		{"checksum, key, sequence", "b0000800" + "c3fe0000" + "00007ecd" + "00000001", 16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, _ := hex.DecodeString(outer + tc.gre + inner)
			var flowMessage ProtoProducerMessage
			err := ParsePacket(&flowMessage, data, nil, nil)
			assert.NoError(t, err)

			b, _ := json.Marshal(&flowMessage.FlowMessage)
			t.Log(string(b))

			layers := make([]uint32, len(flowMessage.LayerStack))
			for i, layer := range flowMessage.LayerStack {
				layers[i] = uint32(layer)
			}
			assert.Equal(t, []uint32{0, 2, 9, 1, 7}, layers) // Ethernet, IPv6, GRE, IPv4, ICMP
			assert.Equal(t, []uint32{14, 40, tc.size, 20, 8}, flowMessage.LayerSize)

			assert.Equal(t, uint32(0x86dd), flowMessage.Etype)
			assert.Equal(t, uint32(47), flowMessage.Proto)
			assert.Equal(t, uint32(1), flowMessage.IcmpType)
			assert.Equal(t, uint32(1), flowMessage.IcmpCode)
			// todo: check addresses
		})
	}
}

type testProtoProducerMessage struct {
	ProtoProducerMessage
	t *testing.T
}

func (m *testProtoProducerMessage) MapCustom(key string, v []byte, cfg MappableField) error {
	m.t.Log("mapping", key, v)
	mc := MapConfigBase{
		Endianness: BigEndian,
		ProtoIndex: 999,
		ProtoType:  ProtoVarint,
		ProtoArray: false,
	}
	return m.ProtoProducerMessage.MapCustom(key, v, &mc)
}

func TestProcessPacketMapping(t *testing.T) {
	dataStr := "005300000001" + // src mac
		"005300000002" + // dst mac
		"0800" + // etype

		"45000064" + // ipv4
		"abab" + // id
		"0000ff11" + // flag, ttl, proto
		"aaaa" + // csum
		"0a000001" + // src
		"0a000002" + // dst

		// udp
		"ff00" + // src port
		"0035" + // dst port
		"0010" + // length
		"ffff" + // csum

		"0000000000000000" // payload

	config := SFlowProducerConfig{
		Mapping: []SFlowMapField{
			SFlowMapField{
				Layer:  "udp",
				Offset: 48,
				Length: 16,

				Destination: "csum",
			},
		},
	}
	configm := mapFieldsSFlow(config.Mapping)

	data, _ := hex.DecodeString(dataStr)
	flowMessage := testProtoProducerMessage{
		t: t,
	}

	err := ParsePacket(&flowMessage, data, configm, nil)
	assert.NoError(t, err)

	b, _ := json.Marshal(&flowMessage.FlowMessage)
	t.Log(string(b))
}

func TestProcessPacketMappingEncap(t *testing.T) {
	dataStr := "005300000001" + // src mac
		"005300000002" + // dst mac
		"86dd" + // etype

		"6001010104d82b40" + // ipv6
		"fd010000000000000000000000000001" + // src
		"fd010000000000000000000000000002" + // dst

		"04060401020300102001baba0002e00200000000000000002001baba0001000000000000000000002001baba0003e0070000000000000000" + // srv6

		"45000064" + // ipv4
		"abab" + // id
		"0000ff11" + // flag, ttl, proto
		"aaaa" + // csum
		"0a000001" + // src
		"0a000002" + // dst

		// udp
		"ff00" + // src port
		"0035" + // dst port
		"0010" + // length
		"ffff" + // csum

		"0000000000000000" // payload

	config := ProducerConfig{
		Formatter: FormatterConfig{
			Render: map[string]RendererID{
				"src_ip_encap": RendererIP,
				"dst_ip_encap": RendererIP,
			},
			Fields: []string{
				"src_ip_encap",
				"dst_ip_encap",
			},
			Protobuf: []ProtobufFormatterConfig{
				ProtobufFormatterConfig{
					Name:  "src_ip_encap",
					Index: 998,
					Type:  "string",
					Array: true,
				},
				ProtobufFormatterConfig{
					Name:  "dst_ip_encap",
					Index: 999,
					Type:  "string",
					Array: true,
				},
			},
		},
		SFlow: SFlowProducerConfig{
			Mapping: []SFlowMapField{
				SFlowMapField{
					Layer:        "ipv6",
					Offset:       64,
					Length:       128,
					Encapsulated: true,

					Destination: "src_ip_encap",
				},
				SFlowMapField{
					Layer:        "ipv6",
					Offset:       192,
					Length:       128,
					Encapsulated: true,

					Destination: "dst_ip_encap",
				},

				SFlowMapField{
					Layer:        "ipv4",
					Offset:       96,
					Length:       32,
					Encapsulated: true,

					Destination: "src_ip_encap",
				},
				SFlowMapField{
					Layer:        "ipv4",
					Offset:       128,
					Length:       32,
					Encapsulated: true,

					Destination: "dst_ip_encap",
				},
			},
		},
	}
	configm, _ := config.Compile()

	data, _ := hex.DecodeString(dataStr)
	var flowMessage ProtoProducerMessage
	flowMessage.formatter = configm.GetFormatter()

	err := configm.GetPacketMapper().ParsePacket(&flowMessage, data)
	assert.NoError(t, err)

	b, _ := json.Marshal(&flowMessage.FlowMessage)
	t.Log(string(b))

	flowMessage.skipDelimiter = true
	b, _ = flowMessage.MarshalBinary()
	t.Log(base64.StdEncoding.EncodeToString(b))

	b, _ = flowMessage.MarshalJSON()
	t.Log(string(b))
}

func TestProcessPacketMappingPort(t *testing.T) {
	dataStr := "005300000001" + // src mac
		"005300000002" + // dst mac
		"0800" + // etype

		"45000064" + // ipv4
		"abab" + // id
		"0000ff11" + // flag, ttl, proto
		"aaaa" + // csum
		"0a000001" + // src
		"0a000002" + // dst

		// udp
		"ff00" + // src port
		"0035" + // dst port
		"0015" + // length
		"ffff" + // csum

		"02a901000001000000000000146578616d706c6503636f6d0000010001" // dns packet

	data, _ := hex.DecodeString(dataStr)
	var flowMessage ProtoProducerMessage

	var domain []byte

	pe := NewBaseParserEnvironment()

	require.NoError(t, pe.RegisterPort("udp", PortDirDst, 53, ParserInfo{
		Parser: func(flowMessage *ProtoProducerMessage, data []byte, pc ParseConfig) (res ParseResult, err error) {
			domain = data[13 : 13+11]
			flowMessage.AddLayer("Custom")
			t.Log("read DNS packet", string(domain))
			res.Size = len(data)
			return res, err
		},
	}))

	err := ParsePacket(&flowMessage, data, nil, pe)
	assert.NoError(t, err)

	assert.Equal(t, []byte{0x65, 0x78, 0x61, 0x6D, 0x70, 0x6C, 0x65, 0x03, 0x63, 0x6F, 0x6D}, domain)
	assert.Equal(t, 4, len(flowMessage.LayerSize))
	assert.Equal(t, uint32(29), flowMessage.LayerSize[3])
}

func TestProcessPacketMappingGeneve(t *testing.T) {
	dataStr := "005300000001" + // src mac
		"005300000002" + // dst mac
		"0800" + // etype

		"45000064" + // ipv4
		"abab" + // id
		"0000ff11" + // flag, ttl, proto
		"aaaa" + // csum
		"0a000001" + // src
		"0a000002" + // dst

		// udp
		"ff00" + // src port
		"17c1" + // dst port
		"0015" + // length
		"ffff" + // csum

		"0240655800000a00000080010000000c" + // geneve

		"005300000001" + // src mac
		"005300000002" + // dst mac
		"0800" + // etype

		"45000064" + // ipv4
		"abab" + // id
		"0000ff01" + // flag, ttl, proto
		"aaaa" + // csum
		"0a000001" + // src
		"0a000002" + // dst

		"01018cf7000627c4" // icmp

	data, err := hex.DecodeString(dataStr)
	require.NoError(t, err)

	config := ProducerConfig{SFlow: SFlowProducerConfig{
		Ports: []SFlowProtocolParse{{Proto: "udp", Dir: PortDirBoth, Port: 6081, Parser: "geneve"}},
	}}
	compiled, err := config.Compile()
	require.NoError(t, err)

	var flowMessage ProtoProducerMessage
	require.NoError(t, compiled.GetPacketMapper().ParsePacket(&flowMessage, data))

	layers := []uint32{0, 1, 4, 12, 0, 1, 7}
	require.Len(t, flowMessage.LayerStack, len(layers))

	for i, layer := range layers {
		assert.Equal(t, layer, uint32(flowMessage.LayerStack[i]))
	}
}
