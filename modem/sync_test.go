package modem

import (
	"math"
	"math/rand"
	"testing"

	"github.com/jancona/m17"
)

// maybeSync must let through every position where syncDistance finds a sync,
// and few others, or it saves nothing.
func TestMaybeSync(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	const frame = m17.SymbolsPerFrame
	patterns := map[string][3][]float64{ // symbols 0-7, 8-15, and 8-15 a frame later
		"LSF":            {m17.ExtLSFSyncSymbols[:8], m17.LSFSyncSymbols, nil},
		"stream":         {nil, m17.StreamSyncSymbols, m17.StreamSyncSymbols},
		"stream, EOT":    {nil, m17.StreamSyncSymbols, m17.EOTMarkerSymbols},
		"packet":         {nil, m17.PacketSyncSymbols, m17.PacketSyncSymbols},
		"packet, EOT":    {nil, m17.PacketSyncSymbols, m17.EOTMarkerSymbols},
		"EOT":            {m17.EOTMarkerSymbols, m17.EOTMarkerSymbols, nil},
		"random symbols": {},
	}
	for name, pattern := range patterns {
		t.Run(name, func(t *testing.T) {
			var syncs, passed int
			const tries = 100000
			for range tries {
				symbols := make([]m17.Symbol, frame+16)
				// Noise up to well past where syncs are lost, and offsets past
				// what syncDistance takes out
				noise, offset := 2*r.Float64(), (2*r.Float64()-1)*1.5*maxSyncOffset
				for i := range symbols {
					symbols[i] = m17.Symbol(float64(2*r.Intn(4)-3) + offset + noise*r.NormFloat64())
				}
				for i, at := range []int{0, 8, frame + 8} {
					for k, v := range pattern[i] {
						symbols[at+k] = m17.Symbol(v + offset + noise*r.NormFloat64())
					}
				}
				dist, typ, _ := syncDistance(symbols, 0, 1)
				sync, maybe := dist < syncThreshold(typ), maybeSync(symbols, 1)
				if sync && !maybe {
					t.Fatalf("skipped a sync of type %04x at distance %.2f", typ, dist)
				}
				if sync {
					syncs++
				}
				if maybe {
					passed++
				}
			}
			t.Logf("%d syncs, %d passed of %d", syncs, passed, tries)
			if len(pattern[1]) > 0 && syncs < tries/10 {
				t.Errorf("only %d syncs in %d tries: not much of a test", syncs, tries)
			}
			if len(pattern[1]) == 0 && passed > tries/10 {
				t.Errorf("%d of %d random positions passed, want under a tenth", passed, tries)
			}
		})
	}
}

// At the edge of a threshold, where rounding could matter, maybeSync must
// still agree.
func TestMaybeSyncAtThreshold(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for range 100000 {
		// All of the distance is in symbols 8 to 15, with a mean of zero, so
		// that maybeSync's distance is as close to syncDistance's as it gets.
		var e [8]float64
		var mean, ss float64
		for i := range e {
			e[i] = r.NormFloat64()
			mean += e[i] / 8
		}
		for i := range e {
			e[i] -= mean
			ss += e[i] * e[i]
		}
		scale := lsfSyncThreshold * (1 - 1e-6*r.Float64()) / math.Sqrt(ss)
		offset := (2*r.Float64() - 1) * maxSyncOffset
		symbols := make([]m17.Symbol, m17.SymbolsPerFrame+16)
		for i, v := range m17.ExtLSFSyncSymbols {
			if i >= 8 {
				v += e[i-8] * scale
			}
			symbols[i] = m17.Symbol(v + offset)
		}
		dist, typ, _ := syncDistance(symbols, 0, 1)
		if dist < syncThreshold(typ) && !maybeSync(symbols, 1) {
			t.Fatalf("skipped a sync of type %04x at distance %f", typ, dist)
		}
	}
}
