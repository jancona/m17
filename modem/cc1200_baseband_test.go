package modem

import (
	"math"
	"math/rand"
	"testing"

	"github.com/jancona/m17"
)

// The CC1200 now transmits through BasebandModulator. Its bytes must match
// those of SymbolToSample, which it used before.
func TestCC1200TXBytesUnchanged(t *testing.T) {
	old := NewSymbolToSample(rrcTaps5, TXSymbolScalingCoeff*transmitGain, false, 5)
	mod := NewBasebandModulator()
	rng := rand.New(rand.NewSource(1))
	vals := []m17.Symbol{-3, -1, 1, 3}
	diffs, total := 0, 0
	for range 50 {
		syms := make([]m17.Symbol, m17.SymbolsPerFrame)
		for i := range syms {
			syms[i] = vals[rng.Intn(4)]
		}
		want := old.Transform(syms)
		bb := mod.Modulate(syms)
		for i, hz := range bb {
			got := byte(int8(hz * cc1200TXUnitsPerHz))
			total++
			if got != want[i] {
				d := int(int8(got)) - int(int8(want[i]))
				if d < -1 || d > 1 {
					t.Fatalf("sample %d: %d, was %d", i, int8(got), int8(want[i]))
				}
				diffs++
			}
		}
	}
	// SymbolToSample works in float32, BasebandModulator in float64, so a
	// value right at an integer boundary can truncate either way.
	t.Logf("%d of %d bytes differ by one count", diffs, total)
	if diffs > total/1000 {
		t.Errorf("%d of %d bytes differ", diffs, total)
	}
}

// The CC1200 now receives through basebandRXSymbols, after scaling its IIR
// output to Hz. Its symbols must match those of the old chain, which applied
// RXSymbolScalingCoeff in the matched filter.
func TestCC1200RXSymbolsUnchanged(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	samples := make([]int8, 5000)
	for i := range samples {
		samples[i] = int8(rng.Intn(256) - 128)
	}
	run := func(build func(chan float64) chan float32) []float32 {
		in := make(chan int8)
		conv := NewConverter[int8, float64](in)
		iir, err := NewIIRFilter(conv.Source(), iirBParam, iirAParam)
		if err != nil {
			t.Fatal(err)
		}
		out := build(iir.Source())
		go func() {
			for _, s := range samples {
				in <- s
			}
			close(in)
		}()
		var got []float32
		for v := range out {
			got = append(got, v)
		}
		return got
	}
	old := run(func(c chan float64) chan float32 {
		s2s := NewSampleToSymbol(c, rrcTaps5, RXSymbolScalingCoeff)
		return s2s.Source()
	})
	cur := run(func(c chan float64) chan float32 {
		hz := NewScaler(c, cc1200RXHzPerUnit)
		out, err := basebandRXSymbols(hz.Source(), BasebandSampleRate)
		if err != nil {
			t.Fatal(err)
		}
		return out
	})
	if len(old) != len(cur) {
		t.Fatalf("%d symbols, was %d", len(cur), len(old))
	}
	for i := range old {
		if d := math.Abs(float64(cur[i] - old[i])); d > 1e-4 {
			t.Fatalf("sample %d: %v, was %v", i, cur[i], old[i])
		}
	}
}
