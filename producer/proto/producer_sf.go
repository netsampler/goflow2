package protoproducer

import (
	"fmt"

	"github.com/netsampler/goflow2/v3/decoders/sflow"
	flowmessage "github.com/netsampler/goflow2/v3/pb"
	"github.com/netsampler/goflow2/v3/producer"
)

// GetSFlowFlowSamples returns only flow samples from an sFlow packet.
func GetSFlowFlowSamples(packet *sflow.Packet) []interface{} {
	var flowSamples []interface{}
	for _, sample := range packet.Samples {
		switch sample.(type) {
		case sflow.FlowSample:
			flowSamples = append(flowSamples, sample)
		case sflow.ExpandedFlowSample:
			flowSamples = append(flowSamples, sample)
		}
	}
	return flowSamples
}

// ParseSampledHeader parses sampled header data without custom mapping.
func ParseSampledHeader(flowMessage *ProtoProducerMessage, sampledHeader *sflow.SampledHeader) error {
	return ParseSampledHeaderConfig(flowMessage, sampledHeader, nil)
}

// ParseSampledHeaderConfig parses sampled header data with an optional mapper.
func ParseSampledHeaderConfig(flowMessage *ProtoProducerMessage, sampledHeader *sflow.SampledHeader, config PacketMapper) error {
	data := (*sampledHeader).HeaderData
	switch (*sampledHeader).Protocol {
	case 1: // Ethernet
		if config == nil {
			config = DefaultEnvironment
		}

		if err := config.ParsePacket(flowMessage, data); err != nil {
			return fmt.Errorf("sflow sampled header: %w", err)
		}
	}
	return nil
}

// SearchSFlowSampleConfig maps an sFlow sample into a flow message.
func SearchSFlowSampleConfig(flowMessage *ProtoProducerMessage, flowSample interface{}, config PacketMapper) error {
	var records []sflow.FlowRecord
	flowMessage.Type = flowmessage.FlowMessage_SFLOW_5

	switch flowSample := flowSample.(type) {
	case sflow.FlowSample:
		records = flowSample.Records
		flowMessage.SamplingRate = uint64(flowSample.SamplingRate)
		flowMessage.InIf = flowSample.Input
		flowMessage.OutIf = flowSample.Output
	case sflow.ExpandedFlowSample:
		records = flowSample.Records
		flowMessage.SamplingRate = uint64(flowSample.SamplingRate)
		flowMessage.InIf = flowSample.InputIfValue
		flowMessage.OutIf = flowSample.OutputIfValue
	}

	var ipNh, ipSrc, ipDst []byte
	// the frame length of a sampled header is kept over the IP packet length
	// of a sampled IPv4/IPv6 record, whatever the order of the records
	var hasFrameLength bool
	flowMessage.Packets = 1
	for _, record := range records {
		switch recordData := record.Data.(type) {
		case sflow.SampledHeader:
			if recordData.FrameLength > 0 {
				flowMessage.Bytes = uint64(recordData.FrameLength)
				hasFrameLength = true
			}
			if err := ParseSampledHeaderConfig(flowMessage, &recordData, config); err != nil { // todo: make function configurable
				return fmt.Errorf("sflow sampled header: %w", err)
			}
		case sflow.SampledIPv4:
			ipSrc = recordData.SrcIP
			ipDst = recordData.DstIP
			flowMessage.SrcAddr = ipSrc
			flowMessage.DstAddr = ipDst
			if !hasFrameLength {
				flowMessage.Bytes = uint64(recordData.Length)
			}
			flowMessage.Proto = recordData.Protocol
			flowMessage.SrcPort = recordData.SrcPort
			flowMessage.DstPort = recordData.DstPort
			flowMessage.TcpFlags = recordData.TcpFlags
			flowMessage.IpTos = recordData.Tos
			flowMessage.Etype = 0x800
		case sflow.SampledIPv6:
			ipSrc = recordData.SrcIP
			ipDst = recordData.DstIP
			flowMessage.SrcAddr = ipSrc
			flowMessage.DstAddr = ipDst
			if !hasFrameLength {
				flowMessage.Bytes = uint64(recordData.Length)
			}
			flowMessage.Proto = recordData.Protocol
			flowMessage.SrcPort = recordData.SrcPort
			flowMessage.DstPort = recordData.DstPort
			flowMessage.TcpFlags = recordData.TcpFlags
			flowMessage.IpTos = recordData.Priority
			flowMessage.Etype = 0x86dd
		case sflow.ExtendedRouter:
			ipNh = recordData.NextHop
			flowMessage.NextHop = ipNh
			flowMessage.SrcNet = recordData.SrcMaskLen
			flowMessage.DstNet = recordData.DstMaskLen
		case sflow.ExtendedGateway:
			ipNh = recordData.NextHop
			flowMessage.BgpNextHop = ipNh
			flowMessage.BgpCommunities = recordData.Communities
			asPath := flattenASPath(recordData)
			flowMessage.AsPath = asPath
			if len(asPath) > 0 {
				flowMessage.DstAs = asPath[len(asPath)-1]
				flowMessage.NextHopAs = asPath[0]
			} else {
				flowMessage.DstAs = recordData.AS
			}
			if recordData.SrcAS > 0 {
				flowMessage.SrcAs = recordData.SrcAS
			} else {
				flowMessage.SrcAs = recordData.AS
			}
		case sflow.ExtendedSwitch:
			flowMessage.SrcVlan = recordData.SrcVlan
			flowMessage.DstVlan = recordData.DstVlan
		}
	}
	return nil

}

// flattenASPath returns the AS path of an ExtendedGateway record as a single
// list of ASNs. All segments of DstASPath are concatenated in order, so the
// first element is the neighbouring AS and the last element is the destination
// AS (the last member when the final segment is an AS_SET). The legacy ASPath
// field is used when DstASPath is empty.
func flattenASPath(gw sflow.ExtendedGateway) []uint32 {
	switch len(gw.DstASPath) {
	case 0:
		return gw.ASPath
	case 1:
		return gw.DstASPath[0].Path
	}
	var n int
	for _, segment := range gw.DstASPath {
		n += len(segment.Path)
	}
	asPath := make([]uint32, 0, n)
	for _, segment := range gw.DstASPath {
		asPath = append(asPath, segment.Path...)
	}
	return asPath
}

// SearchSFlowSamplesConfig maps sFlow samples into producer messages.
func SearchSFlowSamplesConfig(samples []interface{}, config PacketMapper) (flowMessageSet []producer.ProducerMessage, err error) {
	for _, flowSample := range samples {
		fmsg := protoMessagePool.Get().(*ProtoProducerMessage)
		fmsg.Reset()
		if err := SearchSFlowSampleConfig(fmsg, flowSample, config); err != nil {
			return nil, fmt.Errorf("sflow sample: %w", err)
		}
		flowMessageSet = append(flowMessageSet, fmsg)
	}
	return flowMessageSet, nil
}

// ProcessMessageSFlowConfig converts an sFlow packet into producer messages.
func ProcessMessageSFlowConfig(packet *sflow.Packet, config ProtoProducerConfig) (flowMessageSet []producer.ProducerMessage, err error) {
	seqnum := packet.SequenceNumber
	agent := packet.AgentIP

	var cfgSFlow PacketMapper
	if config != nil {
		cfgSFlow = config.GetPacketMapper()
	}

	flowSamples := GetSFlowFlowSamples(packet)
	flowMessageSet, err = SearchSFlowSamplesConfig(flowSamples, cfgSFlow)
	if err != nil {
		return flowMessageSet, fmt.Errorf("sflow flow samples: %w", err)
	}
	for _, msg := range flowMessageSet {
		fmsg, ok := msg.(*ProtoProducerMessage)
		if !ok {
			continue
		}
		fmsg.SamplerAddress = agent
		fmsg.SequenceNum = seqnum
	}

	return flowMessageSet, nil
}
