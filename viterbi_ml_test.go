package m17

import (
	"bytes"
	"encoding/hex"
	"math/rand/v2"
	"slices"
	"testing"
)

// unpunctureHard expands punctured hard bits into the mother code's bit
// stream, with -1 at erased (punctured) positions.
func unpunctureHard(rx []Bit, pp PuncturePattern) []int8 {
	var out []int8
	p := 0
	for i := 0; i < len(rx); {
		if pp[p] {
			if rx[i] {
				out = append(out, 1)
			} else {
				out = append(out, 0)
			}
			i++
		} else {
			out = append(out, -1)
		}
		p = (p + 1) % len(pp)
	}
	if len(out)%2 == 1 {
		out = append(out, -1)
	}
	return out
}

// encOut gives the two encoder outputs for input b from state s, where s holds
// the previous four inputs, the newest in bit 0 and the oldest in bit 3.
func encOut(s, b int) (int8, int8) {
	g1 := b ^ (s>>2)&1 ^ (s>>3)&1
	g2 := b ^ s&1 ^ (s>>1)&1 ^ (s>>3)&1
	return int8(g1), int8(g2)
}

func hamm(a, b int8) int {
	if a < 0 || a == b {
		return 0
	}
	return 1
}

// pathDistance is the Hamming distance between the received stream and the
// encoding of inputs from initial state s0 (erased positions are free).
func pathDistance(rx []int8, inputs []int, s0 int) int {
	s, d := s0, 0
	for k, b := range inputs {
		g1, g2 := encOut(s, b)
		d += hamm(rx[2*k], g1) + hamm(rx[2*k+1], g2)
		s = (s<<1 | b) & 15
	}
	return d
}

// refViterbi is a textbook hard-decision maximum-likelihood decoder: encoder
// starting in state 0 (or any state if anyStart), ending in state 0 after the
// four flush bits. It returns the nData data bits and the path's distance.
func refViterbi(rx []int8, nData int, anyStart bool) ([]int, int) {
	bits, d, _ := refViterbiCount(rx, nData, anyStart)
	return bits, d
}

// refViterbiCount is refViterbi that also counts the paths that reach the
// minimum distance, up to 2: more than one means a genuine tie.
func refViterbiCount(rx []int8, nData int, anyStart bool) ([]int, int, int) {
	const inf = 1 << 30
	steps := len(rx) / 2
	metric := make([]int, 16)
	for s := 1; s < 16; s++ {
		if !anyStart {
			metric[s] = inf
		}
	}
	count := make([]int, 16)
	for s := range count {
		count[s] = 1
	}
	prev := make([][16]int8, steps)
	for k := range steps {
		next := make([]int, 16)
		nextCount := make([]int, 16)
		for s := range next {
			next[s] = inf
		}
		for s := range 16 {
			if metric[s] >= inf {
				continue
			}
			for b := range 2 {
				g1, g2 := encOut(s, b)
				m := metric[s] + hamm(rx[2*k], g1) + hamm(rx[2*k+1], g2)
				ns := (s<<1 | b) & 15
				if m < next[ns] {
					next[ns] = m
					nextCount[ns] = count[s]
					prev[k][ns] = int8(s)
				} else if m == next[ns] {
					nextCount[ns] = min(nextCount[ns]+count[s], 2)
				}
			}
		}
		metric, count = next, nextCount
	}
	inputs := make([]int, steps)
	s := 0
	for k := steps - 1; k >= 0; k-- {
		inputs[k] = s & 1
		s = int(prev[k][s])
	}
	return inputs[:nData], metric[0], count[0]
}

func hexToBits(t *testing.T, h string, n int) []Bit {
	t.Helper()
	b, err := hex.DecodeString(h)
	if err != nil {
		t.Fatal(err)
	}
	bits := make([]Bit, n)
	for i := range n {
		bits[i] = (b[i/8]>>(7-i%8))&1 != 0
	}
	return bits
}

func bitsToBytes(bits []int) []byte {
	out := make([]byte, (len(bits)+7)/8)
	for i, b := range bits {
		if b != 0 {
			out[i/8] |= 1 << (7 - i%8)
		}
	}
	return out
}

func bytesToBits(b []byte, n int) []int {
	out := make([]int, n)
	for i := range n {
		out[i] = int(b[i/8]>>(7-i%8)) & 1
	}
	return out
}

func hardToSoft(bits []Bit) []SoftBit {
	soft := make([]SoftBit, len(bits))
	for i, b := range bits {
		if b {
			soft[i] = SoftTrue
		}
	}
	return soft
}

const (
	lsfIsolated16Input = "07b1c4def742d6632faae4ee375d22445e8cbb632721bc4ceec51d201598883662b18581e3734ee680146d766f5b"
	lsfIsolated16Want  = "136829d3fa944277562dd66f604e6710f408d29be08ab5ac77c19af55833"
)

// TestViterbiLSFIsolated16 is conformance vector viterbi/lsf-isolated-16: an
// LSF with one error in each 23-bit slot. Starting from any state there is a
// path as close to the input as the transmitted one (start state 0011, which
// changes data bit 1), but it is 19 bits away once the encoder's known start
// state 0 is imposed, so the transmitted path is the unique ML decode.
func TestViterbiLSFIsolated16(t *testing.T) {
	rxBits := hexToBits(t, lsfIsolated16Input, 368)
	want, _ := hex.DecodeString(lsfIsolated16Want)

	rx := unpunctureHard(rxBits, LSFPuncturePattern)
	if _, d, n := refViterbiCount(rx, 240, false); d != 16 || n != 1 {
		t.Fatalf("reference: distance %d with %d ML paths, want 16 and a unique path", d, n)
	}

	vd := ViterbiDecoder{}
	out, cost := vd.DecodePunctured(hardToSoft(rxBits), LSFPuncturePattern)
	got := out[1 : 1+LSFLen]
	if !bytes.Equal(got, want) {
		t.Errorf("decoded %x\nwant    %x", got, want)
	}
	if cost != 16 {
		t.Errorf("path cost %d, want 16", cost)
	}
	if e := channelBitErrors(got, LSFPuncturePattern, LSFFinalBit, hardToSoft(rxBits)); e != 16 {
		t.Errorf("channel bit errors %d, want 16", e)
	}
}

type frameKind struct {
	name     string
	nBits    int
	pp       PuncturePattern
	finalBit byte
}

var frameKinds = []frameKind{
	{"LSF/P1", 240, LSFPuncturePattern, LSFFinalBit},
	{"Stream/P2", 144, StreamPuncturePattern, 7},
	{"Packet/P3", 206, PacketPuncturePattern, PacketModeFinalBit},
}

// TestViterbiMatchesReference encodes random frames, flips one random bit in
// each 23-bit slot of the punctured stream, and compares the library with the
// reference decoder. The library's path must always be maximum likelihood
// (as close to the input as the reference's, starting from state 0), and
// must be the reference's path whenever that path is the only ML one.
//
// Under P1 the two decoders can still differ on genuine ties: where P1
// punctures G1, the code has error events of weight 4, so two errors inside
// one leave two codewords equally far from the input. P2 and P3 have no
// events lighter than weight 5.
func TestViterbiMatchesReference(t *testing.T) {
	trials := 10000
	if testing.Short() {
		trials = 1000
	}
	for i, fk := range frameKinds {
		rng := rand.New(rand.NewPCG(uint64(17+i), 1))
		nBytes := (fk.nBits + 7) / 8
		var differ, ties, tieDiffer, wrong int
		for range trials {
			data := make([]byte, nBytes)
			for i := range data {
				data[i] = byte(rng.IntN(256))
			}
			if fk.nBits%8 != 0 {
				data[nBytes-1] &^= 0xFF >> (fk.finalBit + 1)
			}
			sent, err := ConvolutionalEncode(data, fk.pp, fk.finalBit)
			if err != nil {
				t.Fatal(err)
			}
			rxBits := append([]Bit(nil), sent...)
			for slot := 0; slot+23 <= len(rxBits); slot += 23 {
				i := slot + rng.IntN(23)
				rxBits[i] = !rxBits[i]
			}
			rx := unpunctureHard(rxBits, fk.pp)
			ref, refD, nML := refViterbiCount(rx, fk.nBits, false)

			vd := ViterbiDecoder{}
			out, _ := vd.DecodePunctured(hardToSoft(rxBits), fk.pp)
			got := bytesToBits(out[1:], fk.nBits)
			libD := pathDistance(rx, append(slices.Clone(got), 0, 0, 0, 0), 0)
			if libD != refD {
				t.Errorf("%s: library path distance %d, ML distance %d (input %v)", fk.name, libD, refD, rxBits)
			}
			same := slices.Equal(got, ref)
			if nML > 1 {
				ties++
			}
			if !same {
				differ++
				if nML > 1 {
					tieDiffer++
				} else {
					t.Errorf("%s: library differs from the unique ML path", fk.name)
				}
			}
			if !slices.Equal(got, bytesToBits(data, fk.nBits)) {
				wrong++
			}
		}
		t.Logf("%s: %d/%d trials tied; library differs from reference in %d (%d of them ties); library wrong in %d",
			fk.name, ties, trials, differ, tieDiffer, wrong)
	}
}
