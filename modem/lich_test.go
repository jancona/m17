package modem

import (
	"testing"
	"time"

	"github.com/jancona/m17"
)

// lichOf decodes the LICH of an error-free stream frame: its syncword and
// 368 payload bits, as bits. It returns LICH_CNT and the LSF chunk.
func lichOf(t *testing.T, frame []m17.Bit) (int, []byte) {
	t.Helper()
	if len(frame) != 16+m17.BitsPerPayload {
		t.Fatalf("frame is %d bits, want %d", len(frame), 16+m17.BitsPerPayload)
	}
	if sync := packBits(frame[:16]); sync[0] != m17.StreamSyncBytes[0] || sync[1] != m17.StreamSyncBytes[1] {
		t.Fatalf("frame starts % x, not the stream syncword", sync)
	}
	soft := make([]m17.SoftBit, m17.BitsPerPayload)
	for i, b := range frame[16:] {
		if b {
			soft[i] = m17.SoftTrue
		}
	}
	d := m17.DeinterleaveSoftBits(m17.DerandomizeSoftBits(soft))
	lich, ok := m17.DecodeLICHChecked(d[:96])
	if !ok {
		t.Fatal("LICH did not decode")
	}
	return int(lich[5] >> 5), lich[:5]
}

func symbolBits(t *testing.T, syms []m17.Symbol) []m17.Bit {
	t.Helper()
	bits := make([]m17.Bit, 0, 2*len(syms))
	for i, s := range syms {
		d := -1
		for j, v := range m17.SymbolMap {
			if v == s {
				d = j
			}
		}
		if d < 0 {
			t.Fatalf("symbol %d is %v, not a constellation point", i, s)
		}
		bits = append(bits, d&2 != 0, d&1 != 0)
	}
	return bits
}

// wrapStream is a stream that starts at FN 0x7FFA, n frames long: FN wraps
// from 0x7FFF to 0 after its sixth frame. With LICH_CNT = FN mod 6 the
// frame after 0x7FFF (LICH_CNT 1) would repeat LICH_CNT 0.
func wrapStream(t *testing.T, sid uint16, n int) []m17.StreamDatagram {
	t.Helper()
	lsf, err := m17.NewLSF("@ALL", "W1AW", m17.LSFTypeStream, m17.LSFDataTypeVoice, 0)
	if err != nil {
		t.Fatal(err)
	}
	var sds []m17.StreamDatagram
	for i := range n {
		fn := uint16(0x7FFA+i) & 0x7FFF
		if i == n-1 {
			fn |= 0x8000
		}
		sds = append(sds, m17.NewStreamDatagram(sid, fn, &lsf, make([]byte, 16)))
	}
	return sds
}

// checkLICH checks that frame i of a stream carries LICH_CNT i mod 6 and the
// matching chunk of the LSF (spec 2.8.1).
func checkLICH(t *testing.T, what string, i int, frame []m17.Bit, lsf *m17.LSF) {
	t.Helper()
	cnt, chunk := lichOf(t, frame)
	if cnt != i%6 {
		t.Errorf("%s frame %d: LICH_CNT %d, want %d", what, i, cnt, i%6)
	}
	want := lsf.ToBytes()[cnt*5 : cnt*5+5]
	if string(chunk) != string(want) {
		t.Errorf("%s frame %d: LSF chunk % x, want % x", what, i, chunk, want)
	}
}

// TestStreamBasebandLICHCount: LICH_CNT counts each stream's frames from 0,
// across the FN wrap, and starts again at 0 for a stream that takes over.
func TestStreamBasebandLICHCount(t *testing.T) {
	a := wrapStream(t, 0x1111, 14)
	a[len(a)-1].FrameNumber &= 0x7FFF // still on the air: b takes over
	a[len(a)-1].LastFrame = false
	b := wrapStream(t, 0x2222, 8)
	bursts, err := streamBursts(append(a, b...))
	if err != nil {
		t.Fatal(err)
	}
	var frames [][]m17.Bit
	for _, burst := range bursts {
		bits := symbolBits(t, burst)
		if len(bits) == 16+m17.BitsPerPayload && packBits(bits[:16])[0] == m17.StreamSyncBytes[0] &&
			packBits(bits[:16])[1] == m17.StreamSyncBytes[1] {
			frames = append(frames, bits)
		}
	}
	if len(frames) != len(a)+len(b) {
		t.Fatalf("%d stream frames, want %d", len(frames), len(a)+len(b))
	}
	for i := range a {
		checkLICH(t, "stream a", i, frames[i], a[i].LSF)
	}
	for i := range b {
		checkLICH(t, "stream b", i, frames[len(a)+i], b[i].LSF)
	}
}

// TestMMDVMLICHCount: the MMDVM driver counts LICH_CNT the same way.
func TestMMDVMLICHCount(t *testing.T) {
	m := &MMDVM{sendCmds: make(chan []byte, 64), sleep: time.Sleep}
	a := wrapStream(t, 0x1111, 14)
	b := wrapStream(t, 0x2222, 8)
	b[0].FrameNumber = 0x0123 // joined late, after a ended
	for _, s := range [][]m17.StreamDatagram{a, b} {
		var frames [][]m17.Bit
		for _, sd := range s {
			if err := m.TransmitVoiceStream(sd); err != nil {
				t.Fatal(err)
			}
			for len(m.sendCmds) > 0 {
				cmd := <-m.sendCmds
				if cmd[2] == mmdvmM17Stream {
					frames = append(frames, unpackBits(cmd[4:]))
				}
			}
		}
		if len(frames) != len(s) {
			t.Fatalf("%d stream frames, want %d", len(frames), len(s))
		}
		for i := range s {
			checkLICH(t, "MMDVM", i, frames[i], s[i].LSF)
		}
	}
}
