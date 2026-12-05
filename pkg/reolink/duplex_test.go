package reolink

import (
	"context"
	"encoding/binary"
	"math"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/pkg/baichuan"
	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/pion/rtp"
)

var duplexFormat = baichuan.TalkFormat{SampleRate: 16000, SamplePrecision: 16, SamplesPerBlock: 1024, Mode: "mixAudioStream"}

func TestDuplexSourceMedias(t *testing.T) {
	opener := &fakeProfileOpener{talk: &duplexFormat}
	registry := testRegistry(opener.open)
	producer, err := registry.Dial("reolink://admin:secret@camera/main?duplex=1")
	if err != nil {
		t.Fatal(err)
	}
	defer producer.Stop()
	var kinds []string
	for _, m := range producer.Medias {
		kinds = append(kinds, m.String())
	}
	got := strings.Join(kinds, " | ")
	if strings.Contains(got, "MPEG4-GENERIC") || !strings.Contains(got, "recvonly, L16/16000") ||
		!strings.Contains(got, "video, recvonly") || !strings.Contains(got, "sendonly") {
		t.Fatalf("duplex medias = %s; want video, L16/16000 and the backchannel, no AAC", got)
	}
	for _, r := range producer.Receivers {
		if r.Codec.Name == core.CodecAAC {
			t.Fatal("duplex source still has the AAC receiver")
		}
	}
}

func TestDuplexNeedsTalkback(t *testing.T) {
	if _, err := parseURL("reolink://admin:secret@camera/main?duplex=1&backchannel=0"); err == nil {
		t.Fatal("duplex without backchannel accepted")
	}
	if _, err := parseURL("reolink://admin:secret@camera/main?duplex=yes"); err == nil {
		t.Fatal("invalid duplex value accepted")
	}
	opener := &fakeProfileOpener{}
	registry := testRegistry(opener.open)
	if _, err := registry.Dial("reolink://admin:secret@camera/main?duplex=1"); err == nil ||
		!strings.Contains(err.Error(), "duplex source requires camera talkback") {
		t.Fatalf("duplex on a camera without talkback: %v", err)
	}
}

// A camera that answers a talk in followVideoStream mode sends no talk return: duplex is refused
// instead of giving a silent track.
func TestDuplexNeedsMixAudioStream(t *testing.T) {
	for _, mode := range []string{"followVideoStream", ""} {
		format := duplexFormat
		format.Mode = mode
		opener := &fakeProfileOpener{talk: &format}
		registry := testRegistry(opener.open)
		_, err := registry.Dial("reolink://admin:secret@camera/main?duplex=1")
		if err == nil || !strings.Contains(err.Error(), "requires talk mode mixAudioStream") {
			t.Fatalf("duplex on a camera in mode %q: %v", mode, err)
		}
		// the refused dial leaves nothing open: no camera state, its profile input closed
		registry.mu.Lock()
		cameras := len(registry.cameras)
		registry.mu.Unlock()
		if cameras != 0 || !opener.input(0).closed.Load() {
			t.Fatalf("refused duplex left %d cameras, input closed %v", cameras, opener.input(0).closed.Load())
		}
		// the same camera without duplex still gets its ordinary backchannel
		producer, err := registry.Dial("reolink://admin:secret@camera/main")
		if err != nil {
			t.Fatalf("plain source on a camera in mode %q: %v", mode, err)
		}
		producer.Stop()
	}
}

func readSamples(t *testing.T, name string) []int16 {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]int16, len(b)/2)
	for i := range out {
		out[i] = int16(binary.LittleEndian.Uint16(b[2*i:]))
	}
	return out
}

func rms(x []int16) float64 {
	var s float64
	for _, v := range x {
		s += float64(v) * float64(v)
	}
	return 10 * math.Log10(s/float64(len(x))+1e-9)
}

// The talk return of the Video Doorbell, fed block by block as the camera sends it, comes out of
// the duplex track with the speaker's echo removed.
func TestDuplexTrackCancelsEcho(t *testing.T) {
	mic := readSamples(t, "../aec/testdata/soft-mic.raw")
	ref := readSamples(t, "../aec/testdata/soft-ref.raw")
	d, _ := newDuplex(duplexFormat)
	var out []int16
	var stamps []uint32
	(&core.Node{Input: func(p *rtp.Packet) {
		stamps = append(stamps, p.Timestamp)
		for i := 0; i+1 < len(p.Payload); i += 2 {
			out = append(out, int16(binary.BigEndian.Uint16(p.Payload[i:])))
		}
	}}).WithParent(&d.recv.Node)
	for off := 0; off+1024 <= len(mic); off += 1024 {
		d.handle(baichuan.TalkReturn{Mic: mic[off : off+1024], Ref: ref[off : off+1024]})
	}
	if len(stamps) < 2 || stamps[1]-stamps[0] != 1024 || d.blocks.Load() != uint64(len(stamps)) {
		t.Fatalf("packets %d, step %d, counted %d; want 1024-sample steps", len(stamps), stamps[1]-stamps[0], d.blocks.Load())
	}
	// the second time the sentence plays (the track lags the input by one canceller block, 256)
	from, to := 7*16000+8000, 10*16000+8000
	got := rms(mic[from:to]) - rms(out[from+256:to+256])
	t.Logf("duplex track: echo %.1f dB lower", got)
	if got < 15 {
		t.Fatalf("duplex track: echo only %.1f dB lower, want >= 15", got)
	}
}

// returnTalk is a fake talk session that records the return handler, like baichuan.Talk.
type returnTalk struct {
	fakeTalk
	mu      sync.Mutex
	handler func(baichuan.TalkReturn)
}

func (r *returnTalk) OnReturn(h func(baichuan.TalkReturn)) {
	r.mu.Lock()
	r.handler = h
	r.mu.Unlock()
}

func TestDuplexKeepsSessionOpen(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d, _ := newDuplex(duplexFormat)
	var opens atomic.Int32
	var last atomic.Pointer[returnTalk]
	b := &backchannel{producer: &Producer{ctx: ctx, cancel: cancel}, format: duplexFormat, duplex: d}
	b.start = func(context.Context) (talkSession, error) {
		opens.Add(1)
		talk := &returnTalk{fakeTalk: fakeTalk{format: duplexFormat}}
		last.Store(talk)
		return talk, nil
	}
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		b.keepOpen(done, nil)
		close(finished)
	}()
	waitFor(t, func() bool { return opens.Load() == 1 })
	talk := last.Load()
	talk.mu.Lock()
	registered := talk.handler != nil
	talk.mu.Unlock()
	if !registered {
		t.Fatal("the talk return handler was not registered")
	}

	// idle does not close a duplex session
	b.mu.Lock()
	b.idleAt = time.Now().Add(-time.Second)
	b.idle = time.NewTimer(time.Hour)
	b.mu.Unlock()
	b.closeIdle()
	b.mu.Lock()
	open := b.talk != nil
	b.mu.Unlock()
	if !open {
		t.Fatal("closeIdle closed a duplex session")
	}

	// after a failure the session comes back
	b.mu.Lock()
	b.talk = nil
	b.mu.Unlock()
	deadline := time.Now().Add(3 * time.Second)
	for opens.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if opens.Load() != 2 {
		t.Fatalf("session reopened %d times after a failure, want once", opens.Load()-1)
	}
	close(done)
	<-finished
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if last.Load().closes != 1 {
		t.Fatal("Close did not close the duplex session")
	}
}

// An open session that stops delivering talk return blocks (the camera ended the talk, for the
// Reolink app for example) is closed and, after the retry pause, opened again.
func TestDuplexReopensSilentSession(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d, _ := newDuplex(duplexFormat)
	var opens atomic.Int32
	var sessions []*returnTalk
	var mu sync.Mutex
	b := &backchannel{producer: &Producer{ctx: ctx, cancel: cancel}, format: duplexFormat, duplex: d}
	b.start = func(context.Context) (talkSession, error) {
		opens.Add(1)
		talk := &returnTalk{fakeTalk: fakeTalk{format: duplexFormat}}
		mu.Lock()
		sessions = append(sessions, talk)
		mu.Unlock()
		return talk, nil
	}
	done := make(chan struct{})
	go b.keepOpen(done, nil)
	defer close(done)
	// closed after duplexStall, reopened after talkRetryDelay, not before
	time.Sleep(duplexStall + time.Second)
	mu.Lock()
	first := sessions[0]
	mu.Unlock()
	b.mu.Lock() // keepOpen closes sessions under b.mu
	closed := first.closes
	b.mu.Unlock()
	if closed != 1 || opens.Load() != 1 {
		t.Fatalf("after a stall: %d closes, %d opens; want the silent session closed and no reopen yet", closed, opens.Load())
	}
	deadline := time.Now().Add(talkRetryDelay + 2*time.Second)
	for opens.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if opens.Load() != 2 {
		t.Fatal("a stalled session was not reopened after the retry pause")
	}
}

// keepOpen ends with the profile, also when the producer is not stopped (a failing redial).
func TestDuplexKeepOpenEndsWithProfile(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d, _ := newDuplex(duplexFormat)
	b := &backchannel{producer: &Producer{ctx: ctx, cancel: cancel}, format: duplexFormat, duplex: d}
	b.start = func(context.Context) (talkSession, error) {
		return &returnTalk{fakeTalk: fakeTalk{format: duplexFormat}}, nil
	}
	profileDone := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		b.keepOpen(make(chan struct{}), profileDone)
		close(finished)
	}()
	close(profileDone)
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("keepOpen still runs after the profile ended")
	}
}
