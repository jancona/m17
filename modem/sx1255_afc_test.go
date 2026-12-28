package modem

import (
	"math"
	"math/cmplx"
	"math/rand"
	"slices"
	"testing"

	"github.com/jancona/m17"
)

// TestFMDemodAFCRestartsOnCarrier: idle noise that demodulates to a nonzero
// mean must not carry over into a transmission. A weak tone at +1000 Hz
// stands in for the biased idle noise; a strong carrier then arrives at
// -500 Hz. Within 20-40 ms of its arrival the AFC output must be near zero.
func TestFMDemodAFCRestartsOnCarrier(t *testing.T) {
	const fs = 25000.0
	f := NewFMDemodAFC(4000, 25, 2500)
	var in []complex128
	for i := range int(fs) { // 1 s idle
		in = append(in, 0.01*cmplx.Rect(1, 2*math.Pi*1000*float64(i)/fs))
	}
	for i := range int(fs / 5) { // 200 ms carrier
		in = append(in, cmplx.Rect(1, -2*math.Pi*500*float64(i)/fs))
	}
	out := f.Process(in)
	var m float64
	a, b := int(fs)+int(fs*0.020), int(fs)+int(fs*0.040)
	for _, v := range out[a:b] {
		m += v
	}
	hz := m / float64(b-a) * fs / (2 * math.Pi)
	if math.Abs(hz) > 25 {
		t.Errorf("AFC output 20-40 ms after the carrier arrived averages %+.0f Hz, want near 0", hz)
	}
}

// TestFMDemodAFCSteadyCarrier: a carrier whose level wanders by a few dB
// over a long over must not restart the estimate. The carrier is 400 Hz off;
// after it has settled, the output must stay centred to the end.
func TestFMDemodAFCSteadyCarrier(t *testing.T) {
	const fs = 25000.0
	f := NewFMDemodAFC(4000, 25, 2500)
	var in []complex128
	for i := range int(fs / 2) {
		in = append(in, 0.01*cmplx.Rect(1, 2*math.Pi*1000*float64(i)/fs))
	}
	for i := range int(fs * 3) { // 3 s, level wandering +-3 dB at 2 Hz
		amp := math.Pow(10, 3*math.Sin(2*math.Pi*2*float64(i)/fs)/20)
		in = append(in, complex(amp, 0)*cmplx.Rect(1, 2*math.Pi*400*float64(i)/fs))
	}
	out := f.Process(in)
	for _, sec := range []float64{1, 2, 3} {
		a := int(fs/2 + fs*(sec-0.2))
		var m float64
		for _, v := range out[a : a+int(fs/10)] {
			m += v
		}
		if hz := m / (fs / 10) * fs / (2 * math.Pi); math.Abs(hz) > 10 {
			t.Errorf("%.0f s into the carrier the AFC output averages %+.0f Hz, want near 0", sec, hz)
		}
	}
}

// TestFMDemodAFCPicketFencing: mobile flutter, with the carrier dropping to
// the noise for 15 ms every 80 ms, must not restart the estimate; the output
// stays centred.
func TestFMDemodAFCPicketFencing(t *testing.T) {
	const fs = 25000.0
	f := NewFMDemodAFC(4000, 25, 2500)
	var in []complex128
	for i := range int(fs / 2) {
		in = append(in, 0.01*cmplx.Rect(1, 2*math.Pi*1000*float64(i)/fs))
	}
	for i := range int(fs * 2) {
		ph := cmplx.Rect(1, 2*math.Pi*400*float64(i)/fs)
		if i%int(fs*0.080) < int(fs*0.015) {
			in = append(in, 0.01*ph) // dropout into the noise
		} else {
			in = append(in, ph)
		}
	}
	out := f.Process(in)
	for _, sec := range []float64{0.5, 1, 1.5, 2} {
		a := int(fs/2 + fs*(sec-0.16))
		var m float64
		for _, v := range out[a : a+int(fs*0.16)] { // two whole 80 ms cycles
			m += v
		}
		if hz := m / (fs * 0.16) * fs / (2 * math.Pi); math.Abs(hz) > 10 {
			t.Errorf("%.1f s into the fading carrier the AFC output averages %+.0f Hz, want near 0", sec, hz)
		}
	}
}

// TestFMDemodAFCNoiseSpike: a brief spike during idle must not stop the
// next transmission from restarting the estimate.
func TestFMDemodAFCNoiseSpike(t *testing.T) {
	const fs = 25000.0
	f := NewFMDemodAFC(4000, 25, 2500)
	var in []complex128
	for i := range int(fs) { // 1 s idle, with a 2 ms spike at 0.5 s
		a := 0.01
		if i >= int(fs/2) && i < int(fs/2)+50 {
			a = 0.5
		}
		in = append(in, complex(a, 0)*cmplx.Rect(1, 2*math.Pi*1000*float64(i)/fs))
	}
	for i := range int(fs / 5) {
		in = append(in, cmplx.Rect(1, -2*math.Pi*500*float64(i)/fs))
	}
	out := f.Process(in)
	var m float64
	a, b := int(fs)+int(fs*0.020), int(fs)+int(fs*0.040)
	for _, v := range out[a:b] {
		m += v
	}
	if hz := m / float64(b-a) * fs / (2 * math.Pi); math.Abs(hz) > 25 {
		t.Errorf("after an idle spike, AFC output 20-40 ms into a carrier averages %+.0f Hz, want near 0", hz)
	}
}

// TestSX1255ShortPreambleOffset: a packet with a 40 ms preamble (as OpenRTX
// sends) from a transmitter up to 700 Hz off frequency, after idle noise,
// decodes through the SX1255 receive chain with a clean LSF.
func TestSX1255ShortPreambleOffset(t *testing.T) {
	for _, off := range []float64{0, 300, -300, 700, -700} {
		lsf, pk := decodeIQ(synthPacket(t, off, "the quick brown fox jumps over the lazy dog"), newSX1255RX())
		if len(lsf) != 1 || len(pk) != 1 {
			t.Errorf("offset %+.0f Hz: decoded %d LSF and %d packets, want 1 and 1", off, len(lsf), len(pk))
			continue
		}
		if lsf[0] > 0.5 || pk[0] > 0.5 {
			t.Errorf("offset %+.0f Hz: LSF BER %.2f%%, packet BER %.2f%%, want under 0.5%%", off, lsf[0], pk[0])
		}
	}
}

// TestSX1255CarrierOnFrequency: a transmitter within a few Hz of the receive
// frequency decodes cleanly. The preamble has a steady tone at the carrier
// frequency, which is then as good as DC. The DC removal must not learn it
// and go on subtracting it from the LSF. The 160 ms preamble is what a
// Baofeng DM-32UV sends; it gives the DC removal longer to go wrong.
func TestSX1255CarrierOnFrequency(t *testing.T) {
	for _, preambles := range []int{1, 4} {
		for _, off := range []float64{0, 1, -1, 2, -2, 5, -5, 10, -10} {
			lsf, pk := decodeIQ(synthPacketPreamble(t, off, preambles, "OK"), newSX1255RX())
			if len(lsf) != 1 || len(pk) != 1 {
				t.Errorf("%d ms preamble, offset %+.0f Hz: decoded %d LSF and %d packets, want 1 and 1",
					40*preambles, off, len(lsf), len(pk))
				continue
			}
			if lsf[0] > 0.5 || pk[0] > 0.5 {
				t.Errorf("%d ms preamble, offset %+.0f Hz: LSF BER %.2f%%, packet BER %.2f%%, want under 0.5%%",
					40*preambles, off, lsf[0], pk[0])
			}
		}
	}
}

// TestSX1255DCStep: the DC level stepping while the channel is idle raises the
// power like a carrier arriving, but must not leave the receiver deaf. A
// transmission weaker than the step decodes 10 s later.
func TestSX1255DCStep(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	noise := func() complex128 { return complex(r.NormFloat64(), r.NormFloat64()) * 0.003 }
	const step = 0.5
	var iq []complex128
	for range sampleRateSX1255 { // 1 s before the step
		iq = append(iq, noise())
	}
	for range 10 * sampleRateSX1255 {
		iq = append(iq, step+noise())
	}
	for _, s := range synthPacket(t, 300, "OK") {
		iq = append(iq, step+s)
	}
	if lsf, pk := decodeIQ(iq, newSX1255RX()); len(lsf) != 1 || len(pk) != 1 {
		t.Errorf("10 s after a DC step: decoded %d LSF and %d packets, want 1 and 1", len(lsf), len(pk))
	}
}

// synthPacket builds IQ at 125 kSa/s: noise, then a 40 ms preamble, LSF,
// packet frames and EOT, with the carrier offset by offHz and a DC leak.
func synthPacket(t *testing.T, offHz float64, text string) []complex128 {
	return synthPacketPreamble(t, offHz, 1, text)
}

// synthPacketPreamble is synthPacket with a preamble of the given number of
// 40 ms frames.
func synthPacketPreamble(t *testing.T, offHz float64, preambles int, text string) []complex128 {
	p, err := m17.NewPacket("N1ADJ", "N1ADJ 8", m17.PacketTypeSMS, append([]byte(text), 0))
	if err != nil {
		t.Fatal(err)
	}
	var syms []m17.Symbol
	for range preambles {
		syms = m17.AppendPreamble(syms, m17.LSFPreamble)
	}
	ls, err := generateLSFSymbols(p.LSF)
	if err != nil {
		t.Fatal(err)
	}
	syms = append(syms, ls...)
	data := p.PayloadBytes()
	for n := 0; n*25 < len(data); n++ {
		chunk := make([]byte, 26)
		left := copy(chunk, data[n*25:])
		if (n+1)*25 < len(data) {
			chunk[25] = byte(n << 2)
		} else {
			chunk[25] = byte(1<<7 | min(left, 25)<<2)
		}
		b, _ := m17.ConvolutionalEncode(chunk, m17.PacketPuncturePattern, m17.PacketModeFinalBit)
		syms = m17.AppendSyncwordSymbols(syms, m17.PacketSync)
		syms = m17.AppendBits(syms, m17.RandomizeBits(m17.InterleaveBits(m17.NewPayloadBits(b))))
	}
	syms = m17.AppendEOT(syms)
	shaper := NewTXPulseShaper(rrcTaps5, 5)
	rs := NewRationalResampler(125, 24)
	fm := NewBatchFMModulator(float64(sampleRateSX1255))
	bb := shaper.Process(syms)
	for i := range bb {
		bb[i] *= math.Sqrt(5)
	}
	sig := fm.Modulate(rs.Process(bb), 800)
	r := rand.New(rand.NewSource(1))
	noise := func() complex128 { return complex(r.NormFloat64(), r.NormFloat64()) * 0.003 }
	leak := complex(0.01, 0.004)
	var out []complex128
	for range sampleRateSX1255 / 2 { // 500 ms idle
		out = append(out, leak+noise())
	}
	w := 2 * math.Pi * offHz / float64(sampleRateSX1255)
	for i, s := range sig {
		out = append(out, 0.3*s*cmplx.Rect(1, w*float64(i))+leak+noise())
	}
	for range sampleRateSX1255 / 5 {
		out = append(out, leak+noise())
	}
	return out
}

func decodeIQ(iqs []complex128, rx *sx1255RX) (lsf, pk []float64) {
	dec := m17.NewDecoder(
		func(l m17.LSF, b float64) error { lsf = append(lsf, b); return nil },
		func(m17.LSF, []byte, uint16, uint16, float64) error { return nil },
		func(m17.LSF, float64) error { return nil },
		func(m17.LSF, uint16, uint16, float64) error { return nil },
		func(l m17.LSF, p []byte, b float64) error { pk = append(pk, b); return nil })
	const sps = 5
	syms := receiveSX1255(rx, iqs)
	need := 2*(m17.SymbolsPerFrame*sps) + 16*sps
	for off := 0; off+need < len(syms); {
		dist, typ, dc := syncDistance(syms, off, sps)
		thr := syncThreshold(typ)
		if dist >= thr {
			off++
			continue
		}
		rest, pld, _ := extractPayload(dist, dc, typ, syms[off:], sps)
		dec.DecodeFrame(typ, pld)
		off += len(syms[off:]) - len(rest)
	}
	return
}

// receiveSX1255 returns the symbols rx makes of iq, fed to it in blocks of the
// size captureLoop reads.
func receiveSX1255(rx *sx1255RX, iq []complex128) []m17.Symbol {
	var syms []m17.Symbol
	for block := range slices.Chunk(iq, captureReadFramesSX1255) {
		for _, s := range rx.Process(block) {
			syms = append(syms, m17.Symbol(s))
		}
	}
	return syms
}
