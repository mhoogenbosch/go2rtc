package reolink

import "testing"

// feedAV plays seconds of 10 fps video (a keyframe every second) and 16 kHz AAC (1024 samples,
// 64 ms a frame) through the pipeline, leaving out the audio frames that drop reports true for.
// It returns the audio lag at the end against the start in ms, the audio timestamps and how
// many video frames realigned the audio clock.
func feedAV(t *testing.T, m *mediaPipeline, seconds int, drop func(us uint32) bool) (int64, []uint32, int) {
	t.Helper()
	const start = uint32(1_000_000)
	var audio []uint32
	realigns := 0
	var firstOffset, lastOffset int64
	firstSet := false
	nextVideo, nextAudio := uint32(0), uint32(0)
	for now := uint32(0); now < uint32(seconds)*1_000_000; now += 1000 {
		if now == nextVideo {
			packet := testH264PFrame(start + now)
			if now%1_000_000 == 0 {
				packet = testH264Keyframe(start + now)
			}
			frame, err := m.frame(packet)
			if err != nil {
				t.Fatal(err)
			}
			if frame.realigned {
				realigns++
			}
			if len(audio) > 0 {
				offset := int64(m.videoTS.value) - int64(rescaleTimestamp(m.audioTS, m.audioRate, 90000))
				if !firstSet {
					firstOffset, firstSet = offset, true
				}
				lastOffset = offset
			}
			nextVideo += 100_000
		}
		if now == nextAudio {
			if !drop(now) {
				frame, err := m.frame(testAAC(0))
				if err != nil {
					t.Fatal(err)
				}
				audio = append(audio, frame.packet.Timestamp)
			}
			nextAudio += 64_000
		}
	}
	return (lastOffset - firstOffset) / 90, audio, realigns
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

func TestAudioRealignsAfterDroppedFrames(t *testing.T) {
	m := newAVPipeline(t)
	// two gaps of ~0.5 s, as when a talk session opens and closes
	lag, audio, realigns := feedAV(t, m, 6, func(us uint32) bool {
		return us >= 1_500_000 && us < 2_000_000 || us >= 4_000_000 && us < 4_550_000
	})
	if lag > 100 || lag < -100 {
		t.Fatalf("audio lag after two gaps = %d ms, want within 100 ms", lag)
	}
	if realigns != 2 {
		t.Fatalf("audio realigns = %d, want 2", realigns)
	}
	for i := 1; i < len(audio); i++ {
		if audio[i]-audio[i-1] < 1024 || audio[i]-audio[i-1] >= 1<<31 {
			t.Fatalf("audio timestamp %d went back or overlapped: %d after %d", i, audio[i], audio[i-1])
		}
	}
}

func TestAudioKeepsTimestampsWithoutGaps(t *testing.T) {
	m := newAVPipeline(t)
	_, audio, realigns := feedAV(t, m, 10, func(uint32) bool { return false })
	if realigns != 0 {
		t.Fatalf("audio realigns without gaps = %d, want 0", realigns)
	}
	for i := 1; i < len(audio); i++ {
		if audio[i]-audio[i-1] != 1024 {
			t.Fatalf("audio step %d = %d, want 1024", i, audio[i]-audio[i-1])
		}
	}
}

func TestAudioSmallGapIsNotRealigned(t *testing.T) {
	m := newAVPipeline(t)
	// two lost frames (128 ms) stay below maxAudioLag
	_, _, realigns := feedAV(t, m, 4, func(us uint32) bool { return us >= 2_000_000 && us < 2_128_000 })
	if realigns != 0 {
		t.Fatalf("audio realigns after a 128 ms gap = %d, want 0", realigns)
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
		if frame.realigned {
			t.Fatal("video-only pipeline realigned audio")
		}
	}
	if m.avOffsetSet {
		t.Fatal("video-only pipeline set an audio offset")
	}
}

func TestAudioSingleLateMeasurementIsNotRealigned(t *testing.T) {
	m := newAVPipeline(t)
	feedAV(t, m, 2, func(uint32) bool { return false })
	// pretend one measurement saw a large lag, then audio is back in step
	m.audioTS -= 16000
	m.audioSinceVideo = true
	if m.realignAudio() {
		t.Fatal("realigned on the first lagging measurement")
	}
	m.audioTS += 16000
	m.audioSinceVideo = true
	if m.realignAudio() || m.audioLagged {
		t.Fatal("a lag that went away still realigned or stayed pending")
	}
}
