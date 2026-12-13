package modem

import (
	"math"
	"math/cmplx"
	"math/rand"
	"slices"
	"testing"

	"github.com/jancona/m17"
)

// A transmission must have enough samples in its first write that the next ones
// can be made while they play, and they must all fit in the playback buffer.
// Writing them together must not change the samples.
func TestSX1255TransmitStart(t *testing.T) {
	stream := testStream(t, 1)
	first := stream[0]
	first.LastFrame = false
	streamStart, err := streamFrameBursts(first, true, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	packet, err := packetBursts(*testPacket(t))
	if err != nil {
		t.Fatal(err)
	}
	for name, bursts := range map[string][][]m17.Symbol{"stream": streamStart, "packet": packet} {
		t.Run(name, func(t *testing.T) {
			modulated := func(start bool) (writes []int, all []complex128) {
				m := &SX1255{
					txMod:       NewBasebandModulator(),
					txResampler: NewRationalResampler(125, 24),
					txFMMod:     NewBatchFMModulator(sampleRateSX1255),
				}
				err := m.modulateBursts(bursts, start, func(iq []complex128) error {
					writes = append(writes, len(iq))
					all = append(all, iq...)
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				return writes, all
			}
			writes, got := modulated(true)
			const want = sampleRateSX1255 * 110 / 1000
			if writes[0] < want || writes[0] > captureBufferSizeSX1255 {
				t.Errorf("first write is %d samples, want %d to %d", writes[0], want, captureBufferSizeSX1255)
			}
			single, plain := modulated(false)
			if len(single) != len(bursts) {
				t.Errorf("%d writes for %d bursts under way, want one each", len(single), len(bursts))
			}
			if !slices.Equal(got, plain) {
				t.Error("samples differ from those written a burst at a time")
			}
		})
	}
}

func TestUnitIQ(t *testing.T) {
	var worst float64
	for phase := -2 * math.Pi; phase <= 2*math.Pi; phase += 1e-5 {
		worst = max(worst, cmplx.Abs(unitIQ(phase)-cmplx.Rect(1, phase)))
	}
	if worst > 1e-9 {
		t.Errorf("error is up to %g, want at most 1e-9", worst)
	}
}

// The transmit chain must give the signal its definition does: symbols with
// zeros between them through the RRC filter, then those samples with zeros
// between them through the resampler's filter, then the sum of that as a phase.
func TestSX1255ModulateMatchesDefinition(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	bursts := make([][]m17.Symbol, 4)
	var all []m17.Symbol
	for i := range bursts {
		bursts[i] = make([]m17.Symbol, m17.SymbolsPerFrame)
		for j := range bursts[i] {
			bursts[i][j] = m17.Symbol(2*r.Intn(4) - 3)
		}
		all = append(all, bursts[i]...)
	}

	// filterUpsampled returns sample n of x, with up-1 zeros after each sample,
	// filtered by taps.
	filterUpsampled := func(x, taps []float64, up, n int) (sum float64) {
		for k := n % up; k < len(taps) && k <= n; k += up {
			sum += taps[k] * x[(n-k)/up]
		}
		return sum
	}
	symbols := make([]float64, len(all))
	for i, s := range all {
		symbols[i] = float64(s)
	}
	baseband := make([]float64, 5*len(symbols))
	for n := range baseband {
		baseband[n] = filterUpsampled(symbols, rrcTaps5, 5, n) * math.Sqrt(5) * SymbolDeviationHz
	}
	taps := designLowpassFIR(125*24, 1.0/125, 125)
	want := make([]complex128, len(baseband)*125/24)
	var phase float64
	for n := range want {
		phase += filterUpsampled(baseband, taps, 125, 24*n) * 2 * math.Pi / sampleRateSX1255
		want[n] = cmplx.Rect(1, phase)
	}

	m := &SX1255{
		txMod:       NewBasebandModulator(),
		txResampler: NewRationalResampler(125, 24),
		txFMMod:     NewBatchFMModulator(sampleRateSX1255),
	}
	// Twice, because starting another transmission must leave nothing behind.
	for transmission := range 2 {
		m.txMod.Reset()
		m.txResampler.Reset()
		m.txFMMod.Reset()
		var got []complex128
		for _, b := range bursts {
			got = append(got, m.modulate(b)...)
		}
		if len(got) != len(want) {
			t.Fatalf("transmission %d: %d samples, want %d", transmission, len(got), len(want))
		}
		var worst float64
		for n := range got {
			worst = max(worst, cmplx.Abs(got[n]-want[n]))
		}
		if worst > 2e-9 {
			t.Errorf("transmission %d: samples are up to %g off", transmission, worst)
		}
	}
}
