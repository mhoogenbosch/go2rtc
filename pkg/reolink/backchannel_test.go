package reolink

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/pkg/baichuan"
	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/g722"
	"github.com/pion/rtp"
)

type fakeTalk struct {
	format   baichuan.TalkFormat
	blocks   chan []byte
	writeErr error
	writeFn  func(context.Context, []byte) error
	closeFn  func() error
	closes   int
}

func (t *fakeTalk) Format() baichuan.TalkFormat { return t.format }
func (t *fakeTalk) WriteBlock(ctx context.Context, block []byte) error {
	if t.writeFn != nil {
		return t.writeFn(ctx, block)
	}
	if t.writeErr != nil {
		return t.writeErr
	}
	t.blocks <- append([]byte(nil), block...)
	return nil
}
func (t *fakeTalk) Close(context.Context) error {
	t.closes++
	if t.closeFn != nil {
		return t.closeFn()
	}
	return nil
}

func TestBackchannelAddTrackReplacementAndIdleReopen(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	p := &Producer{ctx: ctx, cancel: cancel}
	format := baichuan.TalkFormat{SampleRate: 16000, SamplePrecision: 16, SamplesPerBlock: 4}
	opened := make(chan *fakeTalk, 2)
	b := &backchannel{producer: p, format: format}
	b.start = func(context.Context) (talkSession, error) {
		talk := &fakeTalk{format: format, blocks: make(chan []byte, 1)}
		opened <- talk
		return talk, nil
	}
	p.talk = b

	codec := &core.Codec{Name: core.CodecPCMA, ClockRate: 8000, Channels: 1}
	media := &core.Media{Kind: core.KindAudio, Direction: core.DirectionSendonly, Codecs: []*core.Codec{codec}}
	first := core.NewReceiver(media, codec)
	if err := p.AddTrack(media, codec, first); err != nil {
		t.Fatal(err)
	}
	first.WriteRTP(&rtp.Packet{Payload: []byte{0xd5, 0xd5}})
	firstTalk := wantTalkOpen(t, opened)
	wantBlock(t, firstTalk, format.BytesPerBlock())

	second := core.NewReceiver(media, codec)
	if err := p.AddTrack(media, codec, second); err != nil {
		t.Fatal(err)
	}
	second.WriteRTP(&rtp.Packet{Payload: []byte{0xd5, 0xd5}})
	wantBlock(t, firstTalk, format.BytesPerBlock())
	select {
	case <-opened:
		t.Fatal("sender replacement reopened talk session")
	default:
	}

	b.mu.Lock()
	b.idleAt = time.Now().Add(-time.Second)
	b.mu.Unlock()
	b.closeIdle()
	if firstTalk.closes != 1 {
		t.Fatalf("idle close count: %d", firstTalk.closes)
	}
	second.WriteRTP(&rtp.Packet{Payload: []byte{0xd5, 0xd5}})
	secondTalk := wantTalkOpen(t, opened)
	wantBlock(t, secondTalk, format.BytesPerBlock())

	cancel()
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	first.Close()
	second.Close()
	if secondTalk.closes != 1 {
		t.Fatalf("close count for reopened session: %d", secondTalk.closes)
	}
}

// A failed talk attempt closes the talk session and rests talkRetryDelay, but must not cancel the
// producer: that would also stop the video and audio Frigate records from this camera.
func TestBackchannelWriteFailureKeepsProducer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := &Producer{ctx: ctx, cancel: cancel}
	format := baichuan.TalkFormat{SampleRate: 16000, SamplePrecision: 16, SamplesPerBlock: 4}
	b := &backchannel{producer: p, format: format}
	opened := make(chan struct{}, 2)
	closed := make(chan struct{}, 2)
	b.start = func(context.Context) (talkSession, error) {
		opened <- struct{}{}
		return &fakeTalk{
			format: format, writeErr: errors.New("sentinel write"),
			closeFn: func() error { closed <- struct{}{}; return nil },
		}, nil
	}
	p.talk = b
	codec := &core.Codec{Name: core.CodecPCMA, ClockRate: 8000, Channels: 1}
	media := &core.Media{Kind: core.KindAudio, Direction: core.DirectionSendonly, Codecs: []*core.Codec{codec}}
	track := core.NewReceiver(media, codec)
	if err := p.AddTrack(media, codec, track); err != nil {
		t.Fatal(err)
	}
	track.WriteRTP(&rtp.Packet{Payload: []byte{0xd5, 0xd5}})
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("failed talk session was not closed")
	}
	track.WriteRTP(&rtp.Packet{Payload: []byte{0xd5, 0xd5}}) // within talkRetryDelay: no new attempt
	time.Sleep(50 * time.Millisecond)
	if n := len(opened); n != 1 {
		t.Fatalf("talk attempts: %d, want 1 during the retry delay", n)
	}
	if err := p.ctx.Err(); err != nil {
		t.Fatalf("talk write failure cancelled the producer: %v", err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	track.Close()
}

func TestBackchannelCloseUnblocksActiveWrite(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	p := &Producer{ctx: ctx, cancel: cancel}
	format := baichuan.TalkFormat{SampleRate: 16000, SamplePrecision: 16, SamplesPerBlock: 4}
	started := make(chan struct{})
	talk := &fakeTalk{format: format, writeFn: func(ctx context.Context, _ []byte) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}}
	b := &backchannel{producer: p, format: format, talk: talk}
	if err := b.setCodec(&core.Codec{Name: core.CodecPCMA, ClockRate: 8000, Channels: 1}); err != nil {
		t.Fatal(err)
	}
	wrote := make(chan error, 1)
	go func() { wrote <- b.Write([]byte{0xd5, 0xd5}) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("talk write did not start")
	}
	cancel()
	closed := make(chan error, 1)
	go func() { closed <- b.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("backchannel close did not unblock write")
	}
	select {
	case err := <-wrote:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("unexpected write result: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("talk write did not return")
	}
	if talk.closes != 1 {
		t.Fatalf("talk close count: %d", talk.closes)
	}
}

func TestBackchannelStartFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := &Producer{ctx: ctx, cancel: cancel}
	format := baichuan.TalkFormat{SampleRate: 16000, SamplePrecision: 16, SamplesPerBlock: 4}
	b := &backchannel{producer: p, format: format}
	b.start = func(context.Context) (talkSession, error) {
		return nil, errors.New("sentinel start")
	}
	if err := b.setCodec(&core.Codec{Name: core.CodecPCMA, ClockRate: 8000, Channels: 1}); err != nil {
		t.Fatal(err)
	}
	if err := b.Write([]byte{0xd5, 0xd5}); err == nil || !strings.Contains(err.Error(), "sentinel start") {
		t.Fatalf("unexpected start error: %v", err)
	}
}

func TestBackchannelLinearPCM(t *testing.T) {
	for _, codec := range talkCodecs(16000) {
		if codec.Name != core.CodecPCM && codec.Name != core.CodecPCML {
			continue
		}
		t.Run(codec.String(), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			format := baichuan.TalkFormat{SampleRate: 16000, SamplePrecision: 16, SamplesPerBlock: 4}
			talk := &fakeTalk{format: format, blocks: make(chan []byte, 1)}
			b := &backchannel{
				producer: &Producer{ctx: ctx, cancel: cancel}, format: format, talk: talk,
			}
			if err := b.setCodec(codec); err != nil {
				t.Fatal(err)
			}
			inputSamples := (uint64(format.SamplesPerBlock)*uint64(codec.ClockRate) +
				uint64(format.SampleRate) - 1) / uint64(format.SampleRate)
			if err := b.Write(make([]byte, int(inputSamples)*2)); err != nil {
				t.Fatal(err)
			}
			wantBlock(t, talk, format.BytesPerBlock())
			if err := b.Close(); err != nil {
				t.Fatal(err)
			}
			if talk.closes != 1 {
				t.Fatalf("session close count: %d", talk.closes)
			}
		})
	}
}

func TestTalkCodecSupport(t *testing.T) {
	tests := []struct {
		name string
		rate uint32
	}{
		{core.CodecPCMA, 8000}, {core.CodecPCMU, 8000},
		{core.CodecPCML, 8000}, {core.CodecPCM, 8000},
		{core.CodecPCML, 16000}, {core.CodecPCM, 16000},
	}
	for _, test := range tests {
		codec := &core.Codec{Name: test.name, ClockRate: test.rate, Channels: 1}
		if !talkCodecSupported(codec, 16000) {
			t.Fatalf("unsupported parent PCM codec %s", codec)
		}
	}
	if talkCodecSupported(&core.Codec{Name: core.CodecPCML, ClockRate: 44100, Channels: 1}, 16000) {
		t.Fatal("accepted unadvertised PCM clock rate")
	}
	g722 := &core.Codec{Name: core.CodecG722, ClockRate: 8000, Channels: 1}
	if !talkCodecSupported(g722, 16000) || talkCodecSupported(g722, 8000) {
		t.Fatal("G.722 must be offered for a 16 kHz camera only")
	}
	if first := talkCodecs(16000)[0]; first.Name != core.CodecG722 {
		t.Fatalf("first talk codec for a 16 kHz camera = %s, want G.722 so browsers pick wideband", first.Name)
	}
}

func TestBackchannelG722(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	format := baichuan.TalkFormat{SampleRate: 16000, SamplePrecision: 16, SamplesPerBlock: 1024}
	talk := &fakeTalk{format: format, blocks: make(chan []byte, 4)}
	b := &backchannel{producer: &Producer{ctx: ctx, cancel: cancel}, format: format, talk: talk}
	if err := b.setCodec(&core.Codec{Name: core.CodecG722, ClockRate: 8000, Channels: 1}); err != nil {
		t.Fatal(err)
	}
	if b.upsample != nil || b.g722 == nil {
		t.Fatal("G.722 must decode to 16 kHz directly, without the 8 kHz upsampler")
	}
	speech, err := os.ReadFile("../g722/testdata/zin.g722")
	if err != nil {
		t.Fatal(err)
	}
	// 512 bytes of G.722 are 1024 samples at 16 kHz: exactly one camera block, sent in 20 ms packets
	for i := 4000; i < 4512; i += 160 {
		if err := b.Write(speech[i:min(i+160, 4512)]); err != nil {
			t.Fatal(err)
		}
	}
	wantBlock(t, talk, format.BytesPerBlock())
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestBackchannelRejectsInvalidPCM(t *testing.T) {
	b := &backchannel{
		producer: &Producer{ctx: context.Background()},
		format:   baichuan.TalkFormat{SampleRate: 16000, SamplesPerBlock: 4},
	}
	if err := b.setCodec(&core.Codec{Name: core.CodecPCML, ClockRate: 16000, Channels: 1}); err != nil {
		t.Fatal(err)
	}
	if err := b.Write([]byte{0}); err == nil || !strings.Contains(err.Error(), "odd length") {
		t.Fatalf("unexpected odd PCM result: %v", err)
	}
	if talkCodecSupported(&core.Codec{Name: core.CodecPCML}, 16000) {
		t.Fatal("accepted PCM without a clock rate")
	}
}

func wantTalkOpen(t *testing.T, opened <-chan *fakeTalk) *fakeTalk {
	t.Helper()
	select {
	case talk := <-opened:
		return talk
	case <-time.After(time.Second):
		t.Fatal("talk session was not opened")
		return nil
	}
}

func wantBlock(t *testing.T, talk *fakeTalk, size int) {
	t.Helper()
	select {
	case block := <-talk.blocks:
		if len(block) != size {
			t.Fatalf("unexpected ADPCM block size: %d", len(block))
		}
	case <-time.After(time.Second):
		t.Fatal("talk block was not written")
	}
}

func TestG722SilenceStaysUnderGate(t *testing.T) {
	// ffmpeg's G.722 encode of digital silence, as a muted browser microphone sends it
	code, err := os.ReadFile("../g722/testdata/silence.g722")
	if err != nil {
		t.Fatal(err)
	}
	samples := g722.NewDecoder().Decode(code)
	if !silent(samples[64:], talkSilenceLevelG722) {
		t.Fatal("decoded G.722 silence does not count as silence")
	}
	speech, err := os.ReadFile("../g722/testdata/zin.g722")
	if err != nil {
		t.Fatal(err)
	}
	// decoded from the start, as from a browser: most 20 ms packets of the sentence count as sound
	decoded := g722.NewDecoder().Decode(speech)
	loud := 0
	for i := 0; i+320 <= len(decoded); i += 320 {
		if !silent(decoded[i:i+320], talkSilenceLevelG722) {
			loud++
		}
	}
	if packets := len(decoded) / 320; loud < packets/2 {
		t.Fatalf("only %d of %d G.722 speech packets count as sound", loud, packets)
	}
}

// A muted or quiet G.722 microphone (low noise peaking at 27 after decoding) must not open a talk
// session, so the Reolink app keeps the speaker; G.711's level of 16 would open one. Decoded from
// the start of the stream, as from a browser.
func TestBackchannelG722QuietMicDoesNotOpen(t *testing.T) {
	noise, err := os.ReadFile("../g722/testdata/noiselow.g722")
	if err != nil {
		t.Fatal(err)
	}
	decoded := g722.NewDecoder().Decode(noise)[64:]
	if silent(decoded, talkSilenceLevel) || !silent(decoded, talkSilenceLevelG722) {
		t.Fatal("test noise must sit between the G.711 and the G.722 silence level")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	format := baichuan.TalkFormat{SampleRate: 16000, SamplePrecision: 16, SamplesPerBlock: 1024}
	opens := 0
	b := &backchannel{producer: &Producer{ctx: ctx, cancel: cancel}, format: format, gateSilence: true}
	b.start = func(context.Context) (talkSession, error) {
		opens++
		return &fakeTalk{format: format, writeFn: func(context.Context, []byte) error { return nil }}, nil
	}
	if err := b.setCodec(&core.Codec{Name: core.CodecG722, ClockRate: 8000, Channels: 1}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i+160 <= len(noise); i += 160 {
		if err := b.Write(noise[i : i+160]); err != nil {
			t.Fatal(err)
		}
	}
	if opens != 0 {
		t.Fatalf("a quiet G.722 microphone opened %d talk sessions", opens)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
}

// After a lost packet the decoder runs out of step with the browser's encoder; the same low
// noise then decodes louder (peaks of about 30 to 40) and must still count as silence.
func TestG722OutOfStepNoiseStaysUnderGate(t *testing.T) {
	noise, err := os.ReadFile("../g722/testdata/noiselow.g722")
	if err != nil {
		t.Fatal(err)
	}
	for _, offset := range []int{160, 320, 480} {
		if !silent(g722.NewDecoder().Decode(noise[offset:]), talkSilenceLevelG722) {
			t.Fatalf("low noise decoded out of step from byte %d counts as sound", offset)
		}
	}
}

// A talk start that fails (the camera refuses a second talk session, or the Reolink app is
// talking) can hand back a nil *baichuan.Talk inside the interface. open must not call Close on
// it: on 05-12-2026 that panic took go2rtc down with every camera.
func TestBackchannelFailedStartDoesNotPanic(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	format := baichuan.TalkFormat{SampleRate: 16000, SamplePrecision: 16, SamplesPerBlock: 1024}
	b := &backchannel{producer: &Producer{ctx: ctx, cancel: cancel}, format: format}
	b.start = func(context.Context) (talkSession, error) {
		var talk *baichuan.Talk
		return talk, errors.New("camera refused the talk session")
	}
	b.mu.Lock()
	err := b.open()
	b.mu.Unlock()
	if err == nil {
		t.Fatal("a failed start returned no error")
	}
}
