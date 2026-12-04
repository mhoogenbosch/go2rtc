package reolink

import (
	"testing"

	"github.com/AlexxIT/go2rtc/pkg/aac"
	"github.com/pion/rtp"
	"github.com/rs/zerolog"
)

// avRun describes seconds of video and 16 kHz AAC (1024 samples, 64 ms a frame) played through
// the pipeline. Audio frames that drop reports true for are lost. Audio frames that hold reports
// true for are queued and then delivered one extra per audio tick (twice real time), as late
// audio catching up would be.
type avRun struct {
	seconds int
	fps     uint32
	drop    func(us uint32) bool
	hold    func(us uint32) bool
}

type avResult struct {
	// lagMs is the audio lag at the end against the start, measured after aac.RTPPay, the
	// payloader the RTSP output uses (it is what Frigate records)
	lagMs    int64
	realigns int
	audio    []uint32 // audio timestamps leaving the pipeline
}

func (r avRun) play(t *testing.T, m *mediaPipeline) avResult {
	t.Helper()
	const start = uint32(1_000_000)
	var res avResult
	var payAudio []uint32
	pay := aac.RTPPay(func(packet *rtp.Packet) {
		payAudio = append(payAudio, packet.Timestamp)
	})
	var firstVideo, lastVideo uint32
	var firstAudio, lastAudio uint32
	firstSet := false
	var queue int
	frameStep := 1_000_000 / r.fps
	nextVideo, nextAudio := uint32(0), uint32(0)
	sendAudio := func() {
		frame, err := m.frame(testAAC(0))
		if err != nil {
			t.Fatal(err)
		}
		res.audio = append(res.audio, frame.packet.Timestamp)
		pay(frame.packet)
	}
	for now := uint32(0); now < uint32(r.seconds)*1_000_000; now += 1000 {
		if now == nextVideo {
			packet := testH264PFrame(start + now)
			if now%1_000_000 == 0 {
				packet = testH264Keyframe(start + now)
			}
			frame, err := m.frame(packet)
			if err != nil {
				t.Fatal(err)
			}
			if frame.realign != 0 {
				res.realigns++
			}
			if len(payAudio) > 0 {
				if !firstSet {
					firstVideo, firstAudio, firstSet = frame.packet.Timestamp, payAudio[len(payAudio)-1], true
				}
				lastVideo, lastAudio = frame.packet.Timestamp, payAudio[len(payAudio)-1]
			}
			nextVideo += frameStep
		}
		if now == nextAudio {
			switch {
			case r.drop != nil && r.drop(now):
			case r.hold != nil && r.hold(now):
				queue++
			default:
				sendAudio()
				if queue > 0 {
					sendAudio()
					queue--
				}
			}
			nextAudio += 64_000
		}
	}
	video := int64(lastVideo - firstVideo)
	audio := int64(rescaleTimestamp(uint64(lastAudio-firstAudio), 16000, 90000))
	res.lagMs = (video - audio) / 90
	return res
}

func newAVPipeline(t *testing.T) *mediaPipeline {
	t.Helper()
	m := &mediaPipeline{}
	if err := m.configureVideo(testH264Keyframe(0)); err != nil {
		t.Fatal(err)
	}
	if err := m.configureAudio(testAAC(0)); err != nil {
		t.Fatal(err)
	}
	return m
}

// talkGaps loses ~0.5 s of audio twice, as a Reolink does when a talk session opens and closes
func talkGaps(us uint32) bool {
	return us >= 1_500_000 && us < 2_000_000 || us >= 4_000_000 && us < 4_550_000
}

func TestAudioRealignsAfterTalkGaps(t *testing.T) {
	for _, fps := range []uint32{10, 25} {
		res := avRun{seconds: 8, fps: fps, drop: talkGaps}.play(t, newAVPipeline(t))
		if res.lagMs > 100 || res.lagMs < -100 {
			t.Fatalf("%d fps: audio lag on the RTSP output after two gaps = %d ms, want within 100 ms", fps, res.lagMs)
		}
		if res.realigns != 2 {
			t.Fatalf("%d fps: audio realigns = %d, want 2", fps, res.realigns)
		}
		for i := 1; i < len(res.audio); i++ {
			if step := res.audio[i] - res.audio[i-1]; step < 1024 || step >= 1<<31 {
				t.Fatalf("%d fps: audio timestamp %d went back or overlapped: step %d", fps, i, step)
			}
		}
	}
}

func TestAudioKeepsTimestampsWithoutGaps(t *testing.T) {
	res := avRun{seconds: 10, fps: 10}.play(t, newAVPipeline(t))
	if res.realigns != 0 || res.lagMs > 100 || res.lagMs < -100 {
		t.Fatalf("without gaps: realigns = %d, lag = %d ms", res.realigns, res.lagMs)
	}
	for i := 1; i < len(res.audio); i++ {
		if step := res.audio[i] - res.audio[i-1]; step != 1024 {
			t.Fatalf("audio step %d = %d, want 1024", i, step)
		}
	}
}

func TestAudioGapAroundThreshold(t *testing.T) {
	// 128 ms stays below maxAudioLag; 384 ms is over it and is corrected
	small := avRun{seconds: 5, fps: 10, drop: func(us uint32) bool { return us >= 2_000_000 && us < 2_128_000 }}
	if res := small.play(t, newAVPipeline(t)); res.realigns != 0 {
		t.Fatalf("realigns after a 128 ms gap = %d, want 0", res.realigns)
	}
	over := avRun{seconds: 5, fps: 10, drop: func(us uint32) bool { return us >= 2_000_000 && us < 2_384_000 }}
	res := over.play(t, newAVPipeline(t))
	if res.realigns != 1 || res.lagMs > 100 || res.lagMs < -100 {
		t.Fatalf("after a 384 ms gap: realigns = %d, lag = %d ms; want 1 and within 100 ms", res.realigns, res.lagMs)
	}
}

func TestAudioLateBurstIsNotRealigned(t *testing.T) {
	// audio held 600 ms and then caught up, nothing lost: moving the clock would push audio ahead
	late := avRun{seconds: 6, fps: 10, hold: func(us uint32) bool { return us >= 2_000_000 && us < 2_600_000 }}
	res := late.play(t, newAVPipeline(t))
	if res.realigns != 0 || res.lagMs > 100 || res.lagMs < -100 {
		t.Fatalf("after a late burst: realigns = %d, lag = %d ms; want 0 and within 100 ms", res.realigns, res.lagMs)
	}
}

func TestAudioRealignNeedsAudio(t *testing.T) {
	m := &mediaPipeline{}
	if err := m.configureVideo(testH264Keyframe(0)); err != nil {
		t.Fatal(err)
	}
	for us := uint32(0); us < 2_000_000; us += 100_000 {
		frame, err := m.frame(testH264PFrame(1_000_000 + us))
		if err != nil {
			t.Fatal(err)
		}
		if frame.realign != 0 {
			t.Fatal("video-only pipeline realigned audio")
		}
	}
	if m.avOffsetSet {
		t.Fatal("video-only pipeline set an audio offset")
	}
}

func TestProfileCountsAudioRealigns(t *testing.T) {
	profile := deliveryTestProfile()
	profile.camera = &Camera{registry: &Registry{log: zerolog.Nop()}, remote: "camera"}
	profile.writeFrame(mediaFrame{track: trackVideo, packet: &rtp.Packet{}, realign: 45000})
	profile.writeFrame(mediaFrame{track: trackVideo, packet: &rtp.Packet{}})
	if got := profile.audioRealigns.Load(); got != 1 {
		t.Fatalf("audio realigns = %d, want 1", got)
	}
}
