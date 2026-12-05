package reolink

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/AlexxIT/go2rtc/pkg/baichuan"
	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/g722"
	"github.com/AlexxIT/go2rtc/pkg/pcm"
	"github.com/pion/rtp"
)

const (
	talkIdleTimeout = 5 * time.Second
	// Bound each packet independently of the camera's encoder block size.
	maxTalkPacketSamples = 4 * 8192
	// talkMaxAhead limits how much audio may wait in the camera. A source faster than real time,
	// such as a TTS file fetched over HTTP, would otherwise overflow the camera's buffer. Pacing
	// waits in the sender's handler, so such a source then fills core.Sender's buffer (128
	// packets) and loses the rest: play it at real time (ffmpeg -re) for anything longer.
	talkMaxAhead = time.Second
	// talkSilenceLevel is the largest sample a packet may hold to count as silence. A muted browser
	// microphone sends digital silence, PCMA 0xd5 decodes to 8.
	talkSilenceLevel = 16
	// talkSilenceLevelG722 is the same for a G.722 microphone (~ -56 dBFS). Its decoder rings: digital
	// silence decodes to about 4 and low noise to about 26, where PCMA rounds both to 8; after a lost
	// packet it runs out of step with the browser's encoder for a while, and the same noise decodes
	// to about 40
	talkSilenceLevelG722 = 48
	// talkSilenceHold: pauses in speech up to this long are sent; longer silence is not, so the idle
	// timer ends the session about talkSilenceHold + talkIdleTimeout after the last sound
	talkSilenceHold = 2 * time.Second
	// talkRetryDelay is the rest the camera gets after a failed talk attempt
	talkRetryDelay = 5 * time.Second
)

type talkSession interface {
	Format() baichuan.TalkFormat
	WriteBlock(context.Context, []byte) error
	Close(context.Context) error
}

type talkStarter func(context.Context) (talkSession, error)

type backchannel struct {
	producer *Producer
	format   baichuan.TalkFormat
	start    talkStarter
	// maxAhead > 0 paces writes to real time (see talkMaxAhead); the producer sets it
	maxAhead time.Duration
	// gateSilence keeps silence from opening a talk session, or from keeping one open
	gateSilence bool

	mu        sync.Mutex
	closed    bool
	talk      talkSession
	encoder   baichuan.ADPCMEncoder
	codec     core.Codec
	transcode func([]byte) []byte
	upsample  *upsampler
	g722      *g722.Decoder // set instead of transcode for a G.722 microphone
	samples   []int16
	idle      *time.Timer
	idleAt    time.Time
	sender    *core.Sender
	playEnd   time.Time
	lastSound time.Time
	retryAt   time.Time
	// duplex (a ?duplex=1 source): the session stays open while the producer runs and its talk
	// return feeds the echo-cancelled audio track
	duplex *duplex
}

func (p *Producer) AddTrack(media *core.Media, codec *core.Codec, track *core.Receiver) error {
	if p.talk == nil || media.Kind != core.KindAudio || media.Direction != core.DirectionSendonly ||
		codec.Channels > 1 || !talkCodecSupported(codec, p.talk.format.SampleRate) {
		return fmt.Errorf("reolink: unsupported talkback track")
	}

	p.talkMu.Lock()
	defer p.talkMu.Unlock()
	if p.ctx.Err() != nil {
		return p.ctx.Err()
	}
	if p.talk.sender != nil {
		p.talk.sender.Close()
		p.talk.sender.Wait()
	}
	if err := p.talk.setCodec(codec); err != nil {
		return err
	}
	sender := core.NewSender(media, codec)
	sender.Handler = func(packet *rtp.Packet) {
		if err := p.talk.Write(packet.Payload); err != nil && p.ctx.Err() == nil {
			p.talkFailed(fmt.Errorf("reolink: write talkback: %w", err))
		}
	}
	sender.HandleRTP(track)
	p.talk.sender = sender
	p.Senders = []*core.Sender{sender}
	return nil
}

// talkCodecs lists what the backchannel accepts, best first: WebRTC takes the first one the
// browser offers. G.722 is wideband (16 kHz) where G.711 is 8 kHz, so it leads when the camera
// plays 16 kHz.
func talkCodecs(sampleRate uint32) []*core.Codec {
	var codecs []*core.Codec
	if sampleRate == 16000 {
		codecs = append(codecs, &core.Codec{Name: core.CodecG722, ClockRate: 8000, Channels: 1, PayloadType: 9})
	}
	codecs = append(codecs,
		&core.Codec{Name: core.CodecPCMA, ClockRate: 8000, Channels: 1, PayloadType: 8},
		&core.Codec{Name: core.CodecPCMU, ClockRate: 8000, Channels: 1, PayloadType: 0},
	)
	for _, codec := range pcm.ProducerCodecs() {
		if codec.Name != core.CodecPCM && codec.Name != core.CodecPCML ||
			codec.ClockRate != 8000 && codec.ClockRate != 16000 {
			continue
		}
		codec.Channels = 1
		codec.PayloadType = core.PayloadTypeRAW
		codecs = append(codecs, codec)
	}
	return codecs
}

func talkCodecSupported(codec *core.Codec, sampleRate uint32) bool {
	if codec.ClockRate == 0 {
		return false
	}
	for _, candidate := range talkCodecs(sampleRate) {
		if candidate.Name == codec.Name && candidate.ClockRate == codec.ClockRate {
			return true
		}
	}
	return false
}

func (b *backchannel) setCodec(codec *core.Codec) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return fmt.Errorf("reolink: talkback closed")
	}
	b.codec = *codec
	b.samples = b.samples[:0]
	b.upsample = nil
	b.g722 = nil
	if codec.Name == core.CodecG722 {
		// 16 kHz samples straight from the decoder, as the camera plays them
		b.g722 = g722.NewDecoder()
		b.transcode = nil
		return nil
	}
	target := &core.Codec{Name: core.CodecPCML, ClockRate: b.format.SampleRate, Channels: 1}
	if b.codec.ClockRate*2 == b.format.SampleRate {
		// 8 kHz from a browser: pcm.Transcode would repeat every sample, which sounds harsh,
		// so decode at the source rate and interpolate with a halfband filter instead
		target.ClockRate = b.codec.ClockRate
		b.upsample = &upsampler{}
	}
	b.transcode = pcm.Transcode(target, &b.codec)
	b.samples = b.samples[:0]
	return nil
}

func (b *backchannel) Write(payload []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return fmt.Errorf("reolink: talkback closed")
	}
	inputSamples := uint64(len(payload))
	if b.codec.Name == core.CodecPCM || b.codec.Name == core.CodecPCML {
		if len(payload)&1 != 0 {
			return fmt.Errorf("reolink: talkback PCM payload has odd length %d", len(payload))
		}
		inputSamples /= 2
	}
	if inputSamples > maxTalkPacketSamples*uint64(b.codec.ClockRate)/uint64(b.format.SampleRate) {
		return fmt.Errorf("reolink: talkback packet exceeds sample limit")
	}
	samples, err := b.decode(payload)
	if err != nil {
		return err
	}
	if b.upsample != nil {
		samples = b.upsample.process(samples)
	}
	if b.gateSilence {
		now := time.Now()
		level := int16(talkSilenceLevel)
		if b.g722 != nil {
			level = talkSilenceLevelG722
		}
		quiet := silent(samples, level)
		if !quiet {
			b.lastSound = now
		}
		// Silence opens no session, and after talkSilenceHold it no longer keeps one open, so a
		// muted browser microphone leaves the camera free for the Reolink app.
		if quiet && (b.talk == nil || now.Sub(b.lastSound) >= talkSilenceHold) {
			return nil
		}
	}
	if b.talk == nil && time.Now().Before(b.retryAt) {
		return nil
	}
	if err := b.open(); err != nil {
		b.retryAt = time.Now().Add(talkRetryDelay)
		return err
	}
	blockSize := int(b.format.SamplesPerBlock)
	if cap(b.samples) < blockSize {
		b.samples = make([]int16, 0, blockSize)
	}
	for _, sample := range samples {
		b.samples = append(b.samples, sample)
		if len(b.samples) < blockSize {
			continue
		}
		block, err := b.encoder.EncodeBlock(b.samples[:blockSize])
		b.samples = b.samples[:0]
		if err != nil {
			return err
		}
		if err = b.pace(blockSize); err != nil {
			return err
		}
		if err = b.talk.WriteBlock(b.producer.ctx, block); err != nil {
			if b.producer.ctx.Err() != nil {
				return err // stopping: Close ends the session
			}
			b.retryAt = time.Now().Add(talkRetryDelay)
			return errors.Join(err, b.closeSession())
		}
		b.producer.addSend(len(block))
	}
	if b.duplex != nil {
		return nil // a duplex session has no idle timeout (keepOpen holds it)
	}
	b.idleAt = time.Now().Add(talkIdleTimeout)
	if b.idle == nil {
		b.idle = time.AfterFunc(talkIdleTimeout, b.closeIdle)
	} else {
		b.idle.Reset(talkIdleTimeout)
	}
	return nil
}

func (b *backchannel) open() error {
	if b.talk != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(b.producer.ctx, baichuan.DefaultTimeout)
	start := b.start
	if start == nil {
		start = b.producer.profile.startTalk
	}
	talk, err := start(ctx)
	if err != nil {
		// never touch the session of a failed start: it may be a nil pointer in the interface
		talk = nil
	}
	if err == nil {
		if format := talk.Format(); format != b.format {
			err = fmt.Errorf("reolink: talkback format changed from %+v to %+v", b.format, format)
		} else {
			b.talk = talk
			b.encoder = baichuan.ADPCMEncoder{}
			b.playEnd = time.Time{}
			if b.duplex != nil {
				if r, ok := talk.(interface {
					OnReturn(func(baichuan.TalkReturn))
				}); ok {
					r.OnReturn(b.duplex.handle)
				}
			}
		}
	}
	cancel()
	if err != nil {
		var cleanup error
		if talk != nil {
			closeCtx, closeCancel := context.WithTimeout(context.WithoutCancel(b.producer.ctx), baichuan.DefaultTimeout)
			cleanup = errors.Join(cleanup, talk.Close(closeCtx))
			closeCancel()
		}
		return fmt.Errorf("reolink: start talkback: %w", errors.Join(err, cleanup))
	}
	return nil
}

// pace waits while more than maxAhead of audio is queued in the camera, then books one block.
// It runs under b.mu; the wait ends early when the producer stops.
func (b *backchannel) pace(samples int) error {
	if b.maxAhead <= 0 {
		return nil
	}
	now := time.Now()
	if b.playEnd.Before(now) {
		b.playEnd = now
	}
	if ahead := b.playEnd.Sub(now); ahead > b.maxAhead {
		if err := b.wait(ahead - b.maxAhead); err != nil {
			return err
		}
	}
	b.playEnd = b.playEnd.Add(time.Duration(samples) * time.Second / time.Duration(b.format.SampleRate))
	return nil
}

func (b *backchannel) wait(d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-b.producer.ctx.Done():
		return b.producer.ctx.Err()
	}
}

func silent(samples []int16, level int16) bool {
	for _, s := range samples {
		if s > level || s < -level {
			return false
		}
	}
	return true
}

func (b *backchannel) closeIdle() {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	if wait := time.Until(b.idleAt); wait > 0 {
		b.idle.Reset(wait)
		b.mu.Unlock()
		return
	}
	if b.duplex != nil {
		// a duplex session stays open while the producer runs (keepOpen)
		b.mu.Unlock()
		return
	}
	err := b.closeSession()
	b.mu.Unlock()
	if err != nil && b.producer.ctx.Err() == nil {
		b.producer.talkFailed(fmt.Errorf("reolink: stop idle talkback: %w", err))
	}
}

func (b *backchannel) closeSession() error {
	if b.talk == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(b.producer.ctx), baichuan.DefaultTimeout)
	err := b.talk.Close(ctx)
	cancel()
	b.talk = nil
	b.samples = b.samples[:0]
	return err
}

func (b *backchannel) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	if b.idle != nil {
		b.idle.Stop()
	}
	b.mu.Unlock()

	if b.sender != nil {
		b.sender.Close()
		b.sender.Wait()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closeSession()
}

// decode turns one microphone packet into samples at the camera's rate, before upsampling
func (b *backchannel) decode(payload []byte) ([]int16, error) {
	if b.g722 != nil {
		return b.g722.Decode(payload), nil
	}
	pcmBytes := b.transcode(payload)
	if len(pcmBytes)&1 != 0 {
		return nil, fmt.Errorf("reolink: talkback produced odd PCM length %d", len(pcmBytes))
	}
	samples := make([]int16, len(pcmBytes)/2)
	for i := range samples {
		samples[i] = int16(binary.LittleEndian.Uint16(pcmBytes[2*i:]))
	}
	return samples, nil
}
