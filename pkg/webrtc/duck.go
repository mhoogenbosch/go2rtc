package webrtc

import (
	"math"
	"time"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/g722"
	"github.com/AlexxIT/go2rtc/pkg/pcm"
	"github.com/pion/rtp"
)

// TalkDuck mutes the camera audio sent to a browser while that same browser is
// talking through the camera speaker, and for this long after the last word.
// Cameras without echo suppression (e.g. Dahua/Imou over dahua://) pick up their
// own speaker, so the talker otherwise hears himself back with a delay; the
// hold has to outlast that round trip. Only the talking connection is muted:
// recordings and other viewers keep the full audio. 0 (the default) turns it
// off. Set from the `webrtc: talk_duck:` config.
var TalkDuck time.Duration

// talkLevel is the RMS, on the 16-bit scale, above which a microphone packet
// counts as speech (~ -40 dBFS). Browsers run noise suppression and AGC on the
// microphone, so a quiet room stays well below it.
const talkLevel = 300

// When the camera audio itself can be measured (G.711 or 16-bit PCM), the mute
// ends as soon as the echo has died away instead of after the full TalkDuck:
// at least duckMinHold after the last word (the echo needs the camera's
// playback delay to arrive), then once the camera has been back at the room
// level for duckQuiet. Opus, AAC and other codecs cannot be measured without a
// decoder and keep the fixed hold. (Opus packet sizes do not track the level:
// libopus spends as many bytes on room noise as on an echo 20 dB below speech.)
const (
	duckMinHold = 500 * time.Millisecond
	duckQuiet   = 300 * time.Millisecond
	// duckFloorMin is the lowest room level used, so digital silence before the
	// talk does not make every echo count as loud (~ -50 dBFS)
	duckFloorMin = 100
)

// duckNow is the clock, replaced in tests
var duckNow = func() int64 { return time.Now().UnixNano() }

// talkActive reports whether a G.711 microphone payload carries speech. Other
// codecs return false; G.722 goes through talkMeter, which decodes it.
func talkActive(codec *core.Codec, payload []byte) bool {
	if codec.Name != core.CodecPCMA && codec.Name != core.CodecPCMU {
		return false
	}
	rms, ok := level(codec, payload)
	return ok && rms > talkLevel
}

// level returns the RMS of a G.711 or 16-bit PCM payload on the 16-bit scale;
// ok is false for other codecs and for an empty payload.
func level(codec *core.Codec, payload []byte) (rms float64, ok bool) {
	if codec == nil || len(payload) == 0 {
		return 0, false
	}
	var sum float64
	var n int
	add := func(s int16) {
		sum += float64(s) * float64(s)
		n++
	}
	switch codec.Name {
	case core.CodecPCMA:
		for _, b := range payload {
			add(pcm.PCMAtoPCM(b))
		}
	case core.CodecPCMU:
		for _, b := range payload {
			add(pcm.PCMUtoPCM(b))
		}
	case core.CodecPCM: // big endian
		for i := 0; i+1 < len(payload); i += 2 {
			add(int16(payload[i])<<8 | int16(payload[i+1]))
		}
	case core.CodecPCML:
		for i := 0; i+1 < len(payload); i += 2 {
			add(int16(payload[i+1])<<8 | int16(payload[i]))
		}
	default:
		return 0, false
	}
	if n == 0 {
		return 0, false
	}
	return math.Sqrt(sum / float64(n)), true
}

// talkMeter tells speech in the browser's microphone. G.722 needs a decoder,
// which keeps state between packets, so there is one meter per microphone track.
type talkMeter struct {
	codec *core.Codec
	g722  *g722.Decoder
}

func newTalkMeter(codec *core.Codec) *talkMeter {
	m := &talkMeter{codec: codec}
	if codec != nil && codec.Name == core.CodecG722 {
		m.g722 = g722.NewDecoder()
	}
	return m
}

func (m *talkMeter) active(payload []byte) bool {
	if m.g722 == nil {
		return talkActive(m.codec, payload)
	}
	samples := m.g722.Decode(payload)
	if len(samples) == 0 {
		return false
	}
	var sum float64
	for _, s := range samples {
		sum += float64(s) * float64(s)
	}
	return math.Sqrt(sum/float64(len(samples))) > talkLevel
}

// noteTalk is called for every microphone packet of this connection.
func (c *Conn) noteTalk(meter *talkMeter, packet *rtp.Packet) {
	if meter.active(packet.Payload) {
		c.talkAt.Store(duckNow())
	}
}

// duckAudio wraps the handler that sends camera audio (in codec) to this
// browser and drops packets while this connection is talking. It runs on the
// sender's goroutine only, so its own state needs no lock.
func (c *Conn) duckAudio(codec *core.Codec, handler core.HandlerFunc) core.HandlerFunc {
	var floor float64 // camera level while nobody talks
	var floorSet bool
	var quietSince int64
	var released int64 // the talkAt this sender has already ended early
	return func(packet *rtp.Packet) {
		now := duckNow()
		talkAt := c.talkAt.Load()
		rms, measurable := level(codec, packet.Payload)
		if talkAt == 0 || now >= talkAt+int64(TalkDuck) {
			// nobody talking: learn the room level
			if measurable {
				if !floorSet {
					floor, floorSet = rms, true
				} else {
					floor += (rms - floor) / 20
				}
			}
			handler(packet)
			return
		}
		if released == talkAt {
			handler(packet)
			return
		}
		if measurable && floorSet && now >= talkAt+int64(duckMinHold) {
			if rms <= 2*max(floor, duckFloorMin) {
				if quietSince < talkAt+int64(duckMinHold) {
					quietSince = now
				}
				if now-quietSince >= int64(duckQuiet) {
					released = talkAt
					handler(packet)
				}
				return
			}
			quietSince = 0
		}
	}
}
