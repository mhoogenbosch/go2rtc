package baichuan

import (
	"context"
	"encoding/binary"
	"os"
	"testing"
)

// testdata/talk-return-doorbell.bin: one talk return from a Video Doorbell PoE while it played a tone.
func TestParseTalkReturn(t *testing.T) {
	p, err := os.ReadFile("testdata/talk-return-doorbell.bin")
	if err != nil {
		t.Fatal(err)
	}
	r, ok := parseTalkReturn(p)
	if !ok || len(r.Mic) != 1024 || len(r.Ref) != 1024 {
		t.Fatalf("parse = %v, mic %d, ref %d; want 1024 each", ok, len(r.Mic), len(r.Ref))
	}
	if want := int16(binary.LittleEndian.Uint16(p[64:])); r.Mic[0] != want {
		t.Fatalf("first mic sample %d, want %d (data starts at 24 + 40)", r.Mic[0], want)
	}
	if want := int16(binary.LittleEndian.Uint16(p[64+2048:])); r.Ref[0] != want {
		t.Fatalf("first ref sample %d, want %d", r.Ref[0], want)
	}
	for _, bad := range [][]byte{nil, p[:23], p[:1000], append([]byte("xxxx"), p[4:]...)} {
		if _, ok := parseTalkReturn(bad); ok {
			t.Fatalf("accepted a broken payload of %d bytes", len(bad))
		}
	}
	// lengths that point past the end
	broken := append([]byte(nil), p...)
	binary.LittleEndian.PutUint32(broken[8:], 1<<30)
	if _, ok := parseTalkReturn(broken); ok {
		t.Fatal("accepted a data length past the end")
	}
	binary.LittleEndian.PutUint32(broken[8:], 4096)
	binary.LittleEndian.PutUint32(broken[12:], 1<<31)
	if _, ok := parseTalkReturn(broken); ok {
		t.Fatal("accepted an inner header length past the end")
	}
}

func TestTalkReturnHandlerFollowsTheSession(t *testing.T) {
	p, err := os.ReadFile("testdata/talk-return-doorbell.bin")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := NewConfig("camera.local", "admin", "password").normalized()
	if err != nil {
		t.Fatal(err)
	}
	c := newClient(context.Background(), cfg, &failingTransport{closed: make(chan struct{})})
	defer c.Close()
	first, second := &Talk{client: c, closeDone: make(chan struct{})}, &Talk{client: c, closeDone: make(chan struct{})}
	var got1, got2 int
	first.OnReturn(func(TalkReturn) { got1++ })
	c.deliverTalkReturn(p)
	second.OnReturn(func(TalkReturn) { got2++ })
	c.deliverTalkReturn(p)
	// closing the replaced session must not remove the newer handler (a closed client makes
	// Close return at once, after it has dropped its own handler)
	c.cancel()
	if err := first.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	c.deliverTalkReturn(p)
	if got1 != 1 || got2 != 2 {
		t.Fatalf("after closing the older session: first %d, second %d; want 1 and 2", got1, got2)
	}
	if err := second.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	c.deliverTalkReturn(p)
	if got2 != 2 {
		t.Fatalf("after closing the newer session: second %d deliveries, want still 2", got2)
	}
}
