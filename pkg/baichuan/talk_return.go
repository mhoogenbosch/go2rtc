package baichuan

import "encoding/binary"

// TalkReturn is one block of what a camera in mixAudioStream talk mode sends back while a talk
// session is open, whether or not anything is being sent to it: its microphone and the signal
// its speaker played, as 16-bit samples at the talk sample rate. A Reolink Video Doorbell PoE sends
// one every 64 ms (1024 samples at 16 kHz). An echo canceller needs exactly this pair.
type TalkReturn struct {
	Mic, Ref []int16
}

// parseTalkReturn reads a talk return payload (message 202 from the camera). Layout, as measured
// on a Video Doorbell PoE and described for other cameras in VoltTech21/reostream's notes: an
// 8-byte media magic ("01dcH264", though nothing in it is video), the data length (u32 LE) at 8,
// the inner header length (u32 LE) at 12, a timestamp at 16, the inner header from 24, then the
// data: the microphone samples followed by as many reference samples.
func parseTalkReturn(p []byte) (TalkReturn, bool) {
	if len(p) < 24 || string(p[2:4]) != "dc" {
		return TalkReturn{}, false
	}
	size := int(binary.LittleEndian.Uint32(p[8:12]))
	inner := int(binary.LittleEndian.Uint32(p[12:16]))
	start := 24 + inner
	if inner < 0 || inner > len(p) || size <= 0 || size%4 != 0 || start+size > len(p) || start+size < start {
		return TalkReturn{}, false
	}
	half := size / 2
	mic, ref := make([]int16, half/2), make([]int16, half/2)
	for i := range mic {
		mic[i] = int16(binary.LittleEndian.Uint16(p[start+2*i:]))
		ref[i] = int16(binary.LittleEndian.Uint16(p[start+half+2*i:]))
	}
	return TalkReturn{Mic: mic, Ref: ref}, true
}

// OnReturn hands every talk return block of this session to h, on the client's read goroutine:
// h must not block. Only one talk session per client receives them; a later OnReturn replaces an
// earlier one, and Close stops them.
func (t *Talk) OnReturn(h func(TalkReturn)) {
	t.client.talkReturnMu.Lock()
	t.client.talkReturn, t.client.talkReturnOwner = h, t
	t.client.talkReturnMu.Unlock()
}

func (c *Client) deliverTalkReturn(payload []byte) {
	c.talkReturnMu.RLock()
	h := c.talkReturn
	c.talkReturnMu.RUnlock()
	if h == nil {
		return
	}
	if r, ok := parseTalkReturn(payload); ok {
		h(r)
	}
}
