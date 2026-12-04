package reolink

import (
	"testing"

	"github.com/AlexxIT/go2rtc/pkg/aac"
	"github.com/AlexxIT/go2rtc/pkg/baichuan"
	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/pcm"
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
	lagMs   int64
	gaps    int
	silence int      // payload bytes of silence frames
	audio   []uint32 // audio timestamps leaving the pipeline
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
			if frame.gapMs != 0 {
				res.gaps++
			}
			for _, silence := range frame.silence {
				res.audio = append(res.audio, silence.packet.Timestamp)
				res.silence += len(silence.packet.Payload)
				pay(silence.packet)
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

func TestAudioFillsTalkGaps(t *testing.T) {
	for _, fps := range []uint32{10, 25} {
		res := avRun{seconds: 8, fps: fps, drop: talkGaps}.play(t, newAVPipeline(t))
		if res.lagMs > 100 || res.lagMs < -100 {
			t.Fatalf("%d fps: audio lag on the RTSP output after two gaps = %d ms, want within 100 ms", fps, res.lagMs)
		}
		if res.gaps != 2 {
			t.Fatalf("%d fps: audio gaps filled = %d, want 2", fps, res.gaps)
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
	if res.gaps != 0 || res.lagMs > 100 || res.lagMs < -100 {
		t.Fatalf("without gaps: gaps filled = %d, lag = %d ms", res.gaps, res.lagMs)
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
	if res := small.play(t, newAVPipeline(t)); res.gaps != 0 {
		t.Fatalf("realigns after a 128 ms gap = %d, want 0", res.gaps)
	}
	over := avRun{seconds: 5, fps: 10, drop: func(us uint32) bool { return us >= 2_000_000 && us < 2_384_000 }}
	res := over.play(t, newAVPipeline(t))
	if res.gaps != 1 || res.lagMs > 100 || res.lagMs < -100 {
		t.Fatalf("after a 384 ms gap: gaps filled = %d, lag = %d ms; want 1 and within 100 ms", res.gaps, res.lagMs)
	}
}

func TestAudioLateBurstIsNotFilled(t *testing.T) {
	// audio held 600 ms and then caught up, nothing lost: moving the clock would push audio ahead
	late := avRun{seconds: 6, fps: 10, hold: func(us uint32) bool { return us >= 2_000_000 && us < 2_600_000 }}
	res := late.play(t, newAVPipeline(t))
	if res.gaps != 0 || res.lagMs > 100 || res.lagMs < -100 {
		t.Fatalf("after a late burst: gaps filled = %d, lag = %d ms; want 0 and within 100 ms", res.gaps, res.lagMs)
	}
}

func TestAudioFillNeedsAudio(t *testing.T) {
	m := &mediaPipeline{}
	if err := m.configureVideo(testH264Keyframe(0)); err != nil {
		t.Fatal(err)
	}
	for us := uint32(0); us < 2_000_000; us += 100_000 {
		frame, err := m.frame(testH264PFrame(1_000_000 + us))
		if err != nil {
			t.Fatal(err)
		}
		if frame.gapMs != 0 || frame.silence != nil {
			t.Fatal("video-only pipeline filled audio")
		}
	}
	if m.avOffsetSet {
		t.Fatal("video-only pipeline set an audio offset")
	}
}

func TestProfileCountsFilledGaps(t *testing.T) {
	profile := deliveryTestProfile()
	profile.camera = &Camera{registry: &Registry{log: zerolog.Nop()}, remote: "camera"}
	silence := mediaFrame{track: trackAudio, packet: &rtp.Packet{Payload: aacSilence}, samples: 1024}
	profile.writeFrame(mediaFrame{track: trackVideo, packet: &rtp.Packet{}, gapMs: 512, silence: []mediaFrame{silence}})
	profile.writeFrame(mediaFrame{track: trackVideo, packet: &rtp.Packet{}})
	if got := profile.audioGaps.Load(); got != 1 {
		t.Fatalf("filled gaps = %d, want 1", got)
	}
}

func TestAudioFillsWholeAACFrames(t *testing.T) {
	res := avRun{seconds: 8, fps: 10, drop: talkGaps}.play(t, newAVPipeline(t))
	if res.silence == 0 || res.silence%len(aacSilence) != 0 {
		t.Fatalf("silence bytes = %d, want whole %d-byte AAC frames", res.silence, len(aacSilence))
	}
	// 0.5 s and 0.55 s at 16 kHz are 7.8 and 8.6 frames
	if frames := res.silence / len(aacSilence); frames < 15 || frames > 18 {
		t.Fatalf("silence frames = %d, want about 16", frames)
	}
}

func TestAudioFillSkipsStereoAndHugeGaps(t *testing.T) {
	stereo := &mediaPipeline{}
	if err := stereo.configureVideo(testH264Keyframe(0)); err != nil {
		t.Fatal(err)
	}
	packet := testAAC(0)
	packet.Data[2], packet.Data[3] = packet.Data[2]&^1, packet.Data[3]&^0xc0|0x80 // channel configuration 2
	if err := stereo.configureAudio(packet); err != nil {
		t.Fatal(err)
	}
	if stereo.audioFill {
		t.Fatal("stereo AAC would be filled with mono silence")
	}
	res := avRun{seconds: 16, fps: 10, drop: func(us uint32) bool { return us >= 2_000_000 && us < 13_000_000 }}.play(t, newAVPipeline(t))
	if res.gaps != 0 {
		t.Fatalf("an 11 s gap was filled %d times, want 0", res.gaps)
	}
}

func TestAudioFillsADPCMWithPCMASilence(t *testing.T) {
	m := &mediaPipeline{audioKind: baichuan.MediaADPCM, audioRate: 8000, audioFill: true}
	frames := m.fillAudio(90000 / 2) // 0.5 s = 4000 samples
	total := 0
	for _, frame := range frames {
		for _, b := range frame.packet.Payload {
			if b != pcm.PCMtoPCMA(0) {
				t.Fatalf("PCMA silence byte = %#x", b)
			}
		}
		total += int(frame.samples)
	}
	if total != 4000 || m.audioTS != 4000 {
		t.Fatalf("ADPCM fill = %d samples, audioTS %d; want 4000", total, m.audioTS)
	}
}

func TestProfileWritesSilenceBeforeVideo(t *testing.T) {
	profile := deliveryTestProfile()
	profile.camera = &Camera{registry: &Registry{log: zerolog.Nop()}, remote: "camera"}
	audioMedia := &core.Media{Kind: core.KindAudio, Direction: core.DirectionRecvonly}
	audioCodec := &core.Codec{Name: core.CodecAAC, ClockRate: 16000, Channels: 1}
	audioMedia.Codecs = []*core.Codec{audioCodec}
	profile.audio = core.NewReceiver(audioMedia, audioCodec)
	var order []string
	(&core.Node{Input: func(packet *rtp.Packet) {
		order = append(order, "audio:"+string(rune('0'+len(packet.Payload))))
	}}).WithParent(&profile.audio.Node)
	(&core.Node{Input: func(*rtp.Packet) {
		order = append(order, "video")
	}}).WithParent(&profile.video.Node)

	m := &mediaPipeline{audioKind: baichuan.MediaAAC, audioRate: 16000, audioFill: true}
	silence := m.fillAudio(90000 / 8) // 125 ms = 2 frames
	profile.writeFrame(mediaFrame{track: trackVideo, packet: &rtp.Packet{}, gapMs: 125, silence: silence})
	if want := []string{"audio:4", "audio:4", "video"}; len(order) != 3 || order[0] != want[0] || order[1] != want[1] || order[2] != want[2] {
		t.Fatalf("delivery order = %v, want %v", order, want)
	}
	if got := profile.audioSamples.Load(); got != 0 {
		t.Fatalf("silence counted as %d received samples, want 0", got)
	}
}

func TestAudioFillSkipsNonLC(t *testing.T) {
	m := &mediaPipeline{}
	packet := testAAC(0)
	packet.Data[2] = packet.Data[2]&0x3f | 2<<6 // ADTS profile 2: AAC-SSR
	if err := m.configureAudio(packet); err != nil {
		t.Skipf("non-LC header rejected before fill check: %v", err)
	}
	if m.audioFill {
		t.Fatal("non-LC AAC would be filled with an LC silent frame")
	}
}
