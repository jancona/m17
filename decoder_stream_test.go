package m17

import (
	"slices"
	"testing"
)

// encodeStreamFrame returns the soft bits a perfect receiver would see for
// stream frame fn of a stream described by lsf, with its LICH chunk.
func encodeStreamFrame(t *testing.T, lsf *LSF, fn uint16) []SoftBit {
	t.Helper()
	cnt := int(fn&0x7fff) % 6
	lich := make([]byte, 6)
	copy(lich, lsf.ToBytes()[cnt*5:cnt*5+5])
	lich[5] = byte(cnt) << 5
	var lichBits []Bit
	for _, by := range EncodeLICH(lich) {
		for j := 7; j >= 0; j-- {
			var b Bit
			b.Set((by >> j) & 1)
			lichBits = append(lichBits, b)
		}
	}
	payload := make([]byte, 16)
	payload[0] = byte(fn)
	b, err := ConvolutionalEncodeStream(lichBits, NewStreamDatagram(0, fn, lsf, payload))
	if err != nil {
		t.Fatal(err)
	}
	return CalcSoftbits(AppendBits(nil, RandomizeBits(InterleaveBits(NewPayloadBits(b)))))
}

func streamLSF(t *testing.T, src string) *LSF {
	t.Helper()
	l, err := NewLSF("@ALL", src, LSFTypeStream, LSFDataTypeVoice, 0)
	if err != nil {
		t.Fatal(err)
	}
	return &l
}

// streamEvent is one decoder callback: "frame", "lich" or "end".
type streamEvent struct {
	kind string
	src  string
	sid  uint16
	fn   uint16
}

func recordingDecoder(events *[]streamEvent) *Decoder {
	return NewDecoder(
		func(LSF, float64) error { return nil },
		func(l LSF, _ []byte, sid, fn uint16, _ float64) error {
			*events = append(*events, streamEvent{"frame", l.Src.Callsign(), sid, fn})
			return nil
		},
		func(l LSF, _ float64) error {
			*events = append(*events, streamEvent{"lich", l.Src.Callsign(), 0, 0})
			return nil
		},
		func(l LSF, sid, fn uint16, _ float64) error {
			*events = append(*events, streamEvent{"end", l.Src.Callsign(), sid, fn})
			return nil
		},
		nil,
	)
}

// TestDecoderStreamSwitchWithoutLSF: a transmitter that switches to another
// caller's stream mid-transmission, with no new LSF and the frame number
// starting over, gets every frame through. Once the LICH has rebuilt the
// new LSF, the old stream ends and a new one starts.
//
// Here the first LSF rebuilt after the switch mixes chunks of both (slots 4
// and 5 come from the old stream's frames 106 and 107), fails its CRC and is
// discarded. Frames 4-9 then rebuild the new one, so it starts at frame 9.
func TestDecoderStreamSwitchWithoutLSF(t *testing.T) {
	a, b := streamLSF(t, "W2JJT"), streamLSF(t, "AA5RL")
	var ev []streamEvent
	d := recordingDecoder(&ev)
	d.DecodeFrame(LSFSync, encodeSoftBits(t, a.ToBytes(), LSFPuncturePattern, LSFFinalBit))
	for fn := uint16(100); fn < 110; fn++ {
		d.DecodeFrame(StreamSync, encodeStreamFrame(t, a, fn))
	}
	for fn := range uint16(12) {
		d.DecodeFrame(StreamSync, encodeStreamFrame(t, b, fn))
	}

	var frames []uint16
	var aSID, bSID uint16
	var ended, started bool
	for _, e := range ev {
		switch e.kind {
		case "frame":
			frames = append(frames, e.fn)
			if e.src == "W2JJT" {
				aSID = e.sid
			} else {
				bSID = e.sid
			}
		case "end":
			// The old stream's last frame is the new caller's frame 8,
			// the last one delivered under it.
			if e.src != "W2JJT" || e.sid != aSID || e.fn != 9|0x8000 {
				t.Errorf("end event %+v, want W2JJT stream %04x ending at frame %04x", e, aSID, 9|0x8000)
			}
			ended = true
		case "lich":
			if e.src == "AA5RL" {
				if !ended {
					t.Error("new stream started before the old one ended")
				}
				started = true
			}
		}
	}
	want := []uint16{100, 101, 102, 103, 104, 105, 106, 107, 108, 109, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}
	if !slices.Equal(frames, want) {
		t.Errorf("delivered frames %v, want %v", frames, want)
	}
	if !ended || !started {
		t.Fatalf("old stream ended %v, new stream started %v; want both", ended, started)
	}
	if bSID == aSID {
		t.Errorf("new stream kept stream ID %04x", aSID)
	}
	// Frames 0-8 arrive before the new LSF is complete and go out under the
	// old one; from frame 9, whose LICH chunk completes it, under the new.
	for _, e := range ev {
		if e.kind == "frame" && e.fn < 100 {
			if wantSrc := map[bool]string{true: "W2JJT", false: "AA5RL"}[e.fn < 9]; e.src != wantSrc {
				t.Errorf("frame %d delivered as %s, want %s", e.fn, e.src, wantSrc)
			}
		}
	}
}

// TestDecoderDropsRepeatedFrame: the same frame number twice in a row is
// delivered once.
func TestDecoderDropsRepeatedFrame(t *testing.T) {
	a := streamLSF(t, "W2JJT")
	var ev []streamEvent
	d := recordingDecoder(&ev)
	d.DecodeFrame(LSFSync, encodeSoftBits(t, a.ToBytes(), LSFPuncturePattern, LSFFinalBit))
	for _, fn := range []uint16{0, 1, 1, 2, 4} {
		d.DecodeFrame(StreamSync, encodeStreamFrame(t, a, fn))
	}
	var frames []uint16
	for _, e := range ev {
		if e.kind == "frame" {
			frames = append(frames, e.fn)
		}
	}
	if want := []uint16{0, 1, 2, 4}; !slices.Equal(frames, want) {
		t.Errorf("delivered frames %v, want %v", frames, want)
	}
}

// TestDecoderCorruptLastFlag: a frame number that decodes with the
// last-frame bit set but out of sequence (00bc read as f0bc on air) neither
// ends the stream nor reaches the callback, so a stream built from the
// callbacks isn't cut short. A genuine last frame still ends it.
func TestDecoderCorruptLastFlag(t *testing.T) {
	a := streamLSF(t, "W2JJT")
	var ev []streamEvent
	d := recordingDecoder(&ev)
	d.DecodeFrame(LSFSync, encodeSoftBits(t, a.ToBytes(), LSFPuncturePattern, LSFFinalBit))
	for _, fn := range []uint16{0xba, 0xbb, 0xf0bc, 0xbd, 0xbe | 0x8000} {
		d.DecodeFrame(StreamSync, encodeStreamFrame(t, a, fn))
	}
	var got []streamEvent
	for _, e := range ev {
		if e.kind != "lich" {
			got = append(got, streamEvent{kind: e.kind, fn: e.fn})
		}
	}
	want := []streamEvent{
		{kind: "frame", fn: 0xba}, {kind: "frame", fn: 0xbb},
		// 0x70bc out of sequence, and nothing follows on from it: dropped
		{kind: "frame", fn: 0xbd},
		{kind: "frame", fn: 0xbe | 0x8000}, {kind: "end", fn: 0xbe | 0x8000},
	}
	if !slices.Equal(got, want) {
		t.Errorf("events %+v, want %+v", got, want)
	}
}

// TestDecoderLICHStartedStreamEnds: a stream whose LSF was missed, picked up
// from the LICH, still ends on an EOT marker.
func TestDecoderLICHStartedStreamEnds(t *testing.T) {
	a := streamLSF(t, "W2JJT")
	var ev []streamEvent
	d := recordingDecoder(&ev)
	for fn := uint16(20); fn < 28; fn++ {
		d.DecodeFrame(StreamSync, encodeStreamFrame(t, a, fn))
	}
	d.DecodeFrame(EOTMarker, nil)
	if n := len(ev); n == 0 || ev[n-1].kind != "end" || ev[n-1].fn != 28|0x8000 {
		t.Errorf("events %+v, want an end at frame %04x last", ev, 28|0x8000)
	}
}

// TestDecoderSyncLost: an MMDVM board reports losing the signal, rather
// than the decoder timing out (its timeout counts frames, and none come).
// A stream that got no further than its LSF, as with a false LSF decoded
// from noise, ends as lost; so does one partway through; and the decoder is
// ready for the next LSF.
func TestDecoderSyncLost(t *testing.T) {
	a, b := streamLSF(t, "W2JJT"), streamLSF(t, "N1ADJ")
	var ev []streamEvent
	d := recordingDecoder(&ev)
	d.DecodeFrame(SyncLost, nil) // nothing in progress: nothing happens

	d.DecodeFrame(LSFSync, encodeSoftBits(t, a.ToBytes(), LSFPuncturePattern, LSFFinalBit))
	d.DecodeFrame(SyncLost, nil)
	d.DecodeFrame(LSFSync, encodeSoftBits(t, b.ToBytes(), LSFPuncturePattern, LSFFinalBit))
	d.DecodeFrame(StreamSync, encodeStreamFrame(t, b, 0))
	d.DecodeFrame(StreamSync, encodeStreamFrame(t, b, 1))
	d.DecodeFrame(SyncLost, nil)

	want := []streamEvent{
		{"end", "W2JJT", ev[0].sid, 0},
		{"frame", "N1ADJ", ev[1].sid, 0},
		{"frame", "N1ADJ", ev[1].sid, 1},
		{"end", "N1ADJ", ev[1].sid, 1},
	}
	if !slices.Equal(ev, want) {
		t.Errorf("events\n%v, want\n%v", ev, want)
	}
	if d.syncedType != 0 {
		t.Errorf("still synced to %04x after SyncLost", d.syncedType)
	}
}

// TestDecoderDropsStrayFrames: the frames an MMDVM board sends while coasting
// after the signal goes have random numbers. None reaches the callback, and
// the stream ends at the last real frame. A real switch to a new count
// (two frames in a row from it) still gets through.
func TestDecoderDropsStrayFrames(t *testing.T) {
	a := streamLSF(t, "N1ADJ")
	var ev []streamEvent
	d := recordingDecoder(&ev)
	d.DecodeFrame(LSFSync, encodeSoftBits(t, a.ToBytes(), LSFPuncturePattern, LSFFinalBit))
	for _, fn := range []uint16{0x7b, 0x7c, 0x0b36, 0x6b97, 0x7502} { // seen on air
		d.DecodeFrame(StreamSync, encodeStreamFrame(t, a, fn))
	}
	d.DecodeFrame(SyncLost, nil)
	d.DecodeFrame(LSFSync, encodeSoftBits(t, a.ToBytes(), LSFPuncturePattern, LSFFinalBit))
	for _, fn := range []uint16{0, 1, 0x300, 0x301, 0x302} {
		d.DecodeFrame(StreamSync, encodeStreamFrame(t, a, fn))
	}
	var got []uint16
	for _, e := range ev {
		switch e.kind {
		case "frame":
			got = append(got, e.fn)
		case "end":
			got = append(got, 0xeeee)
		}
	}
	want := []uint16{0x7b, 0x7c, 0xeeee, 0, 1, 0x300, 0x301, 0x302}
	if !slices.Equal(got, want) {
		t.Errorf("frames %04x, want %04x", got, want)
	}
}

// lichAcquiredAt feeds frames to a decoder that saw no LSF and returns how
// many it took to rebuild the LSF from the LICH (0 if it never did).
func lichAcquiredAt(frames [][]SoftBit) int {
	var ev []streamEvent
	d := recordingDecoder(&ev)
	for i, f := range frames {
		d.DecodeFrame(StreamSync, f)
		for _, e := range ev {
			if e.kind == "lich" {
				return i + 1
			}
		}
	}
	return 0
}

// TestDecoderLateEntry: a receiver that joins a stream partway through, with
// a frame number far from 0, rebuilds the LSF from the first six frames' LICH
// chunks. The first frame is out of sequence and held until the second
// follows on from it; the second used to be dropped then, because no LSF
// meant the decoder was not yet synced, and its chunk had to wait another
// six frames.
func TestDecoderLateEntry(t *testing.T) {
	a := streamLSF(t, "W2JJT")
	var frames [][]SoftBit
	for fn := uint16(0x1234); fn < 0x1234+12; fn++ {
		frames = append(frames, encodeStreamFrame(t, a, fn))
	}
	if n := lichAcquiredAt(frames); n != 6 {
		t.Errorf("LSF rebuilt after %d frames, want 6", n)
	}
}

// TestDecoderSkipsUncorrectableLICH: a frame whose LICH has an uncorrectable
// Golay block (4 bit errors) contributes no chunk. Storing its raw bits
// would spoil the rebuilt LSF, which would fail its CRC and start over.
func TestDecoderSkipsUncorrectableLICH(t *testing.T) {
	a := streamLSF(t, "W2JJT")
	var frames [][]SoftBit
	for fn := uint16(0x1234); fn < 0x1234+18; fn++ {
		frames = append(frames, encodeStreamFrame(t, a, fn))
	}
	// Flip 4 bits of the first Golay block of frame 2's LICH. Bit i after
	// deinterleaving is bit interleaveSequence[i] on air, and flipping a
	// soft bit commutes with derandomizing.
	for i := range 4 {
		b := &frames[1][interleaveSequence[i]]
		*b = SoftTrue - *b
	}
	// Frames 1 and 3-6 give five chunks; frame 7 repeats frame 1's, and
	// frame 8 brings frame 2's.
	if n := lichAcquiredAt(frames); n != 8 {
		t.Errorf("LSF rebuilt after %d frames, want 8", n)
	}
}
