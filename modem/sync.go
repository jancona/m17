package modem

import (
	"math"

	"github.com/jancona/m17"
)

// Sync detection with carrier frequency offset.
//
// A carrier frequency error arrives after the FM discriminator as a constant
// added to every symbol. Left in, it adds to the distance between a received
// sync word and its pattern, and moves every payload symbol toward a
// decision boundary of the slicer: in the baseband receiver, ±750 Hz is
// enough for a quarter of the payload symbols to be sliced wrong, and at
// ±1000 Hz no sync word is found at all.
//
// syncDistance fits that constant for each sync pattern by least squares
// over the pattern's known symbols and measures the distance with it
// removed. The caller subtracts the constant of the sync it accepts from the
// payload before slicing, so each frame is corrected by the offset measured
// on its own sync word.

// maxSyncOffset bounds the offset, in symbol units at the matched-filter
// output, that syncDistance removes. In the baseband receiver 1 Hz is about
// 0.0014 units (the RRC matched filter's gain for a constant), so 4.2 units
// is about 3000 Hz. Larger offsets are removed only in part; the receiver
// tolerates the rest up to about another 600 Hz.
const maxSyncOffset = 4.2

// Sync distance thresholds, below which a sync of each kind is taken.
//
// The EOT marker's threshold is tighter than the others. Its pattern is
// nearly constant (+3 seven times, then −3), so once the constant offset is
// fitted out, little of it is left to tell it from data: at 4.5, 300 s of
// random 4FSK gave 28 false EOTs, at 3.5 none. A true EOT still clears 3.5
// at noise levels well past those at which frames stop decoding, as an EOT
// frame repeats the marker 24 times.
const (
	lsfSyncThreshold    = 4.5
	streamSyncThreshold = 5.0
	packetSyncThreshold = 5.0
	eotSyncThreshold    = 3.5
)

// syncThreshold returns the sync distance threshold for a sync type.
func syncThreshold(typ uint16) float32 {
	switch typ {
	case m17.LSFSync:
		return lsfSyncThreshold
	case m17.EOTMarker:
		return eotSyncThreshold
	case m17.PacketSync:
		return packetSyncThreshold
	default:
		return streamSyncThreshold
	}
}

// syncAcc accumulates Σd and Σd², d = received − expected, for one pattern.
type syncAcc struct{ s, ss, n float64 }

func (a *syncAcc) add(v, t float64) {
	d := v - t
	a.s += d
	a.ss += d * d
	a.n++
}

func (a syncAcc) plus(b syncAcc) syncAcc { return syncAcc{a.s + b.s, a.ss + b.ss, a.n + b.n} }

// fit returns the distance with the best constant removed, and that
// constant, clamped to ±maxSyncOffset.
func (a syncAcc) fit() (dist, dc float64) {
	dc = max(-maxSyncOffset, min(maxSyncOffset, a.s/a.n))
	// Σ(d−dc)² = Σd² − 2·dc·Σd + n·dc²
	r := a.ss - 2*dc*a.s + a.n*dc*dc
	return math.Sqrt(max(r, 0)), dc
}

// syncDistance compares the symbols at offset, and one frame later, with the
// sync patterns, as m17.SyncDistance does, but with the constant offset
// fitted out. It returns the smallest distance, its sync type, and the
// offset fitted for it, in symbol units. sps is samples per symbol; symbols
// must hold a frame and 16 symbols past offset.
//
// The candidates are those of m17.SyncDistance: preamble and LSF sync, EOT
// marker twice, and a stream or packet sync followed one frame later by
// another or by an EOT.
func syncDistance(symbols []m17.Symbol, offset int, sps int) (float32, uint16, float64) {
	var lsf, eot, stra, pkta, strb, pktb, eote syncAcc
	frameStride := m17.SymbolsPerFrame * sps
	for k := range 16 {
		v := float64(symbols[offset+k*sps])
		lsf.add(v, m17.ExtLSFSyncSymbols[k])
		eot.add(v, m17.EOTMarkerSymbols[k%8])
		if k > 7 {
			stra.add(v, m17.StreamSyncSymbols[k-8])
			pkta.add(v, m17.PacketSyncSymbols[k-8])
			w := float64(symbols[frameStride+offset+k*sps])
			strb.add(w, m17.StreamSyncSymbols[k-8])
			eote.add(w, m17.EOTMarkerSymbols[k-8])
			pktb.add(w, m17.PacketSyncSymbols[k-8])
		}
	}
	// In m17.SyncDistance's order of preference on ties.
	cands := [...]struct {
		acc syncAcc
		typ uint16
	}{
		{lsf, m17.LSFSync},
		{pkta.plus(pktb), m17.PacketSync},
		{pkta.plus(eote), m17.PacketSync},
		{eot, m17.EOTMarker},
		{stra.plus(eote), m17.StreamSync},
		{stra.plus(strb), m17.StreamSync},
	}
	best, bestDC, bestTyp := math.Inf(1), 0.0, uint16(0)
	for _, c := range cands {
		if d, dc := c.acc.fit(); d < best {
			best, bestDC, bestTyp = d, dc, c.typ
		}
	}
	return float32(best), bestTyp, bestDC
}
