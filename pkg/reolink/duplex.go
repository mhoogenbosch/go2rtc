package reolink

import (
	"encoding/binary"
	"sync/atomic"
	"time"

	"github.com/AlexxIT/go2rtc/pkg/aec"
	"github.com/AlexxIT/go2rtc/pkg/baichuan"
	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/pion/rtp"
)

// duplexDelayHint is the echo delay measured on a Reolink Video Doorbell PoE (81 ms). The canceller
// measures the delay itself; the hint only cleans the first second of a talk.
const duplexDelayHint = 1289

// duplex turns the talk return of a mixAudioStream camera into an echo-free audio track: while a
// talk session is open the camera sends its raw microphone together with what its speaker played,
// and the canceller takes the speaker out of the microphone. A source with ?duplex=1 offers that
// track (L16) instead of the camera's AAC and keeps the talk session open as long as it runs, so the
// person on a call hears the camera from the first second, also while talking.
type duplex struct {
	recv   *core.Receiver
	aec    *aec.Canceller
	ts     uint32
	blocks atomic.Uint64
}

func newDuplex(format baichuan.TalkFormat) (*duplex, *core.Media) {
	// big-endian L16: the RTSP output passes raw PCM through unchanged, and L16 is big-endian there
	codec := &core.Codec{Name: core.CodecPCM, ClockRate: format.SampleRate, Channels: 1, PayloadType: core.PayloadTypeRAW}
	media := &core.Media{Kind: core.KindAudio, Direction: core.DirectionRecvonly, Codecs: []*core.Codec{codec}}
	return &duplex{recv: core.NewReceiver(media, codec), aec: aec.New(duplexDelayHint)}, media
}

// handle runs on the camera client's read goroutine, one call per talk return block.
func (d *duplex) handle(r baichuan.TalkReturn) {
	n := len(r.Mic) / aec.Block * aec.Block
	if n == 0 || len(r.Ref) < n {
		return
	}
	out := make([]int16, n)
	if err := d.aec.Process(r.Mic[:n], r.Ref[:n], out); err != nil {
		return
	}
	payload := make([]byte, 2*n)
	for i, s := range out {
		binary.BigEndian.PutUint16(payload[2*i:], uint16(s))
	}
	d.recv.WriteRTP(&rtp.Packet{Header: rtp.Header{Timestamp: d.ts}, Payload: payload})
	d.ts += uint32(n)
	d.blocks.Add(1)
}

// keepOpen holds the talk session open while the producer runs, reopening it after a failure.
func (b *backchannel) keepOpen(done <-chan struct{}) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		b.mu.Lock()
		if !b.closed && b.talk == nil && !time.Now().Before(b.retryAt) {
			if err := b.open(); err != nil {
				b.retryAt = time.Now().Add(talkRetryDelay)
				b.mu.Unlock()
				b.producer.talkFailed(err)
			} else {
				b.mu.Unlock()
			}
		} else {
			b.mu.Unlock()
		}
		select {
		case <-done:
			return
		case <-tick.C:
		}
	}
}
