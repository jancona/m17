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

// processSymbolStream reads RRC-filtered symbols from rxSymbols, detects sync bursts,
// extracts payloads, and delivers soft bits to frameSink. Used by both CC1200 and SX1255 modems.
// sps is the number of samples per symbol (5 for CC1200, 1 for SX1255 after max-abs decimation).
// It returns when rxSymbols is closed and everything received has been searched.
func processSymbolStream(rxSymbols <-chan float32, frameSink func(typ uint16, softBits []m17.SoftBit), sps int) {
	var symbols []m17.Symbol

	// m17.Symbol buffer size: 8 preamble symbols, 8 for the syncword, and m17.SymbolsPerFrame for the payload,
	// times two for lookahead, floor(sps/2) extra for timing error correction, plus padding.
	bufSize := 8*sps + 2*(8*sps+m17.SymbolsPerFrame*sps) + sps/2 + 256

	// Diagnostic: track minimum sync distance seen per interval
	// var minDist float32 = 999
	// var minDistType uint16
	// diagTicker := time.NewTicker(5 * time.Second)
	// defer diagTicker.Stop()

	// A modem's rxSymbols never closes. A finite input (BasebandReceiver)
	// does: from then on the buffer is topped up with silence, so the
	// lookahead the sync search needs is there for the last real symbols,
	// and the loop ends once they have all been consumed.
	closed := false
	realLeft := 0 // real symbols still in the buffer, once closed

	for {
		// Refill symbol buffer
		for len(symbols) < bufSize {
			if !closed {
				s, ok := <-rxSymbols
				if ok {
					symbols = append(symbols, m17.Symbol(s))
					continue
				}
				closed = true
				realLeft = len(symbols)
			}
			symbols = append(symbols, 0)
		}
		if closed && realLeft <= 0 {
			return
		}
		// Every case below consumes from the front of the buffer.
		before := len(symbols)

		// Looking for a sync burst: Euclidean distance to each pattern,
		// with the carrier offset fitted out (dc, in symbol units)
		dist, typ, dc := syncDistance(symbols, 0, sps)

		// // Track minimum distance for diagnostics
		// if dist < minDist {
		// 	minDist = dist
		// 	minDistType = typ
		// }
		// select {
		// case <-diagTicker.C:
		// 	typName := "?"
		// 	switch minDistType {
		// 	case m17.LSFSync:
		// 		typName = "LSF"
		// 	case m17.StreamSync:
		// 		typName = "Stream"
		// 	case m17.PacketSync:
		// 		typName = "Packet"
		// 	case m17.EOTMarker:
		// 		typName = "EOT"
		// 	}
		// 	log.Printf("[DEBUG] sync: minDist=%.2f type=%s (thresholds: see syncThreshold)", minDist, typName)
		// 	minDist = 999
		// default:
		// }

		switch {
		case typ == m17.LSFSync && dist < syncThreshold(typ):
			var pld []m17.SoftBit
			symbols, pld, _ = extractPayload(dist, dc, typ, symbols, sps)
			frameSink(typ, pld)

		case typ == m17.PacketSync && dist < syncThreshold(typ):
			var pld []m17.SoftBit
			symbols, pld, _ = extractPayload(dist, dc, typ, symbols, sps)
			frameSink(typ, pld)

		case typ == m17.StreamSync && dist < syncThreshold(typ):
			var pld []m17.SoftBit
			symbols, pld, _ = extractPayload(dist, dc, typ, symbols, sps)
			frameSink(typ, pld)

		case typ == m17.EOTMarker && dist < syncThreshold(typ):
			symbols = symbols[16*sps:]
			frameSink(typ, nil)

		default:
			// No sync found, advance one symbol
			symbols = symbols[1:]
		}
		realLeft -= before - len(symbols)
	}
}

// extractPayload takes the frame whose sync was found at the front of
// symbols, at distance dist with offset dc fitted. It refines the timing over
// the next sps/2 samples, removes the offset fitted there from the payload,
// and returns the symbols after the frame (less some lookahead), the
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
	// skip by most, but not all of the payload
	// if we skip everything we miss the next packet for some reason.
	symbols = symbols[(m17.SymbolsPerPayload-offset-16)*sps:]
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
