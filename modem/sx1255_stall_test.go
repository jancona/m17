package modem

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jancona/m17"
)

// fakeSX1255Regs is a register file in place of the chip: a write reads back,
// the receiver is configured and both PLLs are locked.
type fakeSX1255Regs struct {
	mu   sync.Mutex
	regs [32]byte
}

func newFakeSX1255Regs() *fakeSX1255Regs {
	f := &fakeSX1255Regs{}
	f.regs[regPLLStatusSX1255] = 0x03
	for _, r := range chipRegsSX1255 {
		f.regs[r.addr] = r.want
	}
	return f
}

func (f *fakeSX1255Regs) writeReg(addr, val byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.regs[addr] = val
	return nil
}

func (f *fakeSX1255Regs) readReg(addr byte) (byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.regs[addr], nil
}

func (f *fakeSX1255Regs) writeRegNow(addr, val byte) error   { return f.writeReg(addr, val) }
func (f *fakeSX1255Regs) readRegNow(addr byte) (byte, error) { return f.readReg(addr) }
func (f *fakeSX1255Regs) close() error                       { return nil }

// fakePlayback records what is done to the playback device. A write is
// recorded as its length in samples.
type fakePlayback struct {
	mu   sync.Mutex
	ops  []string
	errs []error // what the next writes return, in turn
}

func (p *fakePlayback) add(op string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ops = append(p.ops, op)
}

func (p *fakePlayback) Write(_ []byte, frames int) error {
	p.add(fmt.Sprintf("write %d", frames))
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.errs) == 0 {
		return nil
	}
	err := p.errs[0]
	p.errs = p.errs[1:]
	return err
}

// failWrites makes the next writes return errs, in turn.
func (p *fakePlayback) failWrites(errs ...error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.errs = errs
}
func (p *fakePlayback) Drain() error   { p.add("drain"); return nil }
func (p *fakePlayback) Drop() error    { p.add("drop"); return nil }
func (p *fakePlayback) Prepare() error { p.add("prepare"); return nil }
func (p *fakePlayback) Close()         {}

// take returns the operations so far and forgets them.
func (p *fakePlayback) take() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	ops := p.ops
	p.ops = nil
	return ops
}

// syncBuffer is a log destination that the timers' goroutines can write to.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func testTXSX1255(t *testing.T) (*SX1255, *fakePlayback, *syncBuffer) {
	t.Helper()
	logged := &syncBuffer{}
	log.SetOutput(logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	pb := &fakePlayback{}
	m := &SX1255{spi: newFakeSX1255Regs(), playDev: pb, duplex: true}
	m.txCond = sync.NewCond(&m.txMutex)
	m.initTX()
	t.Cleanup(func() {
		m.txTimer.Stop()
		m.txStallTimer.Stop()
	})
	return m, pb, logged
}

// waitIdle waits for the transmitter to switch off, and fails if it doesn't
// within d.
func waitIdle(t *testing.T, m *SX1255, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		m.txMutex.Lock()
		idle := m.txState == txIdleSX1255
		m.txMutex.Unlock()
		if idle {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("still transmitting after %v", d)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The samples of one 40 ms burst at 125 kSa/s.
const burstSamplesSX1255 = sampleRateSX1255 * 40 / 1000

// eotWrite is how an EOT burst is recorded: its symbols and the 8 of the
// filter's tail that follow it (see BasebandModulator.Modulate), at 4800 a
// second, as samples, give or take the resampler's rounding.
func eotWrite(ops []string, i int) bool {
	var n int
	if i >= len(ops) {
		return false
	}
	if _, err := fmt.Sscanf(ops[i], "write %d", &n); err != nil {
		return false
	}
	want := (len(m17.AppendEOT(nil)) + 8) * sampleRateSX1255 / 4800
	return n >= want-1 && n <= want+1
}

// A reflector stream whose frames stop without a last frame must end with an
// EOT once txStallSX1255 has passed, not run on until the safety timeout
// switches the PA off with nothing to tell receivers the call has ended.
func TestSX1255StalledStreamEndsWithEOT(t *testing.T) {
	m, pb, logged := testTXSX1255(t)
	stream := testStream(t, 5)
	for _, sd := range stream[:3] {
		if err := m.TransmitVoiceStream(sd); err != nil {
			t.Fatal(err)
		}
	}
	pb.take()
	start := time.Now()

	waitIdle(t, m, txStallSX1255+txTailSX1255+200*time.Millisecond)
	if took := time.Since(start); took < txStallSX1255 {
		t.Errorf("stream ended %v after its last frame, before txStallSX1255 (%v)", took, txStallSX1255)
	}
	ops := pb.take()
	if len(ops) != 4 || !slices.Equal(ops[:2], []string{"drop", "prepare"}) || !eotWrite(ops, 2) || ops[3] != "drain" {
		t.Errorf("after the stall: %q, want the device restarted, an EOT written and drained", ops)
	}
	if !strings.Contains(logged.String(), "stream 1234 from N0CALL (local) stopped after frame 0002") {
		t.Errorf("no log of the stall in:\n%s", logged)
	}

	// The safety timeout must not fire as well: the stall was handled.
	time.Sleep(txTimeoutSX1255)
	if strings.Contains(logged.String(), "TX timeout") {
		t.Errorf("safety timeout fired after the stalled stream was ended:\n%s", logged)
	}

	// A frame that comes after all starts a fresh transmission: preamble,
	// LSF and the frame, written together.
	if err := m.TransmitVoiceStream(stream[3]); err != nil {
		t.Fatal(err)
	}
	ops = pb.take()
	want := []string{"drop", "prepare", fmt.Sprintf("write %d", 3*burstSamplesSX1255)}
	if !slices.Equal(ops, want) {
		t.Errorf("late frame: %q, want %q", ops, want)
	}
	if err := m.TransmitVoiceStream(stream[4]); err != nil {
		t.Fatal(err)
	}
}

// A frame that comes late, but within txStallSX1255, continues the stream.
func TestSX1255LateFrameContinuesStream(t *testing.T) {
	m, pb, logged := testTXSX1255(t)
	stream := testStream(t, 3)
	if err := m.TransmitVoiceStream(stream[0]); err != nil {
		t.Fatal(err)
	}
	time.Sleep(txStallSX1255 * 3 / 4)
	for _, sd := range stream[1:] {
		if err := m.TransmitVoiceStream(sd); err != nil {
			t.Fatal(err)
		}
	}
	waitIdle(t, m, time.Second)
	ops := pb.take()
	burst := fmt.Sprintf("write %d", burstSamplesSX1255)
	want := []string{"drop", "prepare", fmt.Sprintf("write %d", 3*burstSamplesSX1255),
		burst, // frame 1
		burst, // last frame
	}
	if len(ops) != len(want)+2 || !slices.Equal(ops[:len(want)], want) || !eotWrite(ops, len(want)) || ops[len(want)+1] != "drain" {
		t.Errorf("got %q, want %q, an EOT and a drain", ops, want)
	}
	time.Sleep(txStallSX1255)
	if s := logged.String(); strings.Contains(s, "stopped after frame") || strings.Contains(s, "TX timeout") {
		t.Errorf("stream ended early:\n%s", s)
	}
}
