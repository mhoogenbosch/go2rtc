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
