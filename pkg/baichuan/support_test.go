package baichuan

import (
	"context"
	"errors"
	"net"
	"os"
	"testing"
	"time"
)

func TestParseSpeaker(t *testing.T) {
	for _, test := range []struct {
		name           string
		body           string
		present, known bool
	}{
		{"speaker", `<body><Support version="1.1"><channelNum>1</channelNum><audioTalk>1</audioTalk></Support></body>`, true, true},
		{"no speaker", `<body><Support version="1.1"><channelNum>1</channelNum><audioTalk>0</audioTalk></Support></body>`, false, true},
		{"recorder", `<body><Support><channelNum>8</channelNum><audioTalk>0</audioTalk></Support></body>`, false, false},
		{"no channelNum", `<body><Support><audioTalk>0</audioTalk></Support></body>`, false, false},
		{"empty", `<body><Support><channelNum>1</channelNum><audioTalk></audioTalk></Support></body>`, false, false},
		{"self-closing", `<body><Support><channelNum>1</channelNum><audioTalk/></Support></body>`, false, false},
		{"not a number", `<body><Support><channelNum>1</channelNum><audioTalk>yes</audioTalk></Support></body>`, false, false},
		{"silent", `<body><Support><channelNum>1</channelNum></Support></body>`, false, false},
		{"broken", `<body><Support><audioTalk>1`, false, false},
		// a per-channel item must not be read as the device value
		{"item only", `<body><Support><channelNum>1</channelNum><item><chnID>0</chnID><audioTalk>0</audioTalk></item></Support></body>`, false, false},
	} {
		present, known := parseSpeaker([]byte(test.body))
		if present != test.present || known != test.known {
			t.Fatalf("%s: got present=%v known=%v", test.name, present, known)
		}
	}
}

// serveSupport answers login, then message 199 with the given status and body; when talk is
// set it then expects the talk ability query and refuses it with 422.
func serveSupport(conn net.Conn, cfg Config, status uint16, body string, talk bool) (talkAsked bool, err error) {
	defer conn.Close()
	aes, err := serveLogin(conn, cfg)
	if err != nil {
		return false, err
	}
	for {
		frame, err := readFrame(conn, cfg.Limits)
		if err != nil {
			return talkAsked, nil
		}
		msg, err := decodeFrame(frame, aes, false)
		if err != nil {
			return talkAsked, err
		}
		h := header{Command: msg.header.Command, Sequence: msg.header.Sequence, Class: classOffset}
		var payload []byte
		switch msg.header.Command {
		case commandSupport:
			if status == 0 {
				continue // never answer
			}
			h.ResponseCode, payload = status, []byte(body)
		case commandTalkAbility:
			if !talk {
				return talkAsked, errors.New("talk ability asked although the device has no speaker")
			}
			talkAsked = true
			h.ResponseCode = 422
		default:
			continue
		}
		if err = writeTestFrame(conn, h, nil, payload, aes, false); err != nil {
			return talkAsked, err
		}
	}
}

func probeAgainst(t *testing.T, status uint16, body string, talk bool) (error, bool) {
	t.Helper()
	clientConn, cameraConn := net.Pipe()
	cfg, err := NewConfig("camera.local", "admin", "password").normalized()
	if err != nil {
		t.Fatal(err)
	}
	client := newClient(context.Background(), cfg, clientConn)
	type result struct {
		asked bool
		err   error
	}
	done := make(chan result, 1)
	go func() {
		asked, err := serveSupport(cameraConn, cfg, status, body, talk)
		done <- result{asked, err}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, probeErr := client.ProbeTalk(ctx, 0)
	_ = client.Close()
	res := <-done
	if res.err != nil {
		t.Fatal(res.err)
	}
	return probeErr, res.asked
}

func TestProbeTalkStopsWithoutSpeaker(t *testing.T) {
	err, _ := probeAgainst(t, 200, `<body><Support><channelNum>1</channelNum><audioTalk>0</audioTalk></Support></body>`, false)
	var unsupported *UnsupportedTalkError
	if !errors.As(err, &unsupported) {
		t.Fatalf("ProbeTalk on a device without speaker = %v, want UnsupportedTalkError", err)
	}
}

func TestProbeTalkFallsBackWhenSupportFails(t *testing.T) {
	_, asked := probeAgainst(t, 400, ``, true)
	if !asked {
		t.Fatal("a refused Support query must fall back to the talk ability query")
	}
}

func TestParseSpeakerRealSupport(t *testing.T) {
	// an RLC-811A (with speaker), as the camera sent it
	body, err := os.ReadFile("testdata/support-rlc811a.xml")
	if err != nil {
		t.Fatal(err)
	}
	if present, known := parseSpeaker(body); !present || !known {
		t.Fatalf("RLC-811A: present=%v known=%v, want true true", present, known)
	}
}

func TestProbeTalkSurvivesSilentSupport(t *testing.T) {
	// a camera that never answers 199: the talk ability query must still be asked in time
	start := time.Now()
	_, asked := probeAgainst(t, 0, "", true)
	if !asked {
		t.Fatal("talk ability not asked after an unanswered Support query")
	}
	if elapsed := time.Since(start); elapsed > 2500*time.Millisecond {
		t.Fatalf("probe took %v", elapsed)
	}
}
