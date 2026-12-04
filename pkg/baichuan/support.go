package baichuan

import (
	"context"
	"encoding/xml"
	"strconv"
	"strings"
	"time"
)

const (
	// maxSupportBody is generous: a frame over the limit closes the whole client, video included
	maxSupportBody = 256 << 10
	// supportTimeout bounds the speaker query, so a camera that ignores message 199 still
	// leaves the talk ability query its time (and never more than half of what is left)
	supportTimeout = 2 * time.Second
)

// supportInfo is the part of the Support message (199) that says whether the device has a
// speaker. Every Reolink reports talk in its abilities, cameras without a speaker included; the
// Support message sets audioTalk to 0 on those (an RLC-510WA here, 1 on an RLC-811A, RLC-833A,
// E1 Pro and Video Doorbell PoE).
type supportInfo struct {
	XMLName    xml.Name `xml:"body"`
	ChannelNum *string  `xml:"Support>channelNum"`
	AudioTalk  *string  `xml:"Support>audioTalk"`
}

// parseSpeaker reports whether a single-channel device says it has a speaker. known is false
// when the body does not say it plainly: unreadable XML, no channelNum of exactly 1 (a recorder
// or hub, whose device-level value says nothing about one camera), or an audioTalk that is
// empty or not a number.
func parseSpeaker(body []byte) (present, known bool) {
	if len(body) > maxSupportBody {
		return false, false
	}
	var info supportInfo
	if err := xml.Unmarshal(body, &info); err != nil || info.AudioTalk == nil || info.ChannelNum == nil {
		return false, false
	}
	if strings.TrimSpace(*info.ChannelNum) != "1" {
		return false, false
	}
	talk, err := strconv.Atoi(strings.TrimSpace(*info.AudioTalk))
	if err != nil {
		return false, false
	}
	return talk != 0, true
}

// speaker asks the device whether it has a speaker. Any error leaves it unknown.
func (c *Client) speaker(ctx context.Context) (present, known bool) {
	timeout := supportTimeout
	if deadline, ok := ctx.Deadline(); ok {
		timeout = min(timeout, time.Until(deadline)/2)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	response, err := c.roundTrip(ctx, request{command: commandSupport, class: classOffset})
	if err != nil {
		return false, false
	}
	return parseSpeaker(response.payload)
}
