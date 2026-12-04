// Package g722 decodes ITU-T G.722 (sub-band ADPCM, 16 kHz wideband audio) at 64 kbit/s.
//
// Browsers offer G.722 in WebRTC next to Opus and G.711. Unlike G.711 it carries 16 kHz audio,
// and unlike Opus it decodes in a few hundred lines of plain Go. RTP signals it with a clock rate
// of 8000 for historical reasons (RFC 3551), but each byte holds two 16 kHz samples.
package g722

// Decoder holds the state of one G.722 stream. The zero value is not ready; use NewDecoder.
type Decoder struct {
	low, high band
	x         [24]int // receive QMF delay line
}

type band struct {
	s, sp, sz int
	r, a, ap  [3]int
	p         [3]int
	d, b, bp  [7]int
	sg        [7]int
	nb, det   int
}

func NewDecoder() *Decoder {
	d := &Decoder{}
	d.low.det = 32
	d.high.det = 8
	return d
}

// Decode converts G.722 bytes (64 kbit/s mode) to 16 kHz signed 16-bit samples, two per byte.
func (d *Decoder) Decode(payload []byte) []int16 {
	out := make([]int16, 0, 2*len(payload))
	for _, code := range payload {
		rlow := d.decodeLow(int(code) & 0x3f)
		rhigh := d.decodeHigh(int(code) >> 6)

		// receive QMF: two 16 kHz samples from one low and one high band sample
		copy(d.x[:], d.x[2:])
		d.x[22] = rlow + rhigh
		d.x[23] = rlow - rhigh
		var even, odd int
		for i := 0; i < 12; i++ {
			even += d.x[2*i] * qmf[i]
			odd += d.x[2*i+1] * qmf[11-i]
		}
		out = append(out, int16(clamp(odd>>11, -32768, 32767)), int16(clamp(even>>11, -32768, 32767)))
	}
	return out
}

func (d *Decoder) decodeLow(code int) int {
	b := &d.low
	// reconstruction uses all six bits, adaptation only the top four
	rlow := clamp(b.s+(b.det*qm6[code])>>15, -16384, 16383)
	code4 := code >> 2
	dlow := (b.det * qm4[code4]) >> 15

	nb := (b.nb*127)>>7 + wl[rl42[code4]]
	b.nb = clamp(nb, 0, 18432)
	b.det = scale(b.nb, 8)
	b.adapt(dlow)
	return rlow
}

func (d *Decoder) decodeHigh(code int) int {
	b := &d.high
	dhigh := (b.det * qm2[code]) >> 15
	rhigh := clamp(dhigh+b.s, -16384, 16383)

	nb := (b.nb*127)>>7 + wh[rh2[code]]
	b.nb = clamp(nb, 0, 22528)
	b.det = scale(b.nb, 10)
	b.adapt(dhigh)
	return rhigh
}

// scale is the inverse logarithmic quantizer scale factor (block 3 of the standard)
func scale(nb, shift int) int {
	wd1 := (nb >> 6) & 31
	wd2 := shift - (nb >> 11)
	var wd3 int
	if wd2 < 0 {
		wd3 = ilb[wd1] << -wd2
	} else {
		wd3 = ilb[wd1] >> wd2
	}
	return wd3 << 2
}

// adapt updates the pole-zero predictor of a band from the quantized difference d (block 4).
func (b *band) adapt(d int) {
	b.d[0] = d
	b.r[0] = sat(b.s + d)
	b.p[0] = sat(b.sz + d)

	// second pole coefficient
	for i := 0; i < 3; i++ {
		b.sg[i] = b.p[i] >> 15
	}
	wd1 := sat(b.a[1] << 2)
	wd2 := wd1
	if b.sg[0] == b.sg[1] {
		wd2 = -wd1
	}
	if wd2 > 32767 {
		wd2 = 32767
	}
	wd3 := wd2 >> 7
	if b.sg[0] == b.sg[2] {
		wd3 += 128
	} else {
		wd3 -= 128
	}
	wd3 += (b.a[2] * 32512) >> 15
	b.ap[2] = clamp(wd3, -12288, 12288)

	// first pole coefficient
	if b.sg[0] == b.sg[1] {
		wd1 = 192
	} else {
		wd1 = -192
	}
	wd2 = (b.a[1] * 32640) >> 15
	b.ap[1] = sat(wd1 + wd2)
	limit := sat(15360 - b.ap[2])
	b.ap[1] = clamp(b.ap[1], -limit, limit)

	// zero coefficients
	step := 128
	if d == 0 {
		step = 0
	}
	b.sg[0] = d >> 15
	for i := 1; i < 7; i++ {
		b.sg[i] = b.d[i] >> 15
		wd2 = -step
		if b.sg[i] == b.sg[0] {
			wd2 = step
		}
		b.bp[i] = sat(wd2 + (b.b[i]*32640)>>15)
	}

	// delay lines
	for i := 6; i > 0; i-- {
		b.d[i] = b.d[i-1]
		b.b[i] = b.bp[i]
	}
	for i := 2; i > 0; i-- {
		b.r[i] = b.r[i-1]
		b.p[i] = b.p[i-1]
		b.a[i] = b.ap[i]
	}

	// pole and zero section outputs, and the new prediction
	pole := (b.a[1]*sat(b.r[1]+b.r[1]))>>15 + (b.a[2]*sat(b.r[2]+b.r[2]))>>15
	b.sp = sat(pole)
	zero := 0
	for i := 6; i > 0; i-- {
		zero += (b.b[i] * sat(b.d[i]+b.d[i])) >> 15
	}
	b.sz = sat(zero)
	b.s = sat(b.sp + b.sz)
}

func sat(v int) int {
	return clamp(v, -32768, 32767)
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// Tables from ITU-T G.722.

var qmf = [12]int{3, -11, 12, 32, -210, 951, 3876, -805, 362, -156, 53, -11}

var qm2 = [4]int{-7408, -1616, 7408, 1616}

var qm4 = [16]int{
	0, -20456, -12896, -8968, -6288, -4240, -2584, -1200,
	20456, 12896, 8968, 6288, 4240, 2584, 1200, 0,
}

var qm6 = [64]int{
	-136, -136, -136, -136, -24808, -21904, -19008, -16704,
	-14984, -13512, -12280, -11192, -10232, -9360, -8576, -7856,
	-7192, -6576, -6000, -5456, -4944, -4464, -4008, -3576,
	-3168, -2776, -2400, -2032, -1688, -1360, -1040, -728,
	24808, 21904, 19008, 16704, 14984, 13512, 12280, 11192,
	10232, 9360, 8576, 7856, 7192, 6576, 6000, 5456,
	4944, 4464, 4008, 3576, 3168, 2776, 2400, 2032,
	1688, 1360, 1040, 728, 432, 136, -432, -136,
}

var wl = [8]int{-60, -30, 58, 172, 334, 538, 1198, 3042}

var rl42 = [16]int{0, 7, 6, 5, 4, 3, 2, 1, 7, 6, 5, 4, 3, 2, 1, 0}

var wh = [3]int{0, -214, 798}

var rh2 = [4]int{2, 1, 2, 1}

var ilb = [32]int{
	2048, 2093, 2139, 2186, 2233, 2282, 2332, 2383,
	2435, 2489, 2543, 2599, 2656, 2714, 2774, 2834,
	2896, 2960, 3025, 3091, 3158, 3228, 3298, 3371,
	3444, 3520, 3597, 3676, 3756, 3838, 3922, 4008,
}
