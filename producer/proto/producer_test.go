package protoproducer

import (
	"encoding/binary"
	"math"
	"testing"

	"github.com/netsampler/goflow2/v3/decoders/netflow"
	"github.com/netsampler/goflow2/v3/decoders/sflow"
	"github.com/netsampler/goflow2/v3/utils/store/samplingrate"
	"github.com/stretchr/testify/assert"
)

func TestSamplingRateFieldWidth(t *testing.T) {
	for _, value := range [][]byte{{0, 100}, {0, 0, 0, 100}} {
		field := netflow.DataField{Type: netflow.NFV9_FIELD_FLOW_SAMPLER_RANDOM_INTERVAL, Value: value}
		record := netflow.OptionsDataRecord{OptionsValues: []netflow.DataField{field}}
		options := netflow.OptionsDataFlowSet{Records: []netflow.OptionsDataRecord{record}}
		rate, found, err := SearchNetFlowOptionDataSets([]netflow.OptionsDataFlowSet{options})
		if err != nil {
			t.Fatalf("field 50 (%x): %v", value, err)
		}
		if !found || rate != 100 {
			t.Errorf("field 50 (%x): got rate %d, found %t; want 100, true", value, rate, found)
		}
	}
}

func TestProcessMessageNetFlow(t *testing.T) {
	records := []netflow.DataRecord{
		netflow.DataRecord{
			Values: []netflow.DataField{
				netflow.DataField{
					Type:  netflow.NFV9_FIELD_IPV4_SRC_ADDR,
					Value: []byte{10, 0, 0, 1},
				},
				netflow.DataField{
					Type: netflow.NFV9_FIELD_FIRST_SWITCHED,
					// 218432176
					Value: []byte{0x0d, 0x05, 0x02, 0xb0},
				},
				netflow.DataField{
					Type: netflow.NFV9_FIELD_LAST_SWITCHED,
					// 218432192
					Value: []byte{0x0d, 0x05, 0x02, 0xc0},
				},
				netflow.DataField{
					Type: netflow.NFV9_FIELD_MPLS_LABEL_1,
					// 24041
					Value: []byte{0x05, 0xde, 0x94},
				},
				netflow.DataField{
					Type: netflow.NFV9_FIELD_MPLS_LABEL_2,
					// 211992
					Value: []byte{0x33, 0xc1, 0x85},
				},
				netflow.DataField{
					Type: netflow.NFV9_FIELD_MPLS_LABEL_3,
					// 48675
					Value: []byte{0x0b, 0xe2, 0x35},
				},
			},
		},
	}
	dfs := []interface{}{
		netflow.DataFlowSet{
			Records: records,
		},
	}

	pktnf9 := netflow.NFv9Packet{
		SystemUptime: 218432000,
		UnixSeconds:  1705732882,
		FlowSets:     dfs,
	}
	testsr := samplingrate.NewSamplingRateFlowStore()
	ctx := netflow.FlowContext{RouterKey: "router1"}
	_ = testsr.Set(ctx, 9, 0, 1)
	msgs, err := ProcessMessageNetFlowV9Config(&pktnf9, ctx, testsr, nil)
	if assert.Nil(t, err) && assert.Len(t, msgs, 1) {
		msg, ok := msgs[0].(*ProtoProducerMessage)
		if assert.True(t, ok) {
			assert.Equal(t, uint64(1), msg.SamplingRate)
			assert.Equal(t, uint64(1705732882176*1e6), msg.TimeFlowStartNs)
			assert.Equal(t, uint64(1705732882192*1e6), msg.TimeFlowEndNs)
			assert.Equal(t, []uint32{24041, 211992, 48675}, msg.MplsLabel)
		}
	}

	pktipfix := netflow.IPFIXPacket{
		FlowSets: dfs,
	}
	_ = testsr.Set(ctx, 10, 0, 1)
	_, err = ProcessMessageIPFIXConfig(&pktipfix, ctx, testsr, nil)
	assert.Nil(t, err)
}

func TestProcessMessageIPFIXUsesEachSelector(t *testing.T) {
	var data netflow.DataFlowSet
	var options netflow.OptionsDataFlowSet
	for _, entry := range []struct {
		id   byte
		rate float64
	}{{8, 256}, {7, 64}} {
		selector := netflow.DataField{Type: netflow.IPFIX_FIELD_selectorId, Value: []byte{entry.id}}
		data.Records = append(data.Records, netflow.DataRecord{Values: []netflow.DataField{selector}})
		options.Records = append(options.Records, netflow.OptionsDataRecord{
			ScopesValues: []netflow.DataField{selector},
			OptionsValues: []netflow.DataField{
				{Type: netflow.IPFIX_FIELD_selectorAlgorithm, Value: []byte{4}},
				{Type: netflow.IPFIX_FIELD_samplingProbability, Value: binary.BigEndian.AppendUint64(nil, math.Float64bits(1/entry.rate))},
			},
		})
	}
	pkt := netflow.IPFIXPacket{FlowSets: []interface{}{options, data}}
	msgs, err := ProcessMessageIPFIXConfig(&pkt, netflow.FlowContext{}, nil, nil)
	if assert.NoError(t, err) && assert.Len(t, msgs, 2) {
		assert.Equal(t, uint64(256), msgs[0].(*ProtoProducerMessage).SamplingRate)
		assert.Equal(t, uint64(64), msgs[1].(*ProtoProducerMessage).SamplingRate)
	}
}

func TestProcessMessageSFlow(t *testing.T) {
	sh := sflow.SampledHeader{
		FrameLength: 10,
		Protocol:    1,
		HeaderData: []byte{
			0xff, 0xab, 0xcd, 0xef, 0xab, 0xcd, 0xff, 0xab, 0xcd, 0xef, 0xab, 0xbc, 0x86, 0xdd, 0x60, 0x2e,
			0xc4, 0xec, 0x01, 0xcc, 0x06, 0x40, 0xfd, 0x01, 0x00, 0x00, 0xff, 0x01, 0x82, 0x10, 0xcd, 0xff,
			0xff, 0x1c, 0x00, 0x00, 0x01, 0x50, 0xfd, 0x01, 0x00, 0x00, 0xff, 0x01, 0x00, 0x01, 0x02, 0xff,
			0xff, 0x93, 0x00, 0x00, 0x02, 0x46, 0xcf, 0xca, 0x00, 0x50, 0x05, 0x15, 0x21, 0x6f, 0xa4, 0x9c,
			0xf4, 0x59, 0x80, 0x18, 0x08, 0x09, 0x8c, 0x86, 0x00, 0x00, 0x01, 0x01, 0x08, 0x0a, 0x2a, 0x85,
			0xee, 0x9e, 0x64, 0x5c, 0x27, 0x28,
		},
	}
	pkt := sflow.Packet{
		Version: 5,
		Samples: []interface{}{
			sflow.FlowSample{
				SamplingRate: 1,
				Records: []sflow.FlowRecord{
					sflow.FlowRecord{
						Data: sh,
					},
				},
			},
			sflow.ExpandedFlowSample{
				SamplingRate: 1,
				Records: []sflow.FlowRecord{
					sflow.FlowRecord{
						Data: sh,
					},
				},
			},
		},
	}
	msgs, err := ProcessMessageSFlowConfig(&pkt, nil)
	if assert.Nil(t, err) && assert.Len(t, msgs, 2) {
		for _, producerMsg := range msgs {
			msg, ok := producerMsg.(*ProtoProducerMessage)
			if assert.True(t, ok) {
				assert.Equal(t, uint64(1), msg.SamplingRate)
			}
		}
	}
}

func TestProcessMessageSFlowBytesUseFrameLength(t *testing.T) {
	header := sflow.SampledHeader{FrameLength: 200, Protocol: 1}
	ipv4 := sflow.SampledIPv4{
		SampledIPBase: sflow.SampledIPBase{Length: 182, Protocol: 17},
	}
	for name, records := range map[string][]sflow.FlowRecord{
		"header then ipv4": {{Data: header}, {Data: ipv4}},
		"ipv4 then header": {{Data: ipv4}, {Data: header}},
	} {
		t.Run(name, func(t *testing.T) {
			pkt := sflow.Packet{
				Version: 5,
				Samples: []interface{}{
					sflow.FlowSample{SamplingRate: 1, Records: records},
				},
			}
			msgs, err := ProcessMessageSFlowConfig(&pkt, nil)
			if assert.Nil(t, err) && assert.Len(t, msgs, 1) {
				msg, ok := msgs[0].(*ProtoProducerMessage)
				if assert.True(t, ok) {
					assert.Equal(t, uint64(200), msg.Bytes)
				}
			}
		})
	}
}

func TestProcessMessageSFlowTCPFlags(t *testing.T) {
	base := sflow.SampledIPBase{Protocol: 6, TcpFlags: 0x02}
	for name, data := range map[string]interface{}{
		"ipv4": sflow.SampledIPv4{SampledIPBase: base},
		"ipv6": sflow.SampledIPv6{SampledIPBase: base},
	} {
		t.Run(name, func(t *testing.T) {
			pkt := sflow.Packet{
				Version: 5,
				Samples: []interface{}{
					sflow.FlowSample{SamplingRate: 1, Records: []sflow.FlowRecord{{Data: data}}},
				},
			}
			msgs, err := ProcessMessageSFlowConfig(&pkt, nil)
			if assert.Nil(t, err) && assert.Len(t, msgs, 1) {
				msg, ok := msgs[0].(*ProtoProducerMessage)
				if assert.True(t, ok) {
					assert.Equal(t, uint32(0x02), msg.TcpFlags)
				}
			}
		})
	}
}

func TestExpandedSFlowDecode(t *testing.T) {
	flowMessages, err := ProcessMessageSFlowConfig(getSflowPacket(), nil)
	flowMessageIf := flowMessages[0]
	flowMessage := flowMessageIf.(*ProtoProducerMessage)

	assert.Nil(t, err)

	assert.Equal(t, []byte{0x05, 0x05, 0x05, 0x05}, flowMessage.BgpNextHop)
	assert.Equal(t, []uint32{3936619448, 3936619708, 3936623548}, flowMessage.BgpCommunities)
	assert.Equal(t, []uint32{456}, flowMessage.AsPath)
	assert.Equal(t, uint32(456), flowMessage.DstAs)
	assert.Equal(t, uint32(456), flowMessage.NextHopAs)
	assert.Equal(t, uint32(123), flowMessage.SrcAs)
	assert.Equal(t, []byte{0x09, 0x09, 0x09, 0x09}, flowMessage.NextHop)
}

func TestSFlowExtendedGatewayASPath(t *testing.T) {
	tests := []struct {
		name          string
		gateway       sflow.ExtendedGateway
		wantAsPath    []uint32
		wantDstAs     uint32
		wantNextHopAs uint32
	}{
		{
			name: "single segment via DstASPath",
			gateway: sflow.ExtendedGateway{
				AS: 65000,
				DstASPath: []sflow.ASPathSegment{
					{Type: 2, Path: []uint32{65001, 65002}},
				},
			},
			wantAsPath:    []uint32{65001, 65002},
			wantDstAs:     65002,
			wantNextHopAs: 65001,
		},
		{
			name: "AS_SEQUENCE followed by AS_SET",
			gateway: sflow.ExtendedGateway{
				AS: 65000,
				DstASPath: []sflow.ASPathSegment{
					{Type: 2, Path: []uint32{35434}},
					{Type: 1, Path: []uint32{65010}},
				},
			},
			wantAsPath:    []uint32{35434, 65010},
			wantDstAs:     65010,
			wantNextHopAs: 35434,
		},
		{
			name: "three segments",
			gateway: sflow.ExtendedGateway{
				AS: 65000,
				DstASPath: []sflow.ASPathSegment{
					{Type: 2, Path: []uint32{1, 2}},
					{Type: 1, Path: []uint32{3}},
					{Type: 2, Path: []uint32{4, 5}},
				},
			},
			wantAsPath:    []uint32{1, 2, 3, 4, 5},
			wantDstAs:     5,
			wantNextHopAs: 1,
		},
		{
			name: "legacy ASPath only",
			gateway: sflow.ExtendedGateway{
				AS:     65000,
				ASPath: []uint32{65001, 65002},
			},
			wantAsPath:    []uint32{65001, 65002},
			wantDstAs:     65002,
			wantNextHopAs: 65001,
		},
		{
			name: "no path falls back to router AS",
			gateway: sflow.ExtendedGateway{
				AS: 65000,
			},
			wantAsPath:    nil,
			wantDstAs:     65000,
			wantNextHopAs: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sample := sflow.FlowSample{
				Records: []sflow.FlowRecord{
					{Data: tc.gateway},
				},
			}
			var flowMessage ProtoProducerMessage
			assert.NoError(t, SearchSFlowSampleConfig(&flowMessage, sample, nil))

			assert.Equal(t, tc.wantAsPath, flowMessage.AsPath)
			assert.Equal(t, tc.wantDstAs, flowMessage.DstAs)
			assert.Equal(t, tc.wantNextHopAs, flowMessage.NextHopAs)
		})
	}
}

func getSflowPacket() *sflow.Packet {
	pkt := sflow.Packet{
		Version:        5,
		IPVersion:      1,
		AgentIP:        []uint8{1, 2, 3, 4},
		SubAgentId:     0,
		SequenceNumber: 3178205882,
		Uptime:         3011091704,
		SamplesCount:   1,
		Samples: []interface{}{
			sflow.FlowSample{
				Header: sflow.SampleHeader{
					Format:               1,
					Length:               662,
					SampleSequenceNumber: 2757962272,
					SourceIdType:         0,
					SourceIdValue:        1000100,
				},
				SamplingRate:     16383,
				SamplePool:       639948256,
				Drops:            0,
				Input:            1000100,
				Output:           1000005,
				FlowRecordsCount: 4,
				Records: []sflow.FlowRecord{
					sflow.FlowRecord{
						Header: sflow.RecordHeader{
							DataFormat: 1001,
							Length:     16,
						},
						Data: sflow.ExtendedSwitch{
							SrcVlan:     952,
							SrcPriority: 0,
							DstVlan:     952,
							DstPriority: 0,
						},
					},
					sflow.FlowRecord{
						Header: sflow.RecordHeader{
							DataFormat: 1,
							Length:     144,
						},
						Data: sflow.SampledHeader{
							Protocol:       1,
							FrameLength:    1522,
							Stripped:       4,
							OriginalLength: 128,
							HeaderData: []byte{
								0x74, 0x83, 0xef, 0x2e, 0xc3, 0xc5, 0xac, 0x1f, 0x6b, 0x2c, 0x43, 0x36, 0x81, 0x00, 0x03, 0xb8,
								0x08, 0x00, 0x45, 0x00, 0x05, 0xdc, 0x59, 0xa5, 0x40, 0x00, 0x40, 0x06, 0x0a, 0xb8, 0xb9, 0x3b,
								0xdf, 0xb6, 0x32, 0x44, 0x05, 0x89, 0x23, 0x78, 0xc9, 0x06, 0x24, 0x6c, 0x0b, 0xf4, 0xd9, 0xce,
								0x9c, 0x66, 0x50, 0x10, 0x00, 0x1e, 0x29, 0x8a, 0x00, 0x00, 0xb4, 0x7e, 0xb7, 0xfd, 0x16, 0x3e,
								0x19, 0x97, 0xa8, 0xb4, 0x2a, 0xf7, 0x49, 0x96, 0xf4, 0x0e, 0xef, 0xa7, 0x55, 0x93, 0x27, 0x6f,
								0x1e, 0x20, 0xe1, 0x04, 0x2f, 0x36, 0x18, 0xfe, 0x7b, 0x88, 0x1f, 0xc9, 0x57, 0xbc, 0x71, 0x43,
								0x3d, 0x1c, 0x6c, 0xb0, 0x3d, 0xf7, 0x51, 0x48, 0x68, 0x94, 0x47, 0x00, 0xd3, 0x1a, 0x9d, 0xdb,
								0x2f, 0x1e, 0x39, 0xcf, 0xfd, 0x96, 0x79, 0xdf, 0xb0, 0x2d, 0x02, 0x6e, 0x72, 0xf5, 0x29, 0x73,
							},
						},
					},
					sflow.FlowRecord{
						Header: sflow.RecordHeader{
							DataFormat: 1003,
							Length:     56,
						},
						Data: sflow.ExtendedGateway{
							NextHopIPVersion:  1,
							NextHop:           []uint8{5, 5, 5, 5},
							AS:                123,
							SrcAS:             0,
							SrcPeerAS:         0,
							ASDestinations:    1,
							ASPathType:        2,
							ASPathLength:      1,
							ASPath:            []uint32{456},
							CommunitiesLength: 3,
							Communities: []uint32{
								3936619448,
								3936619708,
								3936623548,
							},
							LocalPref: 170,
						},
					},
					sflow.FlowRecord{
						Header: sflow.RecordHeader{
							DataFormat: 1002,
							Length:     16,
						},
						Data: sflow.ExtendedRouter{
							NextHopIPVersion: 1,
							NextHop:          []uint8{9, 9, 9, 9},
							SrcMaskLen:       26,
							DstMaskLen:       22,
						},
					},
				},
			},
		},
	}
	return &pkt
}

func TestNetFlowV9Time(t *testing.T) {
	// This test ensures the NetFlow v9 timestamps are properly calculated.
	// It passes a baseTime = 2024-01-01 00:00:00 (in seconds) and an uptime of 2 seconds  (in milliseconds).
	// The flow record was logged at 1 second of uptime (in milliseconds).
	// The calculation is the following: baseTime - uptime + flowUptime.
	var flowMessage ProtoProducerMessage
	err := ConvertNetFlowDataSet(&flowMessage, 9, 1704067200, 2000, []netflow.DataField{
		netflow.DataField{
			Type:  netflow.NFV9_FIELD_FIRST_SWITCHED,
			Value: []byte{0x0, 0x0, 0x03, 0xe8}, // 1000
		},
	}, nil, nil)
	assert.Nil(t, err)
	assert.Equal(t, uint64(1704067199)*1e9, flowMessage.TimeFlowStartNs)
}

func TestConvertNTPEpoch(t *testing.T) {
	e := ConvertNTPEpoch(0xebe50e38c50cc000)
	assert.Equal(t, uint64(1748668344769725799), e)
}
