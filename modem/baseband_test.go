package modem

import (
	"bytes"
	"fmt"
	"math"
	"math/rand"
	"slices"
	"sync"
	"testing"

	"github.com/jancona/m17"
)

// rxResult collects what an m17.Decoder makes of a receiver's frames.
type rxResult struct {
	mu       sync.Mutex
	lsfs     []m17.LSF
	fns      []uint16
	payloads [][]byte
	eots     int
	packets  [][]byte
}

func (r *rxResult) decoder() *m17.Decoder {
	return m17.NewDecoder(
		func(lsf m17.LSF, ber float64) error {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.lsfs = append(r.lsfs, lsf)
			return nil
		},
		func(lsf m17.LSF, payload []byte, sid, fn uint16, ber float64) error {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.fns = append(r.fns, fn)
			r.payloads = append(r.payloads, append([]byte(nil), payload...))
			return nil
		},
		func(lsf m17.LSF, ber float64) error { return nil },
		func(lsf m17.LSF, sid, fn uint16, ber float64) error {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.eots++
			return nil
		},
		func(lsf m17.LSF, payload []byte, ber float64) error {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.packets = append(r.packets, append([]byte(nil), payload...))
			return nil
		},
	)
}

// silence returns n symbol periods of zero deviation at rate.
func silence(n, rate int) []float64 {
	return make([]float64, n*rate/4800)
}

// atRate resamples 24 kSa/s baseband to rate with the library's TX resampler.
func atRate(t *testing.T, bb []float64, rate int) []float64 {
	t.Helper()
	if rate == BasebandSampleRate {
		return bb
	}
	g := gcd(rate, BasebandSampleRate)
	// Flush the resampler's delay with trailing silence.
	in := append(append([]float64(nil), bb...), make([]float64, 200)...)
	return NewBatchResampler(rate/g, BasebandSampleRate/g).Process(in)
}

func testPacket(t *testing.T) *m17.Packet {
	t.Helper()
	text := "Baseband loopback: three packet frames' worth of text, and then some."
	p, err := m17.NewPacket("N1ADJ", "N0CALL", m17.PacketTypeSMS, append([]byte(text), 0))
	if err != nil {
		t.Fatalf("NewPacket: %v", err)
	}
	return p
}

func testStream(t *testing.T, frames int) []m17.StreamDatagram {
	t.Helper()
	lsf, err := m17.NewLSF("@ALL", "N0CALL", m17.LSFTypeStream, m17.LSFDataTypeVoice, 0)
	if err != nil {
		t.Fatalf("NewLSF: %v", err)
	}
	lsf.CalcCRC()
	var sds []m17.StreamDatagram
	for i := range frames {
		p := make([]byte, 16)
		for j := range p {
			p[j] = byte(i*16 + j)
		}
		fn := uint16(i)
		if i == frames-1 {
			fn |= 0x8000 // end of stream; sets LastFrame
		}
		sd := m17.NewStreamDatagram(0x1234, fn, &lsf, p)
		sds = append(sds, sd)
	}
	return sds
}

func TestBasebandPacketLoopback(t *testing.T) {
	p := testPacket(t)
	bb, err := PacketBaseband(*p)
	if err != nil {
		t.Fatalf("PacketBaseband: %v", err)
	}
	// preamble + LSF + 4 packet frames + EOT, 5 samples per symbol, and the
	// filter's tail
	frames := 2 + (len(p.PayloadBytes())+24)/25 + 1
	if want := frames*m17.SymbolsPerFrame*5 + eotTail; len(bb) != want {
		t.Errorf("baseband is %d samples, want %d", len(bb), want)
	}
	for _, rate := range []int{24000, 25000, 48000} {
		t.Run(itoa(rate), func(t *testing.T) {
			in := append(silence(10, BasebandSampleRate), bb...)
			in = append(in, silence(10, BasebandSampleRate)...)
			var r rxResult
			if err := DecodeBaseband(atRate(t, in, rate), rate, r.decoder().DecodeFrame); err != nil {
				t.Fatalf("DecodeBaseband: %v", err)
			}
			if len(r.packets) != 1 {
				t.Fatalf("decoded %d packets, want 1", len(r.packets))
			}
			if want := p.PayloadBytes(); !bytes.Equal(r.packets[0], want) {
				t.Errorf("packet\n got % x\nwant % x", r.packets[0], want)
			}
		})
	}
}

func TestBasebandStreamLoopback(t *testing.T) {
	sds := testStream(t, 8)
	bb, err := StreamBaseband(sds)
	if err != nil {
		t.Fatalf("StreamBaseband: %v", err)
	}
	// preamble + LSF + 8 frames + EOT, and the filter's tail
	if want := 11*m17.SymbolsPerFrame*5 + eotTail; len(bb) != want {
		t.Errorf("baseband is %d samples, want %d", len(bb), want)
	}
	for _, rate := range []int{24000, 25000, 48000} {
		t.Run(itoa(rate), func(t *testing.T) {
			in := append(silence(10, BasebandSampleRate), bb...)
			in = append(in, silence(10, BasebandSampleRate)...)
			in = atRate(t, in, rate)

			// Feed it in uneven pieces, as float32, the way a file reader would.
			var r rxResult
			rx, err := NewBasebandReceiver(rate, r.decoder().DecodeFrame)
			if err != nil {
				t.Fatalf("NewBasebandReceiver: %v", err)
			}
			f32 := make([]float32, len(in))
			for i, v := range in {
				f32[i] = float32(v)
			}
			for len(f32) > 0 {
				n := min(len(f32), 777)
				rx.WriteFloat32(f32[:n])
				f32 = f32[n:]
			}
			rx.Close()

			if len(r.lsfs) != 1 {
				t.Errorf("decoded %d LSFs, want 1", len(r.lsfs))
			} else if src := r.lsfs[0].Src.Callsign(); src != "N0CALL" {
				t.Errorf("LSF source %q, want N0CALL", src)
			}
			if len(r.fns) != len(sds) {
				t.Fatalf("decoded %d stream frames (%v), want %d", len(r.fns), r.fns, len(sds))
			}
			for i, sd := range sds {
				// The last frame's FN carries the end-of-stream bit.
				if r.fns[i] != sd.FrameNumber {
					t.Errorf("frame %d: fn %04x, want %04x", i, r.fns[i], sd.FrameNumber)
				}
				if !bytes.Equal(r.payloads[i], sd.Payload[:]) {
					t.Errorf("frame %d: payload % x, want % x", i, r.payloads[i], sd.Payload)
				}
			}
			if r.fns[len(r.fns)-1]&0x8000 == 0 {
				t.Errorf("last frame fn %04x lacks the end-of-stream bit", r.fns[len(r.fns)-1])
			}
		})
	}
}

// The tail of a short input is still searched: frames close to the end are
// decoded even though the sync search wants about two frames of lookahead.
func TestBasebandReceiverFlushesTail(t *testing.T) {
	p := testPacket(t)
	bb, err := PacketBaseband(*p)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var types []uint16
	err = DecodeBaseband(bb, BasebandSampleRate, func(typ uint16, _ []m17.SoftBit) {
		mu.Lock()
		types = append(types, typ)
		mu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(types) == 0 || types[len(types)-1] != m17.EOTMarker {
		t.Errorf("frame types %04x: want the last to be EOT", types)
	}
}

func TestBasebandReceiverRates(t *testing.T) {
	for _, rate := range []int{24000, 25000, 48000, 12000, 96000, 125000} {
		if _, _, err := basebandResampleRatio(rate); err != nil {
			t.Errorf("rate %d: %v", rate, err)
		}
	}
	for _, rate := range []int{0, -1, 44100, 22050} {
		if _, err := NewBasebandReceiver(rate, func(uint16, []m17.SoftBit) {}); err == nil {
			t.Errorf("rate %d: no error", rate)
		}
	}
}

// A sustained run of one symbol settles at that symbol's deviation.
func TestBasebandModulatorDeviation(t *testing.T) {
	for _, s := range []m17.Symbol{+3, +1, -1, -3} {
		syms := make([]m17.Symbol, 40)
		for i := range syms {
			syms[i] = s
		}
		out := NewBasebandModulator().Modulate(syms)
		got := out[len(out)-1]
		want := float64(s) * SymbolDeviationHz
		if math.Abs(got-want) > 0.01*math.Abs(want) {
			t.Errorf("symbol %+v: steady deviation %.1f Hz, want %.0f", s, got, want)
		}
	}
}

// Report where the receiver puts a nominal-deviation signal relative to the
// ±1/±3 grid. This documents the existing calibration; it does not judge it.
func TestBasebandReceiverScale(t *testing.T) {
	p := testPacket(t)
	bb, err := PacketBaseband(*p)
	if err != nil {
		t.Fatal(err)
	}
	in := make(chan float64)
	out, err := basebandRXSymbols(in, BasebandSampleRate)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for _, v := range bb {
			in <- v
		}
		for range 200 {
			in <- 0
		}
		close(in)
	}()
	var got []float64
	for v := range out {
		got = append(got, float64(v))
	}
	// TX filter delay + RX filter delay: 40 samples. Average over the LSF
	// and packet frames, skipping the preamble and EOT.
	const delay = 40
	var sum float64
	n := 0
	for i := m17.SymbolsPerFrame; i < len(bb)/5-m17.SymbolsPerFrame; i++ {
		sum += math.Abs(got[delay+5*i])
		n++
	}
	k := sum / float64(n) / 2 // an equiprobable 4FSK constellation has mean |s| = 2
	t.Logf("nominal ±800/±2400 Hz lands at %.3f × the symbol grid", k)
	t.Logf("rxScalingCoeffHz = %.4g per Hz; %.4g would put nominal deviation on the grid", rxScalingCoeffHz, rxScalingCoeffHz/k)
	if k < 0.8 || k > 1.25 {
		t.Errorf("constellation scale %.3f is far off the grid", k)
	}
}

// StreamBaseband hands over from one stream to another the way the modems do.
func TestStreamBasebandHandover(t *testing.T) {
	a := testStream(t, 3)
	a[2].LastFrame = false
	a[2].FrameNumber &= 0x7fff
	b := testStream(t, 2)
	for i := range b {
		b[i].StreamID = 0x5678
	}
	bb, err := StreamBaseband(append(a, b...))
	if err != nil {
		t.Fatal(err)
	}
	// [pre, LSF, 3 frames] [EOT, tail, pre, LSF, 2 frames, EOT, tail]
	if want := 11*m17.SymbolsPerFrame*5 + 2*eotTail; len(bb) != want {
		t.Errorf("baseband is %d samples, want %d", len(bb), want)
	}
	var r rxResult
	if err := DecodeBaseband(bb, BasebandSampleRate, r.decoder().DecodeFrame); err != nil {
		t.Fatal(err)
	}
	if len(r.lsfs) != 2 || len(r.fns) != 5 {
		t.Errorf("decoded %d LSFs and %d frames, want 2 and 5", len(r.lsfs), len(r.fns))
	}
}

// eotTail is the filter flush after an EoT marker: 8 symbols' worth of
// samples, enough for the 41-tap filter's tail.
const eotTail = 8 * 5

// A transmission's baseband carries all 192 EoT symbols (spec §1.4.5), the
// last one through the filter's tail, and nothing after that but silence.
func TestBasebandModulatorEOTFlush(t *testing.T) {
	bb, err := PacketBaseband(*testPacket(t))
	if err != nil {
		t.Fatal(err)
	}
	for i := len(bb) - 4; i < len(bb); i++ {
		if bb[i] != 0 {
			t.Errorf("sample %d after the tail is %g, want 0", i, bb[i])
		}
	}
	if bb[len(bb)-5] == 0 {
		t.Errorf("last tap's sample is 0: the tail is cut short")
	}

	// Matched filter, then sample every symbol centre: TX and RX delay are
	// 20 samples each.
	var energy float64
	for _, h := range rrcTaps5 {
		energy += h * h
	}
	norm := math.Sqrt(5) * SymbolDeviationHz * energy
	rx := func(n int) float64 {
		var acc float64
		for k, h := range rrcTaps5 {
			if n-k >= 0 && n-k < len(bb) {
				acc += bb[n-k] * h
			}
		}
		return acc / norm
	}
	eotStart := (len(bb)-eotTail)/5 - m17.SymbolsPerFrame
	eot := m17.AppendEOT(nil)
	for i, want := range eot {
		n := 5*(eotStart+i) + 40
		if n >= len(bb) {
			t.Fatalf("EoT symbol %d is at sample %d, past the end (%d samples)", i, n, len(bb))
		}
		if got := rx(n); math.Abs(got-float64(want)) > 0.2 {
			t.Errorf("EoT symbol %d at sample %d: got %.3f, want %v", i, n, got, want)
		}
	}

	// The flush empties the filter: the next transmission starts as the
	// first did.
	mod := NewBasebandModulator()
	pre := m17.AppendPreamble(nil, m17.LSFPreamble)
	first := mod.Modulate(pre)
	mod.Modulate(eot)
	if again := mod.Modulate(pre); !slices.Equal(first, again) {
		t.Errorf("modulator not empty after the EoT")
	}
	// A batch without an EoT gets no tail.
	if got := len(first); got != 5*len(pre) {
		t.Errorf("preamble gave %d samples, want %d", got, 5*len(pre))
	}
}

// A carrier frequency offset is a constant after the discriminator. The
// receiver decodes stream and packet transmissions complete and correct
// across ±3000 Hz, at 24 and 48 kSa/s, with some noise added.
func TestBasebandCarrierOffset(t *testing.T) {
	sds := testStream(t, 4)
	voice, err := StreamBaseband(sds)
	if err != nil {
		t.Fatal(err)
	}
	p := testPacket(t)
	packet, err := PacketBaseband(*p)
	if err != nil {
		t.Fatal(err)
	}
	pad := func(bb []float64) []float64 {
		in := append(silence(10, BasebandSampleRate), bb...)
		return append(in, silence(10, BasebandSampleRate)...)
	}
	voice, packet = pad(voice), pad(packet)
	rng := rand.New(rand.NewSource(1))
	for _, rate := range []int{24000, 48000} {
		v, pk := atRate(t, voice, rate), atRate(t, packet, rate)
		for hz := -3000.0; hz <= 3000; hz += 500 {
			t.Run(fmt.Sprintf("%d/%+.0fHz", rate, hz), func(t *testing.T) {
				shift := func(bb []float64) []float64 {
					out := make([]float64, len(bb))
					for i, x := range bb {
						out[i] = x + hz + 200*rng.NormFloat64()
					}
					return out
				}
				var r rxResult
				if err := DecodeBaseband(shift(v), rate, r.decoder().DecodeFrame); err != nil {
					t.Fatal(err)
				}
				if len(r.lsfs) != 1 || len(r.fns) != len(sds) || r.eots != 1 {
					t.Fatalf("voice: %d LSFs, frames %v, %d EOTs; want 1, %d, 1", len(r.lsfs), r.fns, r.eots, len(sds))
				}
				for i, sd := range sds {
					if r.fns[i] != sd.FrameNumber || !bytes.Equal(r.payloads[i], sd.Payload[:]) {
						t.Errorf("voice frame %d: fn %04x payload % x, want %04x % x", i, r.fns[i], r.payloads[i], sd.FrameNumber, sd.Payload)
					}
				}
				r = rxResult{}
				if err := DecodeBaseband(shift(pk), rate, r.decoder().DecodeFrame); err != nil {
					t.Fatal(err)
				}
				if len(r.packets) != 1 || !bytes.Equal(r.packets[0], p.PayloadBytes()) {
					t.Errorf("packet: decoded %d packets, want 1 matching", len(r.packets))
				}
			})
		}
	}
}

// Removing the carrier offset leaves sync detection less to go on, the EOT
// marker most of all. Neither noise nor 4FSK data with no sync in it, at any
// offset, gives a false EOT.
func TestBasebandNoFalseSync(t *testing.T) {
	if testing.Short() {
		t.Skip("decodes 4 minutes of baseband")
	}
	rng := rand.New(rand.NewSource(1))
	const seconds = 60
	noise := make([]float64, BasebandSampleRate*seconds)
	for i := range noise {
		noise[i] = 1500 * rng.NormFloat64()
	}
	levels := []m17.Symbol{-3, -1, 1, 3}
	syms := make([]m17.Symbol, 4800*seconds)
	for i := range syms {
		syms[i] = levels[rng.Intn(len(levels))]
	}
	data := NewBasebandModulator().Modulate(syms)
	plus := func(bb []float64, hz float64) []float64 {
		out := make([]float64, len(bb))
		for i, x := range bb {
			out[i] = x + hz
		}
		return out
	}
	for _, sig := range []struct {
		name string
		bb   []float64
	}{
		{"noise", noise},
		{"4FSK", data},
		{"4FSK+1500Hz", plus(data, 1500)},
		{"4FSK-2500Hz", plus(data, -2500)},
	} {
		counts := map[uint16]int{}
		err := DecodeBaseband(sig.bb, BasebandSampleRate, func(typ uint16, _ []m17.SoftBit) { counts[typ]++ })
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s, %d s: LSF %d, stream %d, packet %d, EOT %d sync candidates", sig.name, seconds,
			counts[m17.LSFSync], counts[m17.StreamSync], counts[m17.PacketSync], counts[m17.EOTMarker])
		if counts[m17.EOTMarker] > 0 {
			t.Errorf("%s: %d false EOTs", sig.name, counts[m17.EOTMarker])
		}
	}
}

func itoa(n int) string {
	b := []byte{}
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
