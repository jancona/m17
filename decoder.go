package m17

import (
	"fmt"
	"log"
	"math/rand"
)

const (
	LSFSync    = uint16(0x55F7)
	StreamSync = uint16(0xFF5D)
	PacketSync = uint16(0x75FF)
	BERTSync   = uint16(0xDF55)
	EOTMarker  = uint16(0x555D)
	// SyncLost is not a sync word: a modem that finds frames itself (an
	// MMDVM board) passes it to DecodeFrame when it reports losing the
	// signal. It ends a stream or packet in progress as the sync timeout
	// would. The timeout counts frames, so it never runs out on such a
	// modem once the frames stop.
	SyncLost = uint16(0x0000)
)

var (
	LSFSyncBytes    = []byte{0x55, 0xF7}
	StreamSyncBytes = []byte{0xFF, 0x5D}
	PacketSyncBytes = []byte{0x75, 0xFF}
	BERTSyncBytes   = []byte{0xDF, 0x55}
	EOTMarkerBytes  = []byte{0x55, 0x5D}
)

type Decoder struct {
	receivedRFLSF        func(lsf LSF, ber float64) error
	receivedRFStream     func(lsf LSF, payload []byte, sid, fn uint16, ber float64) error
	receivedRFStreamLICH func(lsf LSF, ber float64) error
	receivedRFStreamEOT  func(lsf LSF, sid, fn uint16, ber float64) error
	receivedRFPacket     func(lsf LSF, payload []byte, ber float64) error
	syncedType           uint16

	lsf *LSF

	frameData  []byte //decoded frame data, 206 bits, plus 4 flushing bits
	packetData []byte //whole packet data

	timeoutCnt   int
	gotLSF       bool
	lastPacketFN byte   // last packet frame number received (0xff when idle)
	lastStreamFN uint16 // last stream frame number received (0xffff when idle)
	lichParts    int
	streamID     uint16
	streamFN     uint16
	lsfBytes     []byte
	errors       int
	bits         int
	pending      *streamFrame // an out-of-sequence frame, held (see DecodeFrame)
}

// 8 preamble symbols, 8 for the syncword, and 960 for the payload.
// floor(sps/2)=2 extra samples for timing error correction
// plus some extra so we can make larger reads
const symbolBufSize = 8*5 + 2*(8*5+4800/25*5) + 2 + 256

func NewDecoder(
	receivedRFLSF func(lsf LSF, ber float64) error,
	receivedRFStream func(lsf LSF, payload []byte, sid, fn uint16, ber float64) error,
	receivedRFStreamLICH func(lsf LSF, ber float64) error,
	receivedRFStreamEOT func(lsf LSF, sid, fn uint16, ber float64) error,
	receivedRFPacket func(lsf LSF, payload []byte, ber float64) error,
) *Decoder {
	d := Decoder{
		receivedRFLSF:        receivedRFLSF,
		receivedRFStream:     receivedRFStream,
		receivedRFStreamLICH: receivedRFStreamLICH,
		receivedRFStreamEOT:  receivedRFStreamEOT,
		receivedRFPacket:     receivedRFPacket,
		lastPacketFN:         0xff,
		lastStreamFN:         0xffff,
		lsfBytes:             make([]byte, 30),
	}
	return &d
}

func (d *Decoder) DecodeFrame(typ uint16, softBits []SoftBit) {
	switch {
	case typ == LSFSync && d.syncedType == 0:
		d.gotLSF = false
		var e int
		d.lsf, e = decodeLSF(softBits)
		if d.lsf.CheckCRC() {
			log.Printf("[DEBUG] Received RF LSF: %s", d.lsf)
			d.gotLSF = true
			d.timeoutCnt = 0
			d.lastStreamFN = 0xffff
			d.lastPacketFN = 0xff
			d.errors = e
			d.bits = 368

			if d.lsf.Type[1]&byte(LSFTypeStream) == byte(LSFTypeStream) {
				d.syncedType = StreamSync
				d.lichParts = 0
				d.streamFN = 0
				d.streamID = uint16(rand.Intn(0x10000))
			} else { // packet mode
				d.syncedType = PacketSync
				d.packetData = make([]byte, 33*25)
			}
			d.receivedRFLSF(*d.lsf, float64(e)/3.68)
			// } else {
			// 	log.Printf("[DEBUG] Received RF LSF with bad CRC: %s", d.lsf)
		}

	case typ == PacketSync && d.syncedType == PacketSync:
		pktFrame, e := d.decodePacketFrame(softBits)
		d.errors += e
		d.bits += 368
		// log.Printf("[DEBUG] pktFrame: % x", pktFrame)
		lastFrame := (pktFrame[25] >> 7) != 0

		// If lastFrame is true, this value is the byte count in the frame,
		// otherwise it's the frame number
		frameNumOrByteCnt := byte((pktFrame[25] >> 2) & 0x1F)

		if lastFrame && frameNumOrByteCnt > 25 {
			log.Printf("[INFO] Fixing overrun in last frame: %d > 25", frameNumOrByteCnt)
			frameNumOrByteCnt = 25
		}

		log.Printf("[DEBUG] pktFrame[25]: %b, frameNumOrByteCnt: %d, last: %v", pktFrame[25], frameNumOrByteCnt, lastFrame)
		if lastFrame {
			log.Printf("[DEBUG] Frame %d BER: %1.1f", d.lastPacketFN+1, float64(e)/3.68)
		} else {
			log.Printf("[DEBUG] Frame %d BER: %1.1f", frameNumOrByteCnt, float64(e)/3.68)
		}
		// log.Printf("[DEBUG] frameData: % x %s", pktFrame, pktFrame)

		// Offsets in int: frame 10 onwards is past 255 bytes.
		if frameNumOrByteCnt <= 31 && frameNumOrByteCnt == d.lastPacketFN+1 && !lastFrame {
			start := int(frameNumOrByteCnt) * 25
			copy(d.packetData[start:start+25], pktFrame)
			d.lastPacketFN++
		} else if lastFrame {
			start := int(d.lastPacketFN+1) * 25
			end := start + int(frameNumOrByteCnt)
			copy(d.packetData[start:end], pktFrame[:frameNumOrByteCnt])
			d.packetData = d.packetData[:end]
			// log.Printf("[DEBUG] pktFrame[:frameNumOrByteCnt]: % 0x, d.packetData: % 0x", pktFrame[:frameNumOrByteCnt], d.packetData)
			log.Printf("[DEBUG] d.packetData: [% 2x]", d.packetData)
			if CRC(d.packetData) == 0 {
				d.receivedRFPacket(*d.lsf, d.packetData, float64(d.errors)/float64(d.bits)*100)
			} else {
				log.Printf("[DEBUG] Bad CRC not forwarded: %x", CRC(d.packetData))
			}
			// cleanup
			d.reset()
		}

	case typ == StreamSync:
		var f streamFrame
		f.data, f.lich, f.lichOK, f.fn, f.lichCnt, f.e = d.decodeStreamFrame(softBits)
		// Frame numbers count up by one per frame, modulo 0x8000. Only a
		// repeat of the last frame is dropped: the same frame detected twice.
		// Anything else is passed on, in sequence or not (but see below for
		// how one out of sequence is confirmed first). A gateway or
		// repeater that switches streams without sending a new LSF restarts
		// the count, and dropping lower numbers would lose the new caller's
		// audio until the count caught up, after a long stream the whole over.
		//
		// If the stream did change, the LICH reassembly may mix chunks of the
		// two LSFs. That LSF fails its CRC and is discarded, and the next six
		// frames rebuild the new one.
		//
		// But a frame decoded from noise (a board coasting for a few frames
		// after the signal went, a false sync) has a random number too. So a
		// frame more than a second's worth out of sequence is held until the
		// next one follows on from it: a real switch costs one frame's delay,
		// and a lone stray is dropped. (Seen: a radio switched off mid-over
		// was followed by frames 0b36, 6b97 and 7502, and the stream "ended"
		// at frame 7502, 20 minutes long.)
		fn7 := f.fn & 0x7fff
		if fn7 == d.lastStreamFN {
			break
		}
		if d.inSequence(fn7) {
			d.pending = nil
			d.streamFrame(f)
			break
		}
		if p := d.pending; p != nil && fn7 == (p.fn+1)&0x7fff {
			d.pending = nil
			if !d.streamFrame(*p) { // p could have ended the stream
				d.streamFrame(f)
			}
			break
		}
		if d.gotLSF { // else it's most likely noise, and there's a lot of it
			log.Printf("[DEBUG] Holding stream frame %04x: out of sequence after %04x", f.fn, d.lastStreamFN)
		}
		f.fn = fn7 // a follow-on frame is matched by number only
		d.pending = &f
	case typ == EOTMarker && d.syncedType == StreamSync:
		if d.gotLSF {
			// If this was already done above, gotLSF will be false
			d.streamFN = uint16(d.lastStreamFN+1) | 0x8000
			d.receivedRFStreamEOT(*d.lsf, d.streamID, d.streamFN, float64(d.errors)/float64(d.bits)*100)
		}
		// reset
		d.reset()
	}
	//RX sync timeout
	if d.syncedType != 0 {
		d.timeoutCnt++
		if typ == SyncLost || d.timeoutCnt > 960*2 {
			// A stream whose last frame arrived was reset then, so one still
			// synced here never got it, even if no frame came after its LSF
			// (lastStreamFN is then 0xffff, as if it ended: it used to be
			// left open, and the gateway with it).
			if d.syncedType == StreamSync && d.gotLSF {
				// If we timed out of a voice stream without a last frame, send the Voice End here
				log.Printf("[DEBUG] Timed out RF voice stream %04x", d.streamID)
				d.receivedRFStreamEOT(*d.lsf, d.streamID, d.streamFN, float64(d.errors)/float64(d.bits)*100)
			}
			d.reset()
		}
	}
}

// streamFrame is one decoded stream frame.
type streamFrame struct {
	data    []byte
	lich    []byte
	lichOK  bool // every Golay block of the LICH decoded
	fn      uint16
	lichCnt byte
	e       int
}

// inSequence reports whether a frame number follows the last one, allowing a
// second's worth of frames missed. After an LSF (no frame yet) it allows the
// same from frame 0.
func (d *Decoder) inSequence(fn7 uint16) bool {
	next := (d.lastStreamFN + 1) & 0x7fff
	return (fn7-next)&0x7fff < 25
}

// streamFrame takes in a stream frame accepted as part of the stream. It
// reports whether the frame ended the stream.
func (d *Decoder) streamFrame(f streamFrame) (ended bool) {
	d.frameData = f.data
	lich, fn, lichCnt, e := f.lich, f.fn, f.lichCnt, f.e
	fn7 := fn & 0x7fff
	d.errors += e
	d.bits += 272
	// A LICH with an uncorrectable Golay block holds raw bits: storing it
	// would spoil the LSF being rebuilt, which then fails its CRC and starts
	// over. Skip it and wait for the chunk to come round again.
	if f.lichOK && d.lichParts != 0x3F && lichCnt < 6 { //6 chunks = 0b111111
		//reconstruct LSF chunk by chunk
		copy(d.lsfBytes[lichCnt*5:lichCnt*5+5], lich)
		d.lichParts |= (1 << lichCnt)
		if d.lichParts == 0x3F {
			d.lichParts = 0
			lsfB := NewLSFFromBytes(d.lsfBytes)
			if lsfB.CheckCRC() {
				d.lichLSF(lsfB, e)
			} else {
				log.Printf("[DEBUG] Stream LSF CRC error: %v", lsfB)
			}
		}
	}
	// log.Printf("[DEBUG] Received stream frame: FN:%04X, LICH_CNT:%d, e: %d, BER: %1.1f", fn, lichCnt, e, float64(e)/2.72)
	// The last-frame flag is a single bit inside the convolutionally
	// coded payload, so a Viterbi failure can set it and end the over
	// early — after which the decoder resets and the gateway stops
	// forwarding until the operator re-keys. Honour it only on a
	// plausibly sequential frame: a burst large enough to flip bit 15
	// will usually disturb its neighbours too, and so fail this check.
	//
	// Rejecting a genuine last frame here is cheap: the transmitter
	// sends an EOT marker immediately afterwards, and that path (below)
	// terminates the stream. This only gives up the fast path, not the
	// reliable one.
	lastFrame := fn&0x8000 == 0x8000 && fn7 == (d.lastStreamFN+1)&0x7fff
	if !lastFrame {
		// Clear a last-frame flag rejected above before passing the frame
		// on, or whoever builds a stream from it (the gateway, for the
		// reflector and the duplex relay) ends the stream there anyway.
		// Seen on air as 00bb, f0bc, 00bd: the reflector got two streams.
		fn = fn7
	}
	if d.gotLSF {
		d.streamFN = fn
		d.receivedRFStream(*d.lsf, d.frameData, d.streamID, d.streamFN, float64(d.errors)/float64(d.bits)*100)
		d.timeoutCnt = 0
		if lastFrame {
			log.Printf("[DEBUG] Last frame for RF voice stream %04x", d.streamID)
			d.receivedRFStreamEOT(*d.lsf, d.streamID, d.streamFN, float64(d.errors)/float64(d.bits)*100)
		}
	}
	if lastFrame {
		d.reset()
	} else {
		d.lastStreamFN = fn
	}
	return lastFrame
}

func decodeLSF(softBit []SoftBit) (*LSF, int) {
	// log.Printf("[DEBUG] decodeLSF: len(pld): %d", len(pld))
	// log.Printf("[DEBUG] softBit: %#v", softBit)

	softBit = DerandomizeSoftBits(softBit)

	dSoftBit := DeinterleaveSoftBits(softBit)

	//decode
	vd := ViterbiDecoder{}
	lsf, _ := vd.DecodePunctured(dSoftBit, LSFPuncturePattern)

	//shift the buffer 1 position left - get rid of the encoded flushing bits
	lsf = lsf[1 : LSFLen+1]
	e := channelBitErrors(lsf, LSFPuncturePattern, LSFFinalBit, dSoftBit)
	// log.Printf("[DEBUG] lsf: %x", lsf)
	// if CRC(lsf) == 0 {
	// 	dst, err := DecodeCallsign(lsf[0:6])
	// 	if err != nil {
	// 		log.Printf("[ERROR] Bad dst callsign: %v", err)
	// 	}
	// 	src, err := DecodeCallsign(lsf[6:12])
	// 	if err != nil {
	// 		log.Printf("[ERROR] Bad src callsign: %v", err)
	// 	}
	// 	log.Printf("[DEBUG] dest: %s, src: %s", dst, src)
	// 	log.Printf("[DEBUG] LSF BER: %1.1f", float64(e)/3.68)
	// 	// } else {
	// 	// 	log.Printf("[DEBUG] Bad LSF CRC: %x", CRC(lsf))
	// }
	l := NewLSFFromBytes(lsf)
	return l, e
}

func (d *Decoder) decodeStreamFrame(softBit []SoftBit) (frameData []byte, lich []byte, lichOK bool, fn uint16, lichCnt byte, e int) {
	// log.Printf("[DEBUG] decodeStreamFrame: len(pld): %d", len(pld))
	// log.Printf("[DEBUG] pld: [% 1.1f]", pld)

	softBit = DerandomizeSoftBits(softBit)

	dSoftBit := DeinterleaveSoftBits(softBit)

	lich, lichOK = DecodeLICHChecked(dSoftBit[:96])
	lichCnt = lich[5] >> 5

	//decode
	vd := ViterbiDecoder{}
	frameData, _ = vd.DecodePunctured(dSoftBit[96:], StreamPuncturePattern)
	e = channelBitErrors(frameData[1:1+2+16], StreamPuncturePattern, 7, dSoftBit[96:])

	// log.Printf("[DEBUG] frameData[:3]: [% 02x]", frameData[:3])
	fn = (uint16(frameData[1]) << 8) | uint16(frameData[2])

	//shift 1+2 positions left - get rid of the encoded flushing bits and FN
	frameData = frameData[1+2:]

	return frameData, lich, lichOK, fn, lichCnt, e
}

func (d *Decoder) decodePacketFrame(softBit []SoftBit) ([]byte, int) {
	// log.Printf("[DEBUG] decodePacketFrame: len(pld): %d", len(pld))
	// log.Printf("[DEBUG] pld: %#v", pld)

	softBit = DerandomizeSoftBits(softBit)
	// log.Printf("[DEBUG] derandomized softBit: %#v", softBit)

	dSoftBit := DeinterleaveSoftBits(softBit)
	// log.Printf("[DEBUG] dSoftBit: %#v", dSoftBit)

	//decode
	vd := ViterbiDecoder{}
	pkt, _ := vd.DecodePunctured(dSoftBit, PacketPuncturePattern)
	e := channelBitErrors(pkt[1:1+26], PacketPuncturePattern, PacketModeFinalBit, dSoftBit)

	return pkt[1:], e
}

// channelBitErrors counts the received bits that were wrong before error
// correction: it re-encodes the decoded data as the transmitter did and
// compares each transmitted bit with the hard decision on the one received.
// Divided by the number of received bits it is the channel bit error rate,
// the same measure whether a modem supplies soft bits or hard ones.
func channelBitErrors(data []byte, pp PuncturePattern, finalBit byte, received []SoftBit) int {
	sent, err := ConvolutionalEncode(data, pp, finalBit)
	if err != nil {
		return 0
	}
	errs := 0
	for i := range min(len(sent), len(received)) {
		if bool(sent[i]) != (received[i] > SoftMaybe) {
			errs++
		}
	}
	return errs
}

func CalcSoftbits(pld []Symbol) []SoftBit {
	if len(pld) > SymbolsPerPayload {
		panic(fmt.Sprintf("pld contains %d symbols (>%d)", len(pld), SymbolsPerPayload))
	}
	softBit := make([]SoftBit, 2*SymbolsPerPayload) //raw frame soft bits

	for i, sym := range pld {
		//bit 0
		if sym >= SymbolList[3] {
			softBit[i*2+1] = SoftTrue
		} else if sym >= SymbolList[2] {
			softBit[i*2+1] = SoftBit(-SoftTrue/((SymbolList[3]-SymbolList[2])*SymbolList[2]) + sym*SoftTrue/(SymbolList[3]-SymbolList[2]))
		} else if sym >= SymbolList[1] {
			softBit[i*2+1] = SoftFalse
		} else if sym >= SymbolList[0] {
			softBit[i*2+1] = SoftBit(SoftTrue/((SymbolList[1]-SymbolList[0])*SymbolList[1]) - sym*SoftTrue/(SymbolList[1]-SymbolList[0]))
		} else {
			softBit[i*2+1] = SoftTrue
		}

		//bit 1
		if sym >= SymbolList[2] {
			softBit[i*2] = SoftFalse
		} else if sym >= SymbolList[1] {
			softBit[i*2] = SoftBit(SoftMaybe - (sym * SoftTrue / (SymbolList[2] - SymbolList[1])))
		} else {
			softBit[i*2] = SoftTrue
		}
	}
	return softBit
}

// lichLSF handles an LSF rebuilt from the LICH, whose frame error count was
// e. It starts a stream if no LSF was received. If the LSF names a different
// stream from the current one, the transmitter switched streams without
// sending a new LSF: the current stream ends and a new one starts.
func (d *Decoder) lichLSF(lsf *LSF, e int) {
	newStream := d.syncedType != StreamSync || !d.gotLSF
	if !newStream && !sameStream(d.lsf, lsf) {
		log.Printf("[DEBUG] LICH names a new stream: %s", lsf)
		// The ending stream's counts exclude this frame, which belongs to
		// the new one.
		ber := float64(d.errors-e) / float64(max(d.bits-272, 1)) * 100
		d.receivedRFStreamEOT(*d.lsf, d.streamID, (d.lastStreamFN+1)&0x7fff|0x8000, ber)
		d.errors = e
		d.bits = 272
		newStream = true
	}
	if newStream {
		d.syncedType = StreamSync
		d.streamID = uint16(rand.Intn(0x10000))
	}
	d.lsf = lsf
	d.gotLSF = true
	d.timeoutCnt = 0
	d.receivedRFStreamLICH(*d.lsf, float64(d.errors)/float64(d.bits)*100)
}

// sameStream reports whether two LSFs describe the same stream. META is
// left out: it can change during a stream (GNSS position, text).
func sameStream(a, b *LSF) bool {
	return a.Dst == b.Dst && a.Src == b.Src && a.Type == b.Type
}

func (d *Decoder) reset() {
	d.syncedType = 0
	d.lsf = nil
	d.gotLSF = false
	d.timeoutCnt = 0
	d.lastPacketFN = 0xff
	d.lastStreamFN = 0xffff
	d.lichParts = 0
	d.errors = 0
	d.bits = 0
	d.pending = nil
}
