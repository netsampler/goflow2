package netflowlegacy

import (
	"fmt"
)

// PacketNetFlowV5 represents a decoded NetFlow v5 packet.
type PacketNetFlowV5 struct {
	Version          uint16             `json:"version"`
	Count            uint16             `json:"count"`
	SysUptime        uint32             `json:"sys-uptime"`
	UnixSecs         uint32             `json:"unix-secs"`
	UnixNSecs        uint32             `json:"unix-nsecs"`
	FlowSequence     uint32             `json:"flow-sequence"`
	EngineType       uint8              `json:"engine-type"`
	EngineId         uint8              `json:"engine-id"`
	SamplingInterval uint16             `json:"sampling-interval"`
	Records          []RecordsNetFlowV5 `json:"records"`
}

// DecodedPacket marks this packet as a decoded flow payload.
func (*PacketNetFlowV5) DecodedPacket() {}

// RecordsNetFlowV5 represents a single NetFlow v5 record entry.
type RecordsNetFlowV5 struct {
	SrcAddr  IPAddress `json:"src-addr"`
	DstAddr  IPAddress `json:"dst-addr"`
	NextHop  IPAddress `json:"next-hop"`
	Input    uint16    `json:"input"`
	Output   uint16    `json:"output"`
	DPkts    uint32    `json:"dpkts"`
	DOctets  uint32    `json:"doctets"`
	First    uint32    `json:"first"`
	Last     uint32    `json:"last"`
	SrcPort  uint16    `json:"src-port"`
	DstPort  uint16    `json:"dst-port"`
	Pad1     byte      `json:"pad1"`
	TCPFlags uint8     `json:"tcp-flags"`
	Proto    uint8     `json:"proto"`
	Tos      uint8     `json:"tos"`
	SrcAS    uint16    `json:"src-as"`
	DstAS    uint16    `json:"dst-as"`
	SrcMask  uint8     `json:"src-mask"`
	DstMask  uint8     `json:"dst-mask"`
	Pad2     uint16    `json:"pad2"`
}

// IPAddress is a NetFlow legacy IPv4 address rendered as dotted decimal.
type IPAddress uint32

func (s IPAddress) String() string {
	return fmt.Sprintf("%d.%d.%d.%d", s>>24, (s>>16)&0xFF, (s>>8)&0xFF, s&0xFF)
}

// MarshalJSON formats the IPv4 address as a JSON string.
func IPAddressToUint32(addr IPAddress) uint32 {
	return uint32(addr)
}
func (s *IPAddress) MarshalJSON() ([]byte, error) {
	return []byte(fmt.Sprintf("%q", s.String())), nil
}
