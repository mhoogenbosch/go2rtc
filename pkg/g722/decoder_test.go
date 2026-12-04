package g722

import (
	"encoding/binary"
	"math"
	"os"
	"testing"
)

func readPCM(t *testing.T, name string) []int16 {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	samples := make([]int16, len(data)/2)
	for i := range samples {
		samples[i] = int16(binary.LittleEndian.Uint16(data[2*i:]))
	}
	return samples
}

func snr(ref, got []int16) float64 {
	var signal, noise float64
	for i := range ref {
		s := float64(ref[i])
		e := s - float64(got[i])
		signal += s * s
		noise += e * e
	}
	if noise == 0 {
		return math.Inf(1)
	}
	return 10 * math.Log10(signal/noise)
}

// testdata: 3 s of TTS speech at 16 kHz (zin16k.raw), encoded to G.722 by ffmpeg 7 (zin.g722)
// and decoded back by ffmpeg (zin-ffdec.raw).
func TestDecodeMatchesFFmpeg(t *testing.T) {
	code, err := os.ReadFile("testdata/zin.g722")
	if err != nil {
		t.Fatal(err)
	}
	want := readPCM(t, "testdata/zin-ffdec.raw")
	got := NewDecoder().Decode(code)
	if len(got) != len(want) {
		t.Fatalf("decoded %d samples, ffmpeg %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("sample %d = %d, ffmpeg %d: not bit-exact (SNR %.1f dB)", i, got[i], want[i], snr(want, got))
		}
	}
	// and against the original, after the codec delay (the two QMF filters add 22 samples)
	original := readPCM(t, "testdata/zin16k.raw")
	best, delay := math.Inf(-1), 0
	for lag := 0; lag < 64; lag++ {
		if v := snr(original[:len(original)-lag], got[lag:]); v > best {
			best, delay = v, lag
		}
	}
	t.Logf("SNR against the original: %.1f dB at a delay of %d samples", best, delay)
	if best < 15 {
		t.Fatalf("SNR against the original = %.1f dB, want >= 15", best)
	}
}

func TestDecodeAcrossPackets(t *testing.T) {
	code, err := os.ReadFile("testdata/zin.g722")
	if err != nil {
		t.Fatal(err)
	}
	whole := NewDecoder().Decode(code)
	d := NewDecoder()
	var parts []int16
	for i := 0; i < len(code); i += 160 { // 20 ms RTP packets
		parts = append(parts, d.Decode(code[i:min(i+160, len(code))])...)
	}
	for i := range whole {
		if whole[i] != parts[i] {
			t.Fatalf("sample %d differs when decoded in packets", i)
		}
	}
}

// Random codes reach saturation and table corners that speech does not; ffmpeg decoded the
// same 4000 random bytes (testdata/random-ffdec.raw).
func TestDecodeRandomMatchesFFmpeg(t *testing.T) {
	code, err := os.ReadFile("testdata/random.g722")
	if err != nil {
		t.Fatal(err)
	}
	want := readPCM(t, "testdata/random-ffdec.raw")
	got := NewDecoder().Decode(code)
	if len(got) != len(want) {
		t.Fatalf("decoded %d samples, ffmpeg %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("sample %d = %d, ffmpeg %d", i, got[i], want[i])
		}
	}
}
