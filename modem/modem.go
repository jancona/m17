package modem

import (
	"fmt"

	"github.com/jancona/m17"
)

const (
	samplesPerSecond = 24000
)

type Modem interface {
	StartDecoding(sink func(typ uint16, softBits []m17.SoftBit))
	Start() error
	Reset() error
	Close() error
	TransmitPacket(m17.Packet) error
	TransmitVoiceStream(m17.StreamDatagram) error
	// Ident describes the modem hardware and firmware, in whatever form the
	// modem reports it. It is empty if the modem didn't say.
	Ident() string
}

// symbolSearch searches RRC-filtered symbols for sync bursts, extracts the
// payloads, and delivers their soft bits to frameSink. Used by both CC1200 and
// SX1255 modems.
type symbolSearch struct {
	frameSink FrameSink
	sps       int          // samples per symbol
	window    int          // samples needed to search at one position
	symbols   []m17.Symbol // samples not yet searched
}

func newSymbolSearch(frameSink FrameSink, sps int) *symbolSearch {
	return &symbolSearch{
		frameSink: frameSink,
		sps:       sps,
		// 8 preamble symbols, 8 for the syncword, and m17.SymbolsPerFrame for the payload,
		// times two for lookahead, floor(sps/2) extra for timing error correction, plus padding.
		window: 8*sps + 2*(8*sps+m17.SymbolsPerFrame*sps) + sps/2 + 256,
	}
}

// Process searches as far as symbols allow, keeping the rest for the next call.
func (s *symbolSearch) Process(symbols []float32) {
	for _, v := range symbols {
		s.symbols = append(s.symbols, m17.Symbol(v))
	}
	rest := s.symbols
	for len(rest) >= s.window {
		rest = s.step(rest)
	}
	// Move what's left to the front, so the buffer doesn't creep along.
	s.symbols = s.symbols[:copy(s.symbols, rest)]
}

// Flush searches the symbols that are left at the end of the input, with
// silence after them for the lookahead the search needs.
func (s *symbolSearch) Flush() {
	rest := append(s.symbols, make([]m17.Symbol, s.window)...)
	for len(rest) > s.window {
		rest = s.step(rest)
	}
	s.symbols = s.symbols[:0]
}

// step looks for a sync burst at the front of symbols, which must hold at
// least s.window, and returns what is left to search.
func (s *symbolSearch) step(symbols []m17.Symbol) []m17.Symbol {
	if !maybeSync(symbols, s.sps) {
		return symbols[1:]
	}
	// Euclidean distance to each pattern, with the carrier offset fitted out
	// (dc, in symbol units)
	dist, typ, dc := syncDistance(symbols, 0, s.sps)
	if dist >= syncThreshold(typ) {
		// No sync found, advance one sample
		return symbols[1:]
	}
	switch typ {
	case m17.LSFSync, m17.PacketSync, m17.StreamSync:
		rest, pld, _ := extractPayload(dist, dc, typ, symbols, s.sps)
		s.frameSink(typ, pld)
		return rest
	case m17.EOTMarker:
		s.frameSink(typ, nil)
		return symbols[16*s.sps:]
	default:
		return symbols[1:]
	}
}

// nextSyncMargin is how many symbols before a frame's sync is due the search
// for it starts. Between two frames a transmitter's symbol clock drifts by far
// less than one symbol.
const nextSyncMargin = 2

// extractPayload takes the frame whose sync was found at the front of
// symbols, at distance dist with offset dc fitted. It refines the timing over
// the next sps/2 samples, removes the offset fitted there from the payload,
// and returns the symbols from just before the next sync is due, the
// payload's soft bits and the final sync distance.
func extractPayload(dist float32, dc float64, typ uint16, symbols []m17.Symbol, sps int) ([]m17.Symbol, []m17.SoftBit, float32) {
	offset := 0
	for i := range sps / 2 {
		d, t, c := syncDistance(symbols, i+1, sps)
		if t == typ && d < dist {
			dist = d
			dc = c
			offset = i + 1
		}
	}
	// skip offset
	symbols = symbols[offset:]
	// skip past sync
	symbols = symbols[16*sps:]
	pld := make([]m17.Symbol, m17.SymbolsPerPayload)
	for i := range pld {
		pld[i] = symbols[i*sps] - m17.Symbol(dc)
	}
	softBits := m17.CalcSoftbits(pld)
	// Skip to just before the next frame's sync. The search looks at a sync
	// word with the 8 symbols before it, so those are the last of this payload.
	// Starting any earlier lets the end of the payload pass for a sync, and the
	// next frame is lost.
	symbols = symbols[(m17.SymbolsPerPayload-8-nextSyncMargin)*sps:]
	return symbols, softBits, dist
}

func generateLSFBits(l m17.LSF) ([]m17.Bit, error) {
	bits := unpackBits(m17.LSFSyncBytes)

	b, err := m17.ConvolutionalEncode(l.ToBytes(), m17.LSFPuncturePattern, m17.LSFFinalBit)
	if err != nil {
		return nil, fmt.Errorf("unable to encode LSF: %w", err)
	}
	encodedBits := m17.NewPayloadBits(b)
	// encodedBits[0:len(b)] = b[:]
	rfBits := m17.InterleaveBits(encodedBits)
	rfBits = m17.RandomizeBits(rfBits)
	// Append m17.LSF to the output
	bits = append(bits, rfBits[:]...)
	return bits, nil
}

func generateLSFSymbols(l *m17.LSF) ([]m17.Symbol, error) {
	// log.Printf("[DEBUG] generateLSFSymbols(%v)", *l)
	// bits, err := generateLSFBits(l)
	// if err != nil {
	// 	return nil, fmt.Errorf("unable to encode LSF: %w", err)
	// }
	// return m17.AppendBits(nil, m17.NewPayloadBits(bits)), nil
	syms := m17.AppendSyncwordSymbols(nil, m17.LSFSync)
	b, err := m17.ConvolutionalEncode(l.ToBytes(), m17.LSFPuncturePattern, m17.LSFFinalBit)
	if err != nil {
		return nil, fmt.Errorf("unable to encode LSF: %w", err)
	}
	encodedBits := m17.NewPayloadBits(b)
	// encodedBits[0:len(b)] = b[:]
	rfBits := m17.InterleaveBits(encodedBits)
	rfBits = m17.RandomizeBits(rfBits)
	// Append m17.LSF to the output
	syms = m17.AppendBits(syms, rfBits)
	return syms, err
}

// lichCounter is the LICH_CNT of a stream being transmitted. Spec 2.8.1:
// "LICH_CNT starts at 0, increments to 5, then wraps back to 0". It counts
// the stream's frames from its first, apart from FN: FN can start anywhere
// (a stream joined late) and wraps at 0x7FFF, which is not a multiple of 6.
type lichCounter int

// next returns the LICH_CNT for the next frame and advances the counter.
func (c *lichCounter) next() int {
	n := int(*c)
	*c = (*c + 1) % 6
	return n
}

// generateStreamBits returns the bits of a stream frame whose LICH carries
// chunk lichCnt of the LSF.
func generateStreamBits(sd m17.StreamDatagram, lichCnt int) ([]m17.Bit, error) {
	bits := unpackBits(m17.StreamSyncBytes)
	lich := extractLICH(lichCnt, sd.LSF)
	encodedLICH := m17.EncodeLICH(lich)
	lichBits := unpackBits(encodedLICH)
	b, err := m17.ConvolutionalEncodeStream(lichBits, sd)
	if err != nil {
		return nil, fmt.Errorf("encode stream: %w", err)
	}
	encodedBits := m17.NewPayloadBits(b)
	rfBits := m17.InterleaveBits(encodedBits)
	rfBits = m17.RandomizeBits(rfBits)
	bits = append(bits, rfBits[:]...)
	return bits, nil
}

// generateStreamSymbols returns the symbols of a stream frame whose LICH
// carries chunk lichCnt of the LSF.
func generateStreamSymbols(sd m17.StreamDatagram, lichCnt int) ([]m17.Symbol, error) {
	syms := m17.AppendSyncwordSymbols(nil, m17.StreamSync)
	lich := extractLICH(lichCnt, sd.LSF)
	encodedLICH := m17.EncodeLICH(lich)
	lichBits := unpackBits(encodedLICH)
	b, err := m17.ConvolutionalEncodeStream(lichBits, sd)
	if err != nil {
		return syms, fmt.Errorf("encode stream: %w", err)
	}
	encodedBits := m17.NewPayloadBits(b)
	rfBits := m17.InterleaveBits(encodedBits)
	rfBits = m17.RandomizeBits(rfBits)
	syms = m17.AppendBits(syms, rfBits)
	// log.Printf("[DEBUG] len(syms): %d, syms: [% v]", len(syms), syms)
	return syms, nil
}

func extractLICH(lichCnt int, lsf *m17.LSF) []byte {
	lich := lsf.ToBytes()[lichCnt*5 : lichCnt*5+5]
	return append(lich, byte(lichCnt)<<5)
}

func unpackBits(in []byte) []m17.Bit {
	bits := make([]m17.Bit, 8*len(in))
	for i := range in {
		for j := range 8 {
			bits[i*8+j].Set((in[i] >> (7 - j)) & 1)
		}
	}
	return bits
}
func packBits(in []m17.Bit) []byte {
	// log.Printf("[DEBUG] packBits in: % v", in)
	bytes := make([]byte, len(in)/8)
	for i := range bytes {
		for j := range 8 {
			if in[8*i+j] {
				bytes[i] |= 1 << (7 - j)
			}
		}
	}
	// log.Printf("[DEBUG] packBits out: % 02x", bytes)
	return bytes
}
