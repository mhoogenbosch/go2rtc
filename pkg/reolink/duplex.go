package reolink

import (
	"encoding/binary"
	"errors"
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

// duplexTalkMode is the talk mode in which a camera sends its talk return.
const duplexTalkMode = "mixAudioStream"

// duplex turns the talk return of a mixAudioStream camera into an echo-free audio track: while a
// talk session is open the camera sends its raw microphone together with what its speaker played,
// and the canceller takes the speaker out of the microphone. A source with ?duplex=1 offers that
// track (L16) instead of the camera's AAC and keeps the talk session open as long as it runs, so the
// person on a call hears the camera from the first second, also while talking. It is a profile of
// its own (audio off), so a call costs the camera one more connection, for as long as it lasts.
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

// duplexStall is how long an open session may deliver no talk return before keepOpen reopens it
// (the camera ended the talk on its side, for example for the Reolink app)
const duplexStall = 2 * time.Second

// duplexMaxRetry caps the pause between attempts; Write honours it too, so a longer one would mute
// the talker after the camera was busy
const duplexMaxRetry = 30 * time.Second

// keepOpen holds the talk session open while the producer runs and its profile lives: it reopens
// the session after a failure or when an open session stops delivering talk return blocks, with a
// growing pause (talkRetryDelay up to duplexMaxRetry).
func (b *backchannel) keepOpen(done, profileDone <-chan struct{}) {
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	retry := talkRetryDelay
	var lastBlocks uint64
	lastChange := time.Now()
	for {
		b.mu.Lock()
		if b.talk == nil {
			// no session: the stall clock starts again when one opens, by keepOpen or by Write
			lastChange = time.Now()
		}
		switch {
		case b.closed:
		case b.talk == nil && !time.Now().Before(b.retryAt):
			if err := b.open(); err != nil {
				b.retryAt = time.Now().Add(retry)
				retry = min(2*retry, duplexMaxRetry)
				b.mu.Unlock()
				b.producer.talkFailed(err)
				b.mu.Lock()
			} else {
				lastChange = time.Now()
			}
		case b.talk != nil:
			if blocks := b.duplex.blocks.Load(); blocks != lastBlocks {
				// talk return flows: only now is the session good, so only now the pause resets
				lastBlocks, lastChange, retry = blocks, time.Now(), talkRetryDelay
			} else if time.Since(lastChange) > duplexStall {
				// open but silent: the camera ended the talk (or never sends a return); start a
				// fresh session after the same growing pause as a failed open
				_ = b.closeSession()
				b.retryAt = time.Now().Add(retry)
				retry = min(2*retry, duplexMaxRetry)
				b.mu.Unlock()
				b.producer.talkFailed(errors.New("reolink: duplex talk return stalled"))
				b.mu.Lock()
			}
		}
		b.mu.Unlock()
		select {
		case <-done:
			return
		case <-profileDone:
			return
		case <-tick.C:
		}
	}
}
