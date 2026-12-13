package modem

import (
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/jancona/m17"
)

// Baseband here means the modulating signal of the FM transmitter, which is
// also the receiver's FM discriminator output: a real signal whose value is
// the instantaneous frequency deviation in Hz. M17 puts symbol +1 at +800 Hz
// and +3 at +2400 Hz.
//
// The CC1200 and SX1255 modems both run through the functions in this file,
// so driving them directly exercises the same receiver and transmitter, minus
// the radio-specific stages on either side (the CC1200's discriminator scaling
// and IIR filter; the SX1255's IQ channel filter, FM (de)modulator, software
// AFC and 125 kSa/s resampling).

const (
	// BasebandSampleRate is the rate the transmitter produces and the
	// receiver's matched filter runs at: 24 kSa/s, 5 samples per symbol.
	BasebandSampleRate = samplesPerSecond

	// SymbolDeviationHz is the deviation of symbol +1. Symbol s sits at
	// s × SymbolDeviationHz.
	SymbolDeviationHz = 800.0

	// basebandSPS is samples per symbol at BasebandSampleRate.
	basebandSPS = BasebandSampleRate / 4800

	// maxBasebandResampleFactor bounds the interpolation and decimation
	// factors the receiver will build a resampler for. Each factor costs
	// that many polyphase branches of 24 taps.
	maxBasebandResampleFactor = 125
)

// rxScalingCoeffHz scales the RRC matched-filter output of a baseband in Hz
// so that symbols land on the ±1/±3 grid the sync detector and soft
// demodulator expect.
//
// It is rxScalingCoeffSX1255 restated for Hz: that constant applies to the
// SX1255's demodulator output in radians per sample at 25 kSa/s, and one
// radian per sample at 25 kSa/s is 25000/2π Hz. It has not been re-tuned;
// see rxScalingCoeffSX1255 for how it was chosen.
const rxScalingCoeffHz = rxScalingCoeffSX1255 * 2 * math.Pi / sx1255DemodRate

// basebandRX is the receive chain shared by every software demodulator in
// this package:
//
//	baseband in Hz at sampleRate
//	→ rational resampler to 24 kSa/s (omitted when sampleRate is 24000)
//	→ RRC matched filter, scaled to symbol units
//
// The output is a symbol-unit signal at 5 samples per symbol, for a
// symbolSearch.
type basebandRX struct {
	resampler *RationalResampler // nil at 24 kSa/s
	matched   *SampleToSymbol
}

func newBasebandRX(sampleRate int) (*basebandRX, error) {
	return newBasebandRXScaled(sampleRate, rxScalingCoeffHz)
}

// newBasebandRXScaled is newBasebandRX with the matched-filter scaling
// exposed, so tests can sweep it.
func newBasebandRXScaled(sampleRate int, scalingCoeff float64) (*basebandRX, error) {
	interp, decim, err := basebandResampleRatio(sampleRate)
	if err != nil {
		return nil, err
	}
	rx := &basebandRX{matched: NewSampleToSymbol(rrcTaps5, scalingCoeff)}
	if interp != decim {
		rx.resampler = NewRationalResampler(interp, decim)
	}
	return rx, nil
}

// Process returns the symbols for a block of baseband. They are overwritten by
// the next call.
func (rx *basebandRX) Process(hz []float64) []float32 {
	if rx.resampler != nil {
		hz = rx.resampler.Process(hz)
	}
	return rx.matched.Process(hz)
}

// basebandResampleRatio returns interp/decim such that
// sampleRate × interp / decim = BasebandSampleRate.
func basebandResampleRatio(sampleRate int) (interp, decim int, err error) {
	if sampleRate <= 0 {
		return 0, 0, fmt.Errorf("sample rate %d: must be positive", sampleRate)
	}
	g := gcd(sampleRate, BasebandSampleRate)
	interp, decim = BasebandSampleRate/g, sampleRate/g
	if interp > maxBasebandResampleFactor || decim > maxBasebandResampleFactor {
		return 0, 0, fmt.Errorf("sample rate %d: resampling to %d needs factors %d/%d, more than %d",
			sampleRate, BasebandSampleRate, interp, decim, maxBasebandResampleFactor)
	}
	return interp, decim, nil
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

// FrameSink receives each frame the receiver finds: its sync type
// (m17.LSFSync, m17.StreamSync, m17.PacketSync or m17.EOTMarker) and, except
// for EOT, the soft bits of its payload. (*m17.Decoder).DecodeFrame is one.
type FrameSink = func(typ uint16, softBits []m17.SoftBit)

// BasebandReceiver demodulates an FM discriminator output with the same
// receiver the CC1200 and SX1255 modems use: rational resampling to
// 24 kSa/s, an RRC matched filter, sync search with timing recovery, and
// soft-bit extraction. Frames go to the FrameSink, typically an
// (*m17.Decoder).DecodeFrame.
//
// Input is in Hz of instantaneous frequency deviation (symbol +1 = +800 Hz).
// A carrier frequency offset arrives as a constant on every symbol; the sync
// detector measures it on each frame's sync word and removes it from that
// frame, up to about ±3000 Hz. There is no polarity detection: inverted
// polarity does not sync.
//
// The sink is called from a goroutine of the receiver's own, one frame at a
// time. Close waits for the last call to return.
type BasebandReceiver struct {
	in        *rxQueue[float64]
	done      chan struct{}
	flush     int
	closeOnce sync.Once
}

// NewBasebandReceiver starts a receiver for baseband at sampleRate samples
// per second. 24000 is used as is; other rates are resampled to it, which
// works for any rate whose ratio to 24000 reduces to factors of at most 125:
// 48000, 25000, 12000, 96000 and 125000 among them. Only 24000, 25000 (as the
// SX1255 uses) and 48000 are tested.
func NewBasebandReceiver(sampleRate int, sink FrameSink) (*BasebandReceiver, error) {
	if sink == nil {
		return nil, errors.New("nil frame sink")
	}
	rx, err := newBasebandRX(sampleRate)
	if err != nil {
		return nil, err
	}
	r := &BasebandReceiver{
		in:   newRXQueue[float64]("Baseband", sampleRate, 100*time.Millisecond),
		done: make(chan struct{}),
		// Enough silence to push the last real samples through the
		// resampler and the RRC filter: 20 ms, about 100 symbols.
		flush: sampleRate / 50,
	}
	go func() {
		defer close(r.done)
		search := newSymbolSearch(sink, basebandSPS)
		r.in.run(func(hz []float64) { search.Process(rx.Process(hz)) })
		search.Flush()
	}()
	return r, nil
}

// Write feeds samples, in Hz, to the receiver. It blocks while the receiver
// catches up. It must not be called after Close.
func (r *BasebandReceiver) Write(samples []float64) {
	r.in.put(samples)
}

// WriteFloat32 is Write for float32 samples.
func (r *BasebandReceiver) WriteFloat32(samples []float32) {
	block := make([]float64, len(samples))
	for i, s := range samples {
		block[i] = float64(s)
	}
	r.in.put(block)
}

// Close ends the input. The receiver runs on over silence until every sample
// written has been through the whole chain, then stops; Close returns once
// the last frame has been delivered.
func (r *BasebandReceiver) Close() {
	r.closeOnce.Do(func() {
		r.in.put(make([]float64, r.flush))
		r.in.close()
	})
	<-r.done
}

// DecodeBaseband runs samples, in Hz at sampleRate, through a
// BasebandReceiver and returns once every frame found has gone to sink.
func DecodeBaseband(samples []float64, sampleRate int, sink FrameSink) error {
	r, err := NewBasebandReceiver(sampleRate, sink)
	if err != nil {
		return err
	}
	r.Write(samples)
	r.Close()
	return nil
}

// BasebandModulator is the transmitter's pulse shaper: it turns symbols into
// baseband in Hz of deviation at BasebandSampleRate, RRC filtered (alpha 0.5,
// span 8 symbols) and scaled so that symbol +1 is SymbolDeviationHz at the
// symbol centre. Filter state carries over from one Modulate call to the
// next, so a transmission can be fed a frame at a time.
//
// Output lags input by the filter's delay (4 symbols, 20 samples). A call
// whose symbols end with the EoT marker (M17 spec §1.4.5) ends the
// transmission: the modulator then flushes the filter, so the output also
// carries the marker's last symbols through the filter's tail (8 more
// symbols, 40 samples, the last 4 of them zero), and empties it for the next
// transmission. Every transmitter ends with an EoT, so none has to remember
// to flush.
type BasebandModulator struct {
	shaper *TXPulseShaper
}

// NewBasebandModulator returns a modulator with an empty filter.
func NewBasebandModulator() *BasebandModulator {
	return &BasebandModulator{shaper: NewTXPulseShaper(rrcTaps5, basebandSPS)}
}

// Reset empties the filter for a new transmission.
func (b *BasebandModulator) Reset() {
	b.shaper.Reset()
}

// Modulate returns 5 samples per symbol, in Hz. If symbols end with the EoT
// marker, the filter's tail follows them and the filter is emptied.
func (b *BasebandModulator) Modulate(symbols []m17.Symbol) []float64 {
	out := b.shaper.Process(symbols)
	if endsWithEOT(symbols) {
		out = append(out, b.shaper.Flush()...)
	}
	// rrcTaps5 has a gain of sqrt(5) for the receiver; pulse shaping by
	// zero-stuffing loses it, so restore it to put the symbol centres back
	// at ±1/±3 before scaling to Hz.
	for i := range out {
		out[i] *= math.Sqrt(5)
		out[i] *= SymbolDeviationHz
	}
	return out
}

// endsWithEOT reports whether symbols end with a whole EoT marker. Random
// payload ending with the marker's 192 symbols is not a practical concern.
func endsWithEOT(symbols []m17.Symbol) bool {
	if len(symbols) < m17.SymbolsPerFrame {
		return false
	}
	tail := symbols[len(symbols)-m17.SymbolsPerFrame:]
	for i, s := range tail {
		if s != m17.EOTSymbols[i%len(m17.EOTSymbols)] {
			return false
		}
	}
	return true
}

// PacketBaseband returns the baseband, in Hz at BasebandSampleRate, of a
// packet transmission as the modems send it: preamble, LSF, packet frames
// and EOT.
func PacketBaseband(p m17.Packet) ([]float64, error) {
	bursts, err := packetBursts(p)
	if err != nil {
		return nil, err
	}
	return modulateBursts(bursts), nil
}

// StreamBaseband returns the baseband, in Hz at BasebandSampleRate, of a
// stream transmission as the modems send it, one datagram at a time:
// preamble and LSF before the first frame, each stream frame, and EOT after
// the frame marked LastFrame. FrameNumber is sent as is, so the last frame's
// should carry the end-of-stream bit (0x8000) too; m17.NewStreamDatagram
// sets LastFrame from it. Should the stream ID change part way, the old
// stream is ended with an EOT and the new one starts with its own preamble
// and LSF, as on a repeater handing over. Datagrams after a LastFrame start
// a new transmission in the same output, with the modulator carried over.
func StreamBaseband(frames []m17.StreamDatagram) ([]float64, error) {
	bursts, err := streamBursts(frames)
	if err != nil {
		return nil, err
	}
	return modulateBursts(bursts), nil
}

// streamBursts returns the symbols StreamBaseband modulates, in the pieces
// the modems write them.
func streamBursts(frames []m17.StreamDatagram) ([][]m17.Symbol, error) {
	var out [][]m17.Symbol
	active := false
	var id uint16
	var lich lichCounter
	for _, sd := range frames {
		start := !active
		handover := active && sd.StreamID != id
		if start || handover {
			lich = 0
		}
		bursts, err := streamFrameBursts(sd, start, handover, lich.next())
		if err != nil {
			return nil, err
		}
		out = append(out, bursts...)
		active, id = !sd.LastFrame, sd.StreamID
	}
	return out, nil
}

func modulateBursts(bursts [][]m17.Symbol) []float64 {
	mod := NewBasebandModulator()
	var out []float64
	for _, b := range bursts {
		out = append(out, mod.Modulate(b)...)
	}
	return out
}

// packetBursts returns the symbols of a packet transmission in the pieces
// the modems write them: preamble, LSF, each packet frame, EOT.
func packetBursts(p m17.Packet) ([][]m17.Symbol, error) {
	if p.LSF == nil {
		return nil, errors.New("packet has no LSF")
	}
	bursts := [][]m17.Symbol{m17.AppendPreamble(nil, m17.LSFPreamble)}
	syms, err := generateLSFSymbols(p.LSF)
	if err != nil {
		return nil, fmt.Errorf("failed to generate LSF symbols: %w", err)
	}
	bursts = append(bursts, syms)

	if _, err := m17.AppendPacketType(nil, p.Type); err != nil {
		return nil, err
	}
	chunkCnt := 0
	packetData := p.PayloadBytes()
	for bytesLeft := len(packetData); bytesLeft > 0; bytesLeft -= 25 {
		syms = m17.AppendSyncwordSymbols(nil, m17.PacketSync)
		chunk := make([]byte, 25+1) // 25 bytes from the packet plus 6 bits of metadata
		if bytesLeft > 25 {
			// not the last chunk
			copy(chunk, packetData[chunkCnt*25:chunkCnt*25+25])
			chunk[25] = byte(chunkCnt << 2)
		} else {
			// last chunk
			copy(chunk, packetData[chunkCnt*25:chunkCnt*25+bytesLeft])
			//EOT bit set to 1, set counter to the amount of bytes in this (the last) chunk
			if bytesLeft%25 == 0 {
				chunk[25] = (1 << 7) | ((25) << 2)
			} else {
				chunk[25] = uint8((1 << 7) | ((bytesLeft % 25) << 2))
			}
		}
		b, err := m17.ConvolutionalEncode(chunk, m17.PacketPuncturePattern, m17.PacketModeFinalBit)
		if err != nil {
			return nil, fmt.Errorf("unable to encode packet: %w", err)
		}
		encodedBits := m17.NewPayloadBits(b)
		rfBits := m17.InterleaveBits(encodedBits)
		rfBits = m17.RandomizeBits(rfBits)
		bursts = append(bursts, m17.AppendBits(syms, rfBits))
		chunkCnt++
	}
	return append(bursts, m17.AppendEOT(nil)), nil
}

// streamFrameBursts returns the symbols to send for one stream datagram, in
// the pieces the modems write them. start means no stream is on the air, so
// the frame needs a preamble and LSF; handover means another stream is, so
// it is ended with an EOT first. After the frame marked LastFrame comes an
// EOT. lichCnt is the frame's LICH_CNT, from the stream's lichCounter.
func streamFrameBursts(sd m17.StreamDatagram, start, handover bool, lichCnt int) ([][]m17.Symbol, error) {
	if sd.LSF == nil {
		return nil, errors.New("stream datagram has no LSF")
	}
	var bursts [][]m17.Symbol
	if handover {
		bursts = append(bursts, m17.AppendEOT(nil))
	}
	if start || handover {
		bursts = append(bursts, m17.AppendPreamble(nil, m17.LSFPreamble))
		syms, err := generateLSFSymbols(sd.LSF)
		if err != nil {
			return nil, fmt.Errorf("failed to generate LSF symbols: %w", err)
		}
		bursts = append(bursts, syms)
	}
	syms, err := generateStreamSymbols(sd, lichCnt)
	if err != nil {
		return nil, fmt.Errorf("failed to generate stream symbols: %w", err)
	}
	bursts = append(bursts, syms)
	if sd.LastFrame {
		bursts = append(bursts, m17.AppendEOT(nil))
	}
	return bursts, nil
}
