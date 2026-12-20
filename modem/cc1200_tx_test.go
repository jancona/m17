package modem

import (
	"bytes"
	"encoding/binary"
	"io"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jancona/m17"
)

const (
	// fakeHATBlock is the firmware's BSB_SIZE: the payload of every TX-data
	// command, 40 ms of baseband.
	fakeHATBlock = 960
	// fakeHATBlocks is how many blocks fit in the firmware's TX buffer: it
	// has room for ten, less the byte that tells full from empty.
	fakeHATBlocks = 9
)

// fakeHAT is the serial port of a CC1200 HAT with firmware 2.3, as far as
// transmitting goes: it refuses TX-data commands of the wrong size, buffers
// the rest and plays them out in real time. Replies go straight to the
// driver's cmdSource, as the goroutine that reads the port would send them.
type fakeHAT struct {
	replies chan<- commandV2

	mu      sync.Mutex
	tx      bool
	sizes   []int     // payload size of each TX-data command
	samples []byte    // baseband accepted
	onAir   time.Time // when the last nonzero sample accepted will have gone out
	drained time.Time // when the buffer will be empty
	starts  int
	stops   int
	clipped time.Duration // baseband, trailing zeros aside, lost to TX stops
}

func (f *fakeHAT) Read([]byte) (int, error) { return 0, io.EOF }
func (f *fakeHAT) Close() error             { return nil }

func (f *fakeHAT) Write(b []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replies <- newCommandV2(b[0], []byte{f.handle(b)})
	return len(b), nil
}

func (f *fakeHAT) handle(b []byte) byte {
	now := time.Now()
	payload := b[3:]
	if int(binary.LittleEndian.Uint16(b[1:3])) != len(b) {
		return cc1200ErrCmdMalform
	}
	switch b[0] {
	case cc1200CmdTXStart:
		on := payload[0] != 0
		if on == f.tx {
			return cc1200ErrNOP
		}
		f.tx = on
		if on {
			f.starts++
			f.drained, f.onAir = now, now
		} else {
			f.stops++
			f.clipped += max(0, f.onAir.Sub(now))
		}
	case cc1200CmdTXData:
		f.sizes = append(f.sizes, len(payload))
		if len(payload) != fakeHATBlock {
			return cc1200ErrCmdMalform
		}
		if !f.tx {
			return cc1200ErrNOP
		}
		if f.drained.Sub(now) > (fakeHATBlocks-1)*m17.FrameTime {
			f.sizes = f.sizes[:len(f.sizes)-1] // it will be sent again
			return cc1200ErrBuffFull
		}
		if f.drained.Before(now) {
			f.drained = now
		}
		if n := len(bytes.TrimRight(payload, "\x00")); n > 0 {
			f.onAir = f.drained.Add(time.Duration(n) * time.Second / samplesPerSecond)
		}
		f.drained = f.drained.Add(m17.FrameTime)
		f.samples = append(f.samples, payload...)
	}
	return cc1200ErrOK
}

func newFakeCC1200(t *testing.T) (*CC1200, *fakeHAT) {
	t.Helper()
	replies := make(chan commandV2, 1)
	hat := &fakeHAT{replies: replies}
	m := &CC1200{
		modem:      hat,
		txMod:      NewBasebandModulator(),
		cmdSource:  replies,
		lastTXData: time.Now(),
	}
	m.initTX()
	t.Cleanup(func() {
		m.txTimer.Stop()
		m.txStallTimer.Stop()
	})
	return m, hat
}

// check reports whether the HAT got the whole of baseband, in blocks it
// accepts, with nothing but zeros after it, and whether each of the
// transmissions ended normally and late enough.
func (f *fakeHAT) check(t *testing.T, baseband []float64, transmissions int) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, n := range f.sizes {
		if n != fakeHATBlock {
			t.Errorf("TX-data command %d of %d has %d payload bytes, want %d", i+1, len(f.sizes), n, fakeHATBlock)
		}
	}
	want := make([]byte, len(baseband))
	for i, hz := range baseband {
		want[i] = byte(int8(hz * cc1200TXUnitsPerHz))
	}
	if len(f.samples) < len(want) {
		t.Errorf("modem got %d samples, want at least the modulator's %d", len(f.samples), len(want))
	} else {
		if !slices.Equal(f.samples[:len(want)], want) {
			t.Errorf("modem got different samples from the modulator's")
		}
		pad := f.samples[len(want):]
		if len(pad) >= fakeHATBlock {
			t.Errorf("%d samples of padding, want less than a block", len(pad))
		}
		if len(bytes.Trim(pad, "\x00")) != 0 {
			t.Errorf("padding is not all zeros")
		}
	}
	if f.starts != transmissions || f.stops != transmissions || f.tx {
		t.Errorf("%d TX starts and %d stops, on now: %v; want %d, %d, false", f.starts, f.stops, f.tx, transmissions, transmissions)
	}
	if f.clipped > 0 {
		t.Errorf("TX stopped %v before the last symbols were on the air", f.clipped)
	}
}

// sendPaced transmits frames at the rate they arrive from a live stream.
func sendPaced(t *testing.T, m *CC1200, frames []m17.StreamDatagram) {
	t.Helper()
	for i, sd := range frames {
		if i > 0 {
			time.Sleep(m17.FrameTime)
		}
		if err := m.TransmitVoiceStream(sd); err != nil {
			t.Errorf("TransmitVoiceStream, frame %d: %v", i, err)
		}
	}
}

func TestCC1200TransmitVoiceStream(t *testing.T) {
	sds := testStream(t, 8)
	want, err := StreamBaseband(sds)
	if err != nil {
		t.Fatal(err)
	}
	m, hat := newFakeCC1200(t)
	sendPaced(t, m, sds)
	hat.check(t, want, 1)
}

// When one stream takes over from another, the new one's preamble follows the
// old one's EOT and filter tail with no gap: padding there would add to what
// the modem has buffered when endTXWait starts.
func TestCC1200TransmitHandover(t *testing.T) {
	a := testStream(t, 3)
	a[2].LastFrame = false
	a[2].FrameNumber &= 0x7fff
	b := testStream(t, 4)
	for i := range b {
		b[i].StreamID = 0x5678
	}
	sds := append(a, b...)
	want, err := StreamBaseband(sds)
	if err != nil {
		t.Fatal(err)
	}
	m, hat := newFakeCC1200(t)
	sendPaced(t, m, sds)
	hat.check(t, want, 1)
}

func TestCC1200TransmitPacket(t *testing.T) {
	// One long enough to fill the modem's buffer, too.
	long, err := m17.NewPacket("N1ADJ", "N0CALL", m17.PacketTypeSMS, append(bytes.Repeat([]byte("x"), 400), 0))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		p    *m17.Packet
	}{{"short", testPacket(t)}, {"long", long}} {
		t.Run(c.name, func(t *testing.T) {
			want, err := PacketBaseband(*c.p)
			if err != nil {
				t.Fatal(err)
			}
			m, hat := newFakeCC1200(t)
			if err := m.TransmitPacket(*c.p); err != nil {
				t.Errorf("TransmitPacket: %v", err)
			}
			hat.check(t, want, 1)
		})
	}
}

// Samples held back by a transmission that was cut off, here after a
// handover, don't go out at the start of the next one.
func TestCC1200TransmitAfterCutOff(t *testing.T) {
	a := testStream(t, 2)
	a[1].LastFrame = false
	a[1].FrameNumber &= 0x7fff
	a[1].StreamID = 0x5678 // takes over from the first frame's
	m, hat := newFakeCC1200(t)
	sendPaced(t, m, a)
	m.stopTX() // as the TX timeout does
	m.Start()
	m.txMod.Reset() // only the held-back samples are of interest
	hat.mu.Lock()
	hat.samples, hat.clipped = nil, 0
	hat.mu.Unlock()

	p := testPacket(t)
	want, err := PacketBaseband(*p)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.TransmitPacket(*p); err != nil {
		t.Errorf("TransmitPacket: %v", err)
	}
	hat.check(t, want, 2)
}

// lockedLog is a log destination that timer goroutines can write to.
type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func captureLog(t *testing.T) *lockedLog {
	t.Helper()
	l := &lockedLog{}
	log.SetOutput(l)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return l
}

// waitTXStops waits for the HAT to have been told to stop transmitting n
// times, and fails if it isn't within d.
func (f *fakeHAT) waitTXStops(t *testing.T, n int, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		f.mu.Lock()
		stops := f.stops
		f.mu.Unlock()
		if stops >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("TX stopped %d times after %v, want %d", stops, d, n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A reflector stream whose frames stop without a last frame must end with an
// EOT once txStallCC1200 has passed, and stay on until the EOT is on the air,
// not run on until the safety timeout switches TX off with nothing to tell
// receivers that the call has ended.
func TestCC1200StalledStreamEndsWithEOT(t *testing.T) {
	logged := captureLog(t)
	sds := testStream(t, 5)
	bursts, err := streamBursts(sds[:3])
	if err != nil {
		t.Fatal(err)
	}
	want := modulateBursts(append(bursts, m17.AppendEOT(nil)))

	m, hat := newFakeCC1200(t)
	sendPaced(t, m, sds[:3])
	start := time.Now()
	hat.waitTXStops(t, 1, txStallCC1200+fakeHATBlocks*m17.FrameTime+time.Second)
	if took := time.Since(start); took < txStallCC1200 {
		t.Errorf("stream ended %v after its last frame, before txStallCC1200 (%v)", took, txStallCC1200)
	}
	hat.check(t, want, 1)
	if !strings.Contains(logged.String(), "stream 1234 from N0CALL (local) stopped after frame 0002") {
		t.Errorf("no log of the stall in:\n%s", logged)
	}

	// The safety timeout must not fire as well: the stall was handled.
	time.Sleep(txTimeout)
	if strings.Contains(logged.String(), "TX timeout") {
		t.Errorf("safety timeout fired after the stalled stream was ended:\n%s", logged)
	}

	// Frames that come after all make a fresh transmission: preamble, LSF
	// and frames, ended by the last one.
	m.txMod.Reset()
	rest, err := StreamBaseband(sds[3:])
	if err != nil {
		t.Fatal(err)
	}
	hat.mu.Lock()
	hat.samples = nil
	hat.mu.Unlock()
	sendPaced(t, m, sds[3:])
	hat.check(t, rest, 2)
}

// A frame that comes late, but within txStallCC1200, continues the stream.
func TestCC1200LateFrameContinuesStream(t *testing.T) {
	logged := captureLog(t)
	sds := testStream(t, 3)
	want, err := StreamBaseband(sds)
	if err != nil {
		t.Fatal(err)
	}
	m, hat := newFakeCC1200(t)
	sendPaced(t, m, sds[:1])
	time.Sleep(txStallCC1200 * 3 / 4)
	sendPaced(t, m, sds[1:])
	hat.check(t, want, 1)
	time.Sleep(txStallCC1200)
	if s := logged.String(); strings.Contains(s, "stopped after frame") || strings.Contains(s, "TX timeout") {
		t.Errorf("stream ended early:\n%s", s)
	}
}
