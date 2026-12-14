package main

import (
	"encoding/binary"
	"math"
)

// The line carries 8 kHz A-law. Gemini Live takes 16 kHz PCM and answers in
// 24 kHz PCM, both 16-bit little-endian.

// upsampler turns A-law at 8 kHz into PCM at 16 kHz, adding the sample
// half way between each pair.
type upsampler struct{ last int16 }

func (u *upsampler) pcm16k(alaw []byte) []byte {
	out := make([]byte, 4*len(alaw))
	for i, a := range alaw {
		s := alawToLinear(a)
		binary.LittleEndian.PutUint16(out[4*i:], uint16(int16((int(u.last)+int(s))/2)))
		binary.LittleEndian.PutUint16(out[4*i+2:], uint16(s))
		u.last = s
	}
	return out
}

// downTaps is a windowed-sinc low-pass at 3.4 kHz for 24 kHz audio, which
// keeps what the line can't carry from folding back into it.
var downTaps = func() (h [48]float64) {
	const cutoff = 3400.0 / 24000
	sum := 0.0
	for i := range h {
		x := float64(i) - float64(len(h)-1)/2
		h[i] = math.Sin(2*math.Pi*cutoff*x) / (math.Pi * x) *
			(0.54 - 0.46*math.Cos(2*math.Pi*float64(i)/float64(len(h)-1)))
		sum += h[i]
	}
	for i := range h {
		h[i] /= sum
	}
	return h
}()

// downsampler turns PCM at 24 kHz into A-law at 8 kHz, carrying its filter
// state from one chunk to the next.
type downsampler struct {
	hist  [48]float64
	pos   int
	phase int
	odd   []byte // half a sample left over
}

func (d *downsampler) alaw8k(pcm []byte) []byte {
	pcm = append(d.odd, pcm...)
	out := make([]byte, 0, len(pcm)/6+1)
	for ; len(pcm) >= 2; pcm = pcm[2:] {
		d.hist[d.pos] = float64(int16(binary.LittleEndian.Uint16(pcm)))
		d.pos = (d.pos + 1) % len(d.hist)
		if d.phase++; d.phase < 3 {
			continue
		}
		d.phase = 0
		v := 0.0
		for i, t := range downTaps {
			v += t * d.hist[(d.pos+i)%len(d.hist)]
		}
		out = append(out, linearToAlaw(int16(max(min(v, 32767), -32768))))
	}
	d.odd = append([]byte(nil), pcm...)
	return out
}
