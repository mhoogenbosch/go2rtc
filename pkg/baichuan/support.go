package baichuan

import (
	"context"
	"encoding/xml"
	"time"
)

const (
	maxSupportBody = 64 << 10
	// supportTimeout bounds the speaker query, so a camera that ignores message 199 still
	// leaves the talk ability query its time
	supportTimeout = 2 * time.Second
)

// supportInfo is the part of the Support message (199) that says whether the device has a
// speaker. Every Reolink reports talk in its abilities, cameras without a speaker included; the
// Support message sets audioTalk to 0 on those (an RLC-510WA here, 1 on an RLC-811A, RLC-833A,
// E1 Pro and Video Doorbell PoE).
type supportInfo struct {
	XMLName    xml.Name `xml:"body"`
	ChannelNum *int     `xml:"Support>channelNum"`
	AudioTalk  *int     `xml:"Support>audioTalk"`
}

// parseSpeaker reports whether a single-channel device says it has a speaker. known is false
// when the body does not say: no audioTalk element, unreadable XML, or a recorder or hub with
// several channels, whose device-level value says nothing about one camera.
func parseSpeaker(body []byte) (present, known bool) {
	if len(body) > maxSupportBody {
		return false, false
	}
	var info supportInfo
	if err := xml.Unmarshal(body, &info); err != nil || info.AudioTalk == nil {
		return false, false
	}
	if info.ChannelNum != nil && *info.ChannelNum > 1 {
		return false, false
	}
	return *info.AudioTalk != 0, true
}

// speaker asks the device whether it has a speaker. Any error leaves it unknown.
func (c *Client) speaker(ctx context.Context) (present, known bool) {
	ctx, cancel := context.WithTimeout(ctx, supportTimeout)
	defer cancel()
	response, err := c.roundTrip(ctx, request{command: commandSupport, class: classOffset})
	if err != nil {
		return false, false
	}
	return parseSpeaker(response.payload)
}
