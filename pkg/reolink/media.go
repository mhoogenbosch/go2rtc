package reolink

import (
	"bytes"
	"fmt"
	"time"

	"github.com/AlexxIT/go2rtc/pkg/aac"
	"github.com/AlexxIT/go2rtc/pkg/baichuan"
	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/h264"
	"github.com/AlexxIT/go2rtc/pkg/h264/annexb"
	"github.com/AlexxIT/go2rtc/pkg/h265"
	"github.com/AlexxIT/go2rtc/pkg/pcm"
	"github.com/pion/rtp"
)

const (
	maxProbeBytes    = 32 << 20
	maxProbePackets  = 4096
	maxTimestampStep = uint32(30 * time.Second / time.Microsecond)
	// maxAudioLag is how far audio may fall behind video, relative to where it started, before
	// the audio clock is moved forward. Audio packets carry no timestamp, so audioTS counts
	// samples, and every frame the camera drops becomes lag that never goes away. Reolinks drop
	// about 0.5 s of AAC when a talk session opens and again when it closes.
	maxAudioLag = 250 * time.Millisecond
	// audioLagHold is how long the lag must last before it is corrected. Audio that was only
	// late catches up within it; audio that was lost does not.
	audioLagHold = time.Second
	// maxAudioFill bounds the silence for one gap; a larger lag is left alone
	maxAudioFill = 10 * time.Second
)

// aacSilence is one AAC-LC mono access unit that decodes to 1024 samples of silence: a single
// channel element with max_sfb 0 (no spectral data), then the end element. It does not depend on
// the sample rate.
var aacSilence = []byte{0x01, 0x40, 0x20, 0x07}

type mediaError struct {
	err error
}

func (e *mediaError) Error() string {
	return e.err.Error()
}

func (e *mediaError) Unwrap() error {
	return e.err
}

func mediaErrorf(format string, args ...any) error {
	return &mediaError{err: fmt.Errorf(format, args...)}
}

type mediaTrack uint8

const (
	trackVideo mediaTrack = iota
	trackAudio
)

type mediaFrame struct {
	packet  *rtp.Packet
	track   mediaTrack
	samples uint32
	// silence holds the audio frames that fill a gap found on this video frame (see maxAudioLag);
	// gapMs is the length of that gap
	silence []mediaFrame
	gapMs   uint64
	// silent: this audio frame is generated silence; it is not counted as received audio, so
	// the track rate check still sees what the camera actually sent
	silent bool
}

func (f mediaFrame) valid() bool {
	return f.packet != nil
}

type mediaPipeline struct {
	medias []*core.Media
	epoch  mediaEpoch

	videoCodec     string
	videoParams    string
	videoCandidate string
	videoResync    bool
	videoMedia     *core.Media
	videoTS        mediaClock

	audioKind   baichuan.MediaKind
	audioConfig uint16
	audioMedia  *core.Media
	audioTS     uint64
	audioRate   uint32
	// audioFill: silence can be generated for this track (AAC-LC mono, or ADPCM sent as PCMA)
	audioFill bool
	// audioSinceVideo: an audio frame arrived since the last video frame, so audio is flowing
	// and not in the middle of a gap
	audioSinceVideo bool

	// avOffset is video minus audio in 90 kHz ticks, taken at the first video frame after audio
	// started; the two clocks have unrelated bases, so only a change of this offset means drift
	avOffset    int64
	avOffsetSet bool
	// audioLagSince is the video time at which the lag first went over maxAudioLag, while
	// audioLagged is set
	audioLagged   bool
	audioLagSince uint64
}

func (m *mediaPipeline) configureVideo(packet baichuan.MediaPacket) error {
	payload := annexb.EncodeToAVCC(packet.Data)
	if !validVideoConfig(packet.Codec, payload) {
		return mediaErrorf("reolink: invalid %s keyframe", packet.Codec)
	}
	return m.configureVideoPayload(packet.Codec, payload)
}

func (m *mediaPipeline) probeVideo(packet baichuan.MediaPacket) error {
	payload := annexb.EncodeToAVCC(packet.Data)
	if packet.Codec != "H264" && packet.Codec != "H265" {
		return mediaErrorf("reolink: unsupported video codec %q", packet.Codec)
	}
	if !validVideoConfig(packet.Codec, payload) {
		return nil
	}
	return m.configureVideoPayload(packet.Codec, payload)
}

func (m *mediaPipeline) configureVideoPayload(name string, payload []byte) error {
	params, err := videoParameterSignature(name, payload)
	if err != nil {
		return err
	}
	var codec *core.Codec
	switch name {
	case "H264":
		codec = &core.Codec{
			Name: core.CodecH264, ClockRate: 90000, PayloadType: core.PayloadTypeRAW,
			FmtpLine: h264.GetFmtpLine(payload),
		}
	case "H265":
		codec = h265.AVCCToCodec(payload)
		if codec == nil {
			return mediaErrorf("reolink: invalid H265 keyframe")
		}
	default:
		return mediaErrorf("reolink: unsupported video codec %q", name)
	}
	m.videoMedia = &core.Media{
		Kind: core.KindVideo, Direction: core.DirectionRecvonly, Codecs: []*core.Codec{codec},
	}
	m.videoCodec = name
	m.videoParams = params
	m.videoTS.value = m.epoch.video
	m.medias = append(m.medias, m.videoMedia)
	return nil
}

func (m *mediaPipeline) configureAudio(packet baichuan.MediaPacket) error {
	var codec *core.Codec
	switch packet.Kind {
	case baichuan.MediaAAC:
		codec = aac.ADTSToCodec(packet.Data)
		config, ok := aacConfig(packet.Data)
		if codec == nil || codec.ClockRate == 0 || codec.Channels == 0 || !ok {
			return mediaErrorf("reolink: invalid AAC header")
		}
		codec.PayloadType = core.PayloadTypeRAW
		m.audioConfig = config
	case baichuan.MediaADPCM:
		if _, err := baichuan.DecodeADPCMBlock(packet.Data); err != nil {
			return mediaErrorf("reolink: invalid ADPCM audio: %w", err)
		}
		codec = &core.Codec{
			Name: core.CodecPCMA, ClockRate: 8000, Channels: 1, PayloadType: core.PayloadTypeRAW,
		}
	default:
		return mediaErrorf("reolink: unsupported audio kind %d", packet.Kind)
	}
	m.audioMedia = &core.Media{
		Kind: core.KindAudio, Direction: core.DirectionRecvonly, Codecs: []*core.Codec{codec},
	}
	// ADTS profile 1 is AAC-LC
	m.audioFill = packet.Kind == baichuan.MediaADPCM || packet.Data[2]>>6 == 1 && codec.Channels == 1
	m.audioKind = packet.Kind
	m.audioTS = nowTimestamp(codec.ClockRate)
	if m.epoch.audioSet {
		m.audioTS = nextTimestampEpoch(m.audioTS, rescaleTimestamp(m.epoch.audio, m.epoch.audioRate, codec.ClockRate), true)
	}
	m.audioRate = codec.ClockRate
	m.medias = append(m.medias, m.audioMedia)
	return nil
}

func (m *mediaPipeline) frame(packet baichuan.MediaPacket) (mediaFrame, error) {
	switch packet.Kind {
	case baichuan.MediaVideoI, baichuan.MediaVideoP:
		return m.videoFrame(packet)
	case baichuan.MediaAAC, baichuan.MediaADPCM:
		return m.audioFrame(packet)
	default:
		return mediaFrame{}, nil
	}
}

func (m *mediaPipeline) videoFrame(packet baichuan.MediaPacket) (mediaFrame, error) {
	if packet.Codec != m.videoCodec {
		return mediaFrame{}, mediaErrorf("reolink: video codec changed from %s to %s", m.videoCodec, packet.Codec)
	}
	if m.videoTS.set && (packet.Timestamp-m.videoTS.last >= 1<<31 ||
		m.videoResync && packet.Timestamp == m.videoTS.last) {
		m.videoResync = true
		return mediaFrame{}, nil
	}
	if packet.ShortVideo {
		m.suppressInvalidVideo()
		return mediaFrame{}, nil
	}
	payload := encodeOwnedToAVCC(packet.Data)
	info, err := inspectVideoPayload(packet.Codec, payload)
	if err != nil {
		m.suppressInvalidVideo()
		return mediaFrame{}, nil
	}
	if packet.Kind == baichuan.MediaVideoI {
		if !info.keyframe || !info.fullParameters &&
			(info.hasParameters || m.videoResync || m.videoParams == "") {
			m.suppressInvalidVideo()
			return mediaFrame{}, nil
		}
	}
	if packet.Kind == baichuan.MediaVideoI && info.fullParameters {
		same, candidate, err := m.videoParameters(packet.Codec, payload)
		if err != nil {
			m.suppressInvalidVideo()
			return mediaFrame{}, nil
		}
		if !same {
			if candidate == m.videoCandidate {
				return mediaFrame{}, mediaErrorf("reolink: %s parameter sets changed", packet.Codec)
			}
			m.videoCandidate = candidate
			m.videoResync = true
			return mediaFrame{}, nil
		}
		m.videoCandidate = ""
	}
	if m.videoResync && (packet.Kind != baichuan.MediaVideoI || !info.fullParameters) {
		return mediaFrame{}, nil
	}
	timestamp, err := m.videoTS.next(packet.Timestamp, 90000)
	if err != nil {
		return mediaFrame{}, mediaErrorf("reolink: video timestamp: %w", err)
	}
	m.videoResync = false
	frame := mediaFrame{
		track:  trackVideo,
		packet: &rtp.Packet{Header: rtp.Header{Timestamp: timestamp}, Payload: payload},
	}
	if lag := m.audioGap(); lag != 0 {
		frame.silence, frame.gapMs = m.fillAudio(lag), lag/90
	}
	return frame, nil
}

func (m *mediaPipeline) suppressInvalidVideo() {
	m.videoCandidate = ""
	m.videoResync = true
}

func (m *mediaPipeline) videoParameters(codec string, payload []byte) (same bool, candidate string, err error) {
	params, err := videoParameterSignature(codec, payload)
	if err != nil {
		return false, "", err
	}
	return params == m.videoParams, params, nil
}

func (m *mediaPipeline) audioFrame(packet baichuan.MediaPacket) (mediaFrame, error) {
	if m.audioKind == 0 {
		return mediaFrame{}, nil
	}
	if packet.Kind != m.audioKind {
		return mediaFrame{}, mediaErrorf("reolink: audio kind changed from %d to %d", m.audioKind, packet.Kind)
	}
	if packet.Kind == baichuan.MediaAAC {
		config, ok := aacConfig(packet.Data)
		if !ok {
			return mediaFrame{}, mediaErrorf("reolink: invalid AAC packet")
		}
		if config != m.audioConfig {
			return mediaFrame{}, mediaErrorf("reolink: AAC configuration changed")
		}
	}
	payload, samples, err := audioPayload(packet)
	if err != nil {
		return mediaFrame{}, err
	}
	frame := mediaFrame{
		track:   trackAudio,
		packet:  &rtp.Packet{Header: rtp.Header{Timestamp: uint32(m.audioTS)}, Payload: payload},
		samples: samples,
	}
	m.audioTS += uint64(samples)
	m.audioSinceVideo = true
	return frame, nil
}

// audioGap runs on each video frame and returns the audio lag in 90 kHz ticks once it should be
// filled, or 0. While audio flows, audioTS (the end of the last audio frame) is within about one
// audio frame of the video time. During a gap it is not measured, so the whole gap is found at
// once when audio is back and the lag has lasted audioLagHold.
func (m *mediaPipeline) audioGap() uint64 {
	if !m.audioSinceVideo || !m.audioFill || m.audioRate == 0 {
		return 0
	}
	m.audioSinceVideo = false
	offset := int64(m.videoTS.value) - int64(rescaleTimestamp(m.audioTS, m.audioRate, 90000))
	if !m.avOffsetSet {
		m.avOffset, m.avOffsetSet = offset, true
		return 0
	}
	lag := offset - m.avOffset
	if lag <= int64(maxAudioLag/time.Millisecond)*90 {
		m.audioLagged = false
		return 0
	}
	if !m.audioLagged {
		m.audioLagged, m.audioLagSince = true, m.videoTS.value
		return 0
	}
	if m.videoTS.value-m.audioLagSince < uint64(audioLagHold/time.Millisecond)*90 {
		return 0
	}
	m.audioLagged = false
	if lag > int64(maxAudioFill/time.Millisecond)*90 {
		// not a dropped burst; take the new offset rather than send minutes of silence
		m.avOffset = offset
		return 0
	}
	return uint64(lag)
}

// fillAudio returns silent audio frames covering lag (90 kHz ticks) and advances audioTS past
// them. The silence is counted like any other audio, so every consumer keeps audio in step with
// video: the RTSP and MP4 outputs count AAC frames and ignore their timestamps.
func (m *mediaPipeline) fillAudio(lag uint64) []mediaFrame {
	samples := rescaleTimestamp(lag, 90000, m.audioRate)
	var frames []mediaFrame
	for samples > 0 {
		var payload []byte
		var n uint32
		if m.audioKind == baichuan.MediaAAC {
			// whole frames only: a remainder under half a frame stays as lag
			if samples < 512 {
				break
			}
			payload, n = aacSilence, 1024
		} else {
			n = uint32(min(samples, 1024))
			payload = bytes.Repeat([]byte{pcm.PCMtoPCMA(0)}, int(n))
		}
		frames = append(frames, mediaFrame{
			track:   trackAudio,
			packet:  &rtp.Packet{Header: rtp.Header{Timestamp: uint32(m.audioTS)}, Payload: payload},
			samples: n,
			silent:  true,
		})
		m.audioTS += uint64(n)
		samples -= min(samples, uint64(n))
	}
	return frames
}

type mediaProbe struct {
	packets []baichuan.MediaPacket
	bytes   int
}

func (p *mediaProbe) retain(packet baichuan.MediaPacket) error {
	if packet.Kind == baichuan.MediaVideoI {
		p.reset()
	}
	if len(packet.Data) > maxProbeBytes-p.bytes {
		return mediaErrorf("reolink: codec probe exceeds %d bytes", maxProbeBytes)
	}
	if len(p.packets) >= maxProbePackets {
		return mediaErrorf("reolink: codec probe exceeds %d packets", maxProbePackets)
	}
	packet.Data = append([]byte(nil), packet.Data...)
	p.packets = append(p.packets, packet)
	p.bytes += len(packet.Data)
	return nil
}

func (p *mediaProbe) reset() {
	clear(p.packets)
	p.packets = p.packets[:0]
	p.bytes = 0
}

func (p *mediaProbe) release() {
	p.reset()
	p.packets = nil
}

func aacConfig(data []byte) (uint16, bool) {
	if !aac.IsADTS(data) {
		return 0, false
	}
	return uint16(data[2]&0xfd)<<8 | uint16(data[3]&0xc0), true
}

func audioPayload(packet baichuan.MediaPacket) ([]byte, uint32, error) {
	if packet.Kind == baichuan.MediaADPCM {
		samples, err := baichuan.DecodeADPCMBlock(packet.Data)
		if err != nil {
			return nil, 0, mediaErrorf("reolink: invalid ADPCM packet: %w", err)
		}
		payload := make([]byte, len(samples))
		for i, sample := range samples {
			payload[i] = pcm.PCMtoPCMA(sample)
		}
		return payload, uint32(len(samples)), nil
	}
	if packet.Kind != baichuan.MediaAAC || !aac.IsADTS(packet.Data) {
		return nil, 0, mediaErrorf("reolink: invalid AAC packet")
	}
	size := int(aac.ReadADTSSize(packet.Data))
	header := aac.ADTSHeaderLen(packet.Data)
	if size != len(packet.Data) || header >= size {
		return nil, 0, mediaErrorf("reolink: invalid AAC packet size")
	}
	samples := uint32(packet.Data[6]&3+1) * 1024
	return packet.Data[header:size], samples, nil
}

type mediaClock struct {
	set       bool
	last      uint32
	value     uint64
	remainder uint64
}

func (c *mediaClock) next(timestamp, rate uint32) (uint32, error) {
	if !c.set {
		c.set = true
		c.last = timestamp
		return uint32(c.value), nil
	}
	delta := timestamp - c.last
	if delta >= 1<<31 || delta > maxTimestampStep {
		return uint32(c.value), fmt.Errorf("camera clock discontinuity: %d to %d microseconds", c.last, timestamp)
	}
	c.last = timestamp
	scaled := uint64(delta)*uint64(rate) + c.remainder
	c.value += scaled / 1_000_000
	c.remainder = scaled % 1_000_000
	return uint32(c.value), nil
}

func (c *mediaClock) current() (uint64, bool) {
	return c.value, c.set
}

func nowTimestamp(rate uint32) uint64 {
	now := uint64(time.Now().UnixNano())
	return now/uint64(time.Second)*uint64(rate) + now%uint64(time.Second)*uint64(rate)/uint64(time.Second)
}
