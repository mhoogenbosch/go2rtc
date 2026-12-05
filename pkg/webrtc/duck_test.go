package webrtc

import (
	"math"
	"os"
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/pcm"
	"github.com/pion/rtp"
)

func g711Tone(enc func(int16) byte, amp float64, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = enc(int16(amp * math.Sin(2*math.Pi*440*float64(i)/8000)))
	}
	return b
}

func TestTalkActiveG711(t *testing.T) {
	pcma := &core.Codec{Name: core.CodecPCMA}
	pcmu := &core.Codec{Name: core.CodecPCMU}

	if talkActive(pcma, g711Tone(pcm.PCMtoPCMA, 0, 160)) {
		t.Error("PCMA silence counted as speech")
	}
	if talkActive(pcma, g711Tone(pcm.PCMtoPCMA, 100, 160)) { // ~ -50 dBFS room noise
		t.Error("quiet PCMA noise counted as speech")
	}
	if !talkActive(pcma, g711Tone(pcm.PCMtoPCMA, 4000, 160)) { // ~ -18 dBFS speech
		t.Error("PCMA speech not detected")
	}
	if !talkActive(pcmu, g711Tone(pcm.PCMtoPCMU, 4000, 160)) {
		t.Error("PCMU speech not detected")
	}
	if talkActive(&core.Codec{Name: core.CodecOpus}, make([]byte, 80)) {
		t.Error("opus must not be inspected")
	}
	if talkActive(pcma, nil) {
		t.Error("empty payload counted as speech")
	}
}

// fakeClock replaces duckNow; the returned func moves it to ms after the start
func fakeClock(t *testing.T) func(ms int) {
	t.Helper()
	old := duckNow
	var now int64 = 1_000_000_000
	duckNow = func() int64 { return now }
	t.Cleanup(func() { duckNow = old })
	start := now
	return func(ms int) { now = start + int64(ms)*int64(time.Millisecond) }
}

func withTalkDuck(t *testing.T, d time.Duration) {
	t.Helper()
	old := TalkDuck
	TalkDuck = d
	t.Cleanup(func() { TalkDuck = old })
}

var pcma = &core.Codec{Name: core.CodecPCMA, ClockRate: 8000}

func speech() *rtp.Packet { return &rtp.Packet{Payload: g711Tone(pcm.PCMtoPCMA, 4000, 160)} }
func room() *rtp.Packet   { return &rtp.Packet{Payload: g711Tone(pcm.PCMtoPCMA, 100, 160)} }

func TestDuckAudioMutesOnlyWhileTalking(t *testing.T) {
	at := fakeClock(t)
	withTalkDuck(t, 1500*time.Millisecond)
	c := &Conn{}
	var passed int
	h := c.duckAudio(&core.Codec{Name: core.CodecOpus}, func(*rtp.Packet) { passed++ })
	mic := newTalkMeter(pcma)

	h(&rtp.Packet{Payload: []byte{1}}) // nobody talking: camera audio passes
	if passed != 1 {
		t.Fatalf("audio dropped while nobody talks (passed=%d)", passed)
	}
	c.noteTalk(mic, speech())
	at(1000)
	h(&rtp.Packet{Payload: []byte{1}})
	if passed != 1 {
		t.Fatal("opus camera audio not muted during the fixed hold")
	}
	c.noteTalk(mic, &rtp.Packet{Payload: g711Tone(pcm.PCMtoPCMA, 0, 160)}) // silence does not extend
	at(1600)
	h(&rtp.Packet{Payload: []byte{1}})
	if passed != 2 {
		t.Fatal("camera audio still muted after the hold")
	}
}

// playDuck feeds 20 ms camera packets from fromMs to toMs; loud reports whether the camera hears
// echo at that moment. It returns when camera audio first passed again (-1 if not).
func playDuck(at func(int), h func(*rtp.Packet), passed *int, fromMs, toMs int, loud func(ms int) bool) int {
	for ms := fromMs; ms < toMs; ms += 20 {
		at(ms)
		before := *passed
		if loud(ms) {
			h(speech())
		} else {
			h(room())
		}
		if *passed > before {
			return ms
		}
	}
	return -1
}

func TestDuckEndsWhenEchoDiesAway(t *testing.T) {
	at := fakeClock(t)
	withTalkDuck(t, 1500*time.Millisecond)
	c := &Conn{}
	var passed int
	h := c.duckAudio(pcma, func(*rtp.Packet) { passed++ })
	for ms := -1000; ms < 0; ms += 20 { // the room before anyone talks
		at(ms)
		h(room())
	}
	at(0)
	c.noteTalk(newTalkMeter(pcma), speech())
	// echo from 200 to 700 ms after the last word, then the room again
	got := playDuck(at, h, &passed, 0, 2000, func(ms int) bool { return ms >= 200 && ms < 700 })
	if got < 1000 || got > 1100 {
		t.Fatalf("camera audio back at %d ms, want ~1000 (300 ms of room after the echo)", got)
	}
}

func TestDuckWaitsForMinimumHold(t *testing.T) {
	at := fakeClock(t)
	withTalkDuck(t, 1500*time.Millisecond)
	c := &Conn{}
	var passed int
	h := c.duckAudio(pcma, func(*rtp.Packet) { passed++ })
	for ms := -1000; ms < 0; ms += 20 {
		at(ms)
		h(room())
	}
	at(0)
	c.noteTalk(newTalkMeter(pcma), speech())
	// no echo at all: still muted until duckMinHold + duckQuiet
	got := playDuck(at, h, &passed, 0, 2000, func(int) bool { return false })
	if want := int((duckMinHold + duckQuiet) / time.Millisecond); got < want || got > want+40 {
		t.Fatalf("camera audio back at %d ms, want ~%d", got, want)
	}
}

func TestDuckKeepsHoldWhileEchoLasts(t *testing.T) {
	at := fakeClock(t)
	withTalkDuck(t, 1500*time.Millisecond)
	c := &Conn{}
	var passed int
	h := c.duckAudio(pcma, func(*rtp.Packet) { passed++ })
	for ms := -1000; ms < 0; ms += 20 {
		at(ms)
		h(room())
	}
	at(0)
	c.noteTalk(newTalkMeter(pcma), speech())
	got := playDuck(at, h, &passed, 0, 3000, func(int) bool { return true })
	if got < 1500 || got > 1520 {
		t.Fatalf("camera audio back at %d ms, want 1500 (never longer than TalkDuck)", got)
	}
}

func TestDuckMutesAgainAfterEarlyRelease(t *testing.T) {
	at := fakeClock(t)
	withTalkDuck(t, 1500*time.Millisecond)
	c := &Conn{}
	var passed int
	h := c.duckAudio(pcma, func(*rtp.Packet) { passed++ })
	mic := newTalkMeter(pcma)
	for ms := -1000; ms < 0; ms += 20 {
		at(ms)
		h(room())
	}
	at(0)
	c.noteTalk(mic, speech())
	if got := playDuck(at, h, &passed, 0, 1500, func(int) bool { return false }); got < 0 {
		t.Fatal("no early release")
	}
	at(1200)
	c.noteTalk(mic, speech())
	before := passed
	at(1300)
	h(room())
	if passed != before {
		t.Fatal("camera audio not muted again when the browser talks again")
	}
}

func TestTalkMeterG722(t *testing.T) {
	speechG722, err := os.ReadFile("../g722/testdata/zin.g722")
	if err != nil {
		t.Fatal(err)
	}
	silence, err := os.ReadFile("../g722/testdata/silence.g722")
	if err != nil {
		t.Fatal(err)
	}
	g := &core.Codec{Name: core.CodecG722, ClockRate: 8000}
	m := newTalkMeter(g)
	for i := 0; i+160 <= len(silence); i += 160 {
		if m.active(silence[i : i+160]) {
			t.Fatalf("G.722 silence counted as speech at byte %d", i)
		}
	}
	m = newTalkMeter(g)
	var spoken bool
	for i := 0; i+160 <= len(speechG722); i += 160 {
		spoken = spoken || m.active(speechG722[i:i+160])
	}
	if !spoken {
		t.Fatal("G.722 speech not detected")
	}
}

func tone(amp float64) *rtp.Packet { return &rtp.Packet{Payload: g711Tone(pcm.PCMtoPCMA, amp, 160)} }

// duckRun plays 20 ms camera packets from fromMs to toMs with the amplitude amp(ms) and returns
// the times at which camera audio passed. A negative amplitude means no packet at that moment.
func duckRun(at func(int), h func(*rtp.Packet), passed *int, fromMs, toMs int, amp func(ms int) float64) []int {
	var out []int
	for ms := fromMs; ms < toMs; ms += 20 {
		a := amp(ms)
		if a < 0 {
			continue
		}
		at(ms)
		before := *passed
		h(tone(a))
		if *passed > before {
			out = append(out, ms)
		}
	}
	return out
}

func newDuck(t *testing.T, roomAmp float64) (func(int), func(*rtp.Packet), *int, *Conn) {
	at := fakeClock(t)
	withTalkDuck(t, 1500*time.Millisecond)
	c := &Conn{}
	passed := new(int)
	h := c.duckAudio(pcma, func(*rtp.Packet) { *passed++ })
	duckRun(at, h, passed, -1000, 0, func(int) float64 { return roomAmp })
	at(0)
	c.noteTalk(newTalkMeter(pcma), speech())
	return at, h, passed, c
}

func TestDuckMutesAgainOnLateEcho(t *testing.T) {
	at, h, passed, _ := newDuck(t, 100)
	got := duckRun(at, h, passed, 0, 1500, func(ms int) float64 {
		if ms >= 900 && ms < 1400 {
			return 4000 // the echo arrives after the quiet stretch
		}
		return 100
	})
	for _, ms := range got {
		if ms >= 900 && ms < 1400 {
			t.Fatalf("echo passed at %d ms", ms)
		}
	}
	if len(got) == 0 || got[0] < 800 {
		t.Fatalf("first release at %v, want ~800 ms", got)
	}
}

func TestDuckFloorIgnoresVisitorBeforeTalk(t *testing.T) {
	at := fakeClock(t)
	withTalkDuck(t, 1500*time.Millisecond)
	c := &Conn{}
	passed := new(int)
	h := c.duckAudio(pcma, func(*rtp.Packet) { *passed++ })
	duckRun(at, h, passed, -2000, 0, func(ms int) float64 {
		if ms >= -1000 {
			return 4000 // the visitor talks in the last second before the browser does
		}
		return 100
	})
	at(0)
	c.noteTalk(newTalkMeter(pcma), speech())
	got := duckRun(at, h, passed, 0, 1500, func(ms int) float64 {
		if ms < 1000 {
			return 1200 // echo, quieter than the visitor
		}
		return 100
	})
	if len(got) > 0 && got[0] < 1000 {
		t.Fatalf("echo counted as room: released at %d ms", got[0])
	}
}

func TestDuckPacketGapIsNotQuiet(t *testing.T) {
	at, h, passed, _ := newDuck(t, 100)
	got := duckRun(at, h, passed, 0, 1500, func(ms int) float64 {
		if ms > 500 && ms < 1000 {
			return -1 // no camera packets
		}
		return 100
	})
	if len(got) == 0 || got[0] < 1300 {
		t.Fatalf("released at %v across a packet gap, want >= 1300 ms", got)
	}
}

func TestDuckThresholdOverDigitalSilence(t *testing.T) {
	// room in digital silence: duckFloorMin keeps a soft camera level quiet (amplitude 150 =
	// RMS 106, under 2*100) and a louder one loud (amplitude 400 = RMS 283)
	at, h, passed, _ := newDuck(t, 0)
	if got := duckRun(at, h, passed, 0, 1500, func(int) float64 { return 150 }); len(got) == 0 || got[0] > 820 {
		t.Fatalf("level 150 over a silent room released at %v, want ~800 ms", got)
	}
	at, h, passed, _ = newDuck(t, 0)
	if got := duckRun(at, h, passed, 0, 1500, func(int) float64 { return 400 }); len(got) != 0 {
		t.Fatalf("amplitude 400 over a silent room released at %d ms, want the full hold", got[0])
	}
}

func TestDuckTalkBeforeAnyCameraPacket(t *testing.T) {
	at := fakeClock(t)
	withTalkDuck(t, 1500*time.Millisecond)
	c := &Conn{}
	passed := new(int)
	h := c.duckAudio(pcma, func(*rtp.Packet) { *passed++ })
	c.noteTalk(newTalkMeter(pcma), speech())
	got := duckRun(at, h, passed, 0, 2000, func(int) float64 { return 100 })
	if len(got) == 0 || got[0] != 1500 {
		t.Fatalf("without a learned room level released at %v, want 1500 ms", got)
	}
}

func TestLevelPCMByteOrder(t *testing.T) {
	be := &core.Codec{Name: core.CodecPCM}
	le := &core.Codec{Name: core.CodecPCML}
	if v, _ := level(be, []byte{0x10, 0x00, 0x10, 0x00}); v != 4096 {
		t.Fatalf("PCM (big endian) level = %v, want 4096", v)
	}
	if v, _ := level(le, []byte{0x00, 0x10, 0x00, 0x10}); v != 4096 {
		t.Fatalf("PCML (little endian) level = %v, want 4096", v)
	}
}

func TestTalkMeterG722IgnoresRoomNoise(t *testing.T) {
	// white noise at about -55 dBFS through ffmpeg's G.722 encoder
	noise, err := os.ReadFile("../g722/testdata/noise50.g722")
	if err != nil {
		t.Fatal(err)
	}
	m := newTalkMeter(&core.Codec{Name: core.CodecG722, ClockRate: 8000})
	for i := 0; i+160 <= len(noise); i += 160 {
		if m.active(noise[i : i+160]) {
			t.Fatalf("G.722 room noise counted as speech at byte %d", i)
		}
	}
}

func TestDuckFloorIgnoresShortLoudVisitor(t *testing.T) {
	// half a second of visitor speech just before the talk: an echo at RMS ~500 must stay muted
	at := fakeClock(t)
	withTalkDuck(t, 1500*time.Millisecond)
	c := &Conn{}
	passed := new(int)
	h := c.duckAudio(pcma, func(*rtp.Packet) { *passed++ })
	duckRun(at, h, passed, -2000, 0, func(ms int) float64 {
		if ms >= -500 {
			return 4000
		}
		return 100
	})
	at(0)
	c.noteTalk(newTalkMeter(pcma), speech())
	got := duckRun(at, h, passed, 0, 1500, func(ms int) float64 {
		if ms < 1000 {
			return 700 // echo, RMS ~495
		}
		return 100
	})
	if len(got) > 0 && got[0] < 1000 {
		t.Fatalf("echo counted as room after a short visitor: released at %d ms", got[0])
	}
}

func TestDuckFloorFollowsQuieterRoom(t *testing.T) {
	// the room gets quieter just before the talk: the lower level counts at once
	at := fakeClock(t)
	withTalkDuck(t, 1500*time.Millisecond)
	c := &Conn{}
	passed := new(int)
	h := c.duckAudio(pcma, func(*rtp.Packet) { *passed++ })
	duckRun(at, h, passed, -2000, 0, func(ms int) float64 {
		if ms >= -100 {
			return 0
		}
		return 380 // RMS ~270
	})
	at(0)
	c.noteTalk(newTalkMeter(pcma), speech())
	// an echo at RMS ~283 is loud against the quiet room (threshold 200), though not against the old one
	if got := duckRun(at, h, passed, 0, 1500, func(int) float64 { return 400 }); len(got) != 0 {
		t.Fatalf("echo released at %d ms; the room level did not follow the drop", got[0])
	}
}

func TestDuckLoudPacketAfterReleaseRestartsQuiet(t *testing.T) {
	at, h, passed, _ := newDuck(t, 100)
	got := duckRun(at, h, passed, 0, 1500, func(ms int) float64 {
		if ms == 900 {
			return 4000 // one loud packet after the release
		}
		return 100
	})
	for _, ms := range got {
		if ms > 900 && ms < 1200 {
			t.Fatalf("passed at %d ms, within 300 ms of a loud packet", ms)
		}
	}
}

func TestDuckFloorRecoversAfterSilentPacket(t *testing.T) {
	// one packet of digital silence in a room at RMS ~300 must not pin the room level low for
	// good: after a minute the room is learned again and the duck ends early
	at := fakeClock(t)
	withTalkDuck(t, 1500*time.Millisecond)
	c := &Conn{}
	passed := new(int)
	h := c.duckAudio(pcma, func(*rtp.Packet) { *passed++ })
	duckRun(at, h, passed, -60000, 0, func(ms int) float64 {
		if ms == -60000 {
			return 0
		}
		return 424 // RMS ~300
	})
	at(0)
	c.noteTalk(newTalkMeter(pcma), speech())
	if got := duckRun(at, h, passed, 0, 1500, func(int) float64 { return 424 }); len(got) == 0 || got[0] > 820 {
		t.Fatalf("room level still pinned after a minute: released at %v, want ~800 ms", got)
	}
}

func TestDuckFloorIgnoresLongVisitor(t *testing.T) {
	// a visitor talking for 30 s without a pause right up to the talk: an echo at RMS ~530 stays
	// muted. The room level creeps towards 2 x 150, so after 30 s the threshold is about 460; a
	// target that moved with the level would have reached about 640.
	at := fakeClock(t)
	withTalkDuck(t, 1500*time.Millisecond)
	c := &Conn{}
	passed := new(int)
	h := c.duckAudio(pcma, func(*rtp.Packet) { *passed++ })
	duckRun(at, h, passed, -32000, 0, func(ms int) float64 {
		if ms >= -30000 {
			return 4243 // RMS ~3000
		}
		return 212 // RMS ~150
	})
	at(0)
	c.noteTalk(newTalkMeter(pcma), speech())
	got := duckRun(at, h, passed, 0, 1500, func(ms int) float64 {
		if ms < 1000 {
			return 750 // echo, RMS ~530
		}
		return 212
	})
	if len(got) > 0 && got[0] < 1000 {
		t.Fatalf("echo released at %d ms after a long visitor", got[0])
	}
}
