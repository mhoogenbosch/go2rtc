package aac

import (
	"testing"

	"github.com/pion/rtp"
	"github.com/stretchr/testify/require"
)

func payTimestamps(sources []uint32) []uint32 {
	var out []uint32
	pay := RTPPay(func(packet *rtp.Packet) {
		out = append(out, packet.Timestamp)
	})
	for _, ts := range sources {
		pay(&rtp.Packet{Header: rtp.Header{Version: RTPPacketVersionAAC, Timestamp: ts}, Payload: []byte{1, 2, 3}})
	}
	return out
}

func TestRTPPayKeepsFixedStep(t *testing.T) {
	// no source timestamps, and millisecond rounding jitter (44.1 kHz from FLV)
	require.Equal(t, []uint32{0, 1024, 2048, 3072}, payTimestamps([]uint32{0, 0, 0, 0}))
	require.Equal(t, []uint32{0, 1024, 2048, 3072}, payTimestamps([]uint32{0, 1014, 2073, 3087}))
}

func TestRTPPayCarriesLostAudio(t *testing.T) {
	// eight units lost after the second packet
	require.Equal(t, []uint32{0, 1024, 11264, 12288},
		payTimestamps([]uint32{5000, 6024, 16264, 17288}))
}

func TestRTPPayIgnoresDiscontinuity(t *testing.T) {
	// backwards, and a jump beyond maxSourceGap
	require.Equal(t, []uint32{0, 1024, 2048}, payTimestamps([]uint32{100000, 50000, 50000 + maxSourceGap + 1}))
}
