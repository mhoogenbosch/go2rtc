package mp4

import (
	"testing"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/pion/rtp"
	"github.com/stretchr/testify/require"
)

func TestMuxerAACDuration(t *testing.T) {
	m := &Muxer{}
	m.AddTrack(&core.Codec{Name: core.CodecAAC, ClockRate: 16000, Channels: 1, FmtpLine: "config=1408"})
	durations := []uint64{}
	last := uint64(0)
	for _, ts := range []uint32{0, 1024, 2040, 10232, 11256, 11256 + 20000} {
		m.GetPayload(0, &rtp.Packet{Header: rtp.Header{Timestamp: ts}, Payload: []byte{1}})
		durations = append(durations, m.dts[0]-last)
		last = m.dts[0]
	}
	// a jitter of 8 stays 1024, the lost 7 units (8192) are kept, more than a second is not
	require.Equal(t, []uint64{1024, 1024, 1024, 8192, 1024, 1024}, durations)
}
