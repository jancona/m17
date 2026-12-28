package modem

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jancona/m17"
	"gopkg.in/ini.v1"
)

func TestDCOffset(t *testing.T) {
	cfg, err := ini.Load([]byte("[Modem]\nTXDCOffset=-5\nRXDCOffset=127\n[Bad]\nTXDCOffset=200\n"))
	if err != nil {
		t.Fatal(err)
	}
	tx, err := dcOffset(cfg.Section("Modem"), "TXDCOffset")
	if err != nil || tx != -5 {
		t.Errorf("TXDCOffset=-5: got %d, %v", tx, err)
	}
	rx, err := dcOffset(cfg.Section("Modem"), "RXDCOffset")
	if err != nil || rx != 127 {
		t.Errorf("RXDCOffset=127: got %d, %v", rx, err)
	}
	if v, err := dcOffset(cfg.Section("Modem"), "Unset"); err != nil || v != 0 {
		t.Errorf("unset: got %d, %v, want 0", v, err)
	}
	if _, err := dcOffset(cfg.Section("Bad"), "TXDCOffset"); err == nil {
		t.Error("TXDCOffset=200: no error")
	}
	for v, want := range map[int8]byte{-128: 0, -5: 123, 0: 128, 127: 255} {
		if got := dcOffsetByte(v); got != want {
			t.Errorf("dcOffsetByte(%d) = %d, want %d", v, got, want)
		}
	}
}

// TestWaitTXDone: TransmitPacket must not return until the modem reports
// its buffer empty again, and must not wait for ever if it never does.
func TestWaitTXDone(t *testing.T) {
	m := &MMDVM{sendCmds: make(chan []byte, 10)}
	m.setSpace(31) // idle: buffer empty
	m.setSpace(28) // a packet written
	go func() {
		time.Sleep(300 * time.Millisecond)
		m.setSpace(31) // the modem has sent it
	}()
	start := time.Now()
	m.waitTXDone(2 * time.Second)
	if d := time.Since(start); d < 300*time.Millisecond+packetEndMarginMMDVM || d > time.Second {
		t.Errorf("returned after %v, want about %v", d, 300*time.Millisecond+packetEndMarginMMDVM)
	}

	m.setSpace(28) // and one that never drains
	start = time.Now()
	m.waitTXDone(200 * time.Millisecond)
	if d := time.Since(start); d < 200*time.Millisecond || d > 500*time.Millisecond {
		t.Errorf("stuck buffer: returned after %v, want the 200 ms limit", d)
	}

	old := &MMDVM{sendCmds: make(chan []byte, 10)} // never reports space
	start = time.Now()
	old.waitTXDone(2 * time.Second)
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Errorf("no space reports: waited %v, want an immediate return", d)
	}
}

// fakeModemPort is a non-blocking serial port: Read returns queued bytes, or
// 0 when there are none. onWrite can queue a reply when a command is written.
type fakeModemPort struct {
	mu      sync.Mutex
	in      []byte
	onWrite func(cmd []byte)
	readErr error // returned by Read once in is drained
	reads   int
	closed  bool
}

func (p *fakeModemPort) Read(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reads++
	n := copy(b, p.in)
	p.in = p.in[n:]
	if n == 0 && p.readErr != nil {
		return 0, p.readErr
	}
	return n, nil
}

func (p *fakeModemPort) Write(b []byte) (int, error) {
	if p.onWrite != nil {
		p.onWrite(b)
	}
	return len(b), nil
}

func (p *fakeModemPort) Close() error {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	return nil
}

// fail makes every further Read, once the queued input is drained, return
// err, as the real port does once the modem is unplugged.
func (p *fakeModemPort) fail(err error) {
	p.mu.Lock()
	p.readErr = err
	p.mu.Unlock()
}

// answerHandshake replies to the commands the driver sends when it sets
// the modem up, so that open() succeeds against the fake.
func (p *fakeModemPort) answerHandshake() {
	p.onWrite = func(cmd []byte) {
		switch cmd[2] {
		case mmdvmGetVersion:
			p.queue(modemMsg(mmdvmGetVersion, append([]byte{1}, "MMDVM_HS_Dual_Hat-v1.6.1 20251011 14.7456MHz dual ADF7021"...)))
		case mmdvmGetStatus:
			// not answered: modemReceive keeps polling
		default:
			p.queue(modemMsg(mmdvmACK, []byte{cmd[2]}))
		}
	}
}

func (p *fakeModemPort) queue(msg []byte) {
	p.mu.Lock()
	p.in = append(p.in, msg...)
	p.mu.Unlock()
}

func modemMsg(typ byte, payload []byte) []byte {
	return append([]byte{mmdvmFrameStart, byte(3 + len(payload)), typ}, payload...)
}

// streamFrames queues n M17 voice frames, as the modem sends while its
// receiver hears a transmission.
func streamFrames(p *fakeModemPort, n int) {
	for range n {
		p.queue(modemMsg(mmdvmM17Stream, append([]byte{0xFF, 0x5D}, make([]byte, 49)...)))
	}
}

// TestStartupWhileReceiving: a hotspot started while its receiver hears M17
// traffic must still find the version reply and the ACK behind the frames.
func TestStartupWhileReceiving(t *testing.T) {
	p := &fakeModemPort{}
	streamFrames(p, 60) // 2.4 s of a voice stream already queued
	p.onWrite = func(cmd []byte) {
		streamFrames(p, 5)
		switch cmd[2] {
		case mmdvmGetVersion:
			p.queue(modemMsg(mmdvmGetVersion, append([]byte{1}, "MMDVM_HS_Dual_Hat-v1.6.1 20251011 14.7456MHz dual ADF7021"...)))
		default:
			p.queue(modemMsg(mmdvmACK, []byte{cmd[2]}))
		}
		streamFrames(p, 5)
	}
	m := &MMDVM{port: p, sendCmds: make(chan []byte, 10)}
	if err := m.readVersion(); err != nil {
		t.Fatalf("readVersion: %v", err)
	}
	if m.protocolVersion != 1 || m.hwType != mmdvmHWTypeMMDVM_HS_DUAL_HAT {
		t.Errorf("protocol %d, hardware %d; want 1, MMDVM_HS_Dual_Hat", m.protocolVersion, m.hwType)
	}
	streamFrames(p, 60)
	if err := m.setFrequency(444175000, 434175000, 0); err != nil {
		t.Errorf("setFrequency behind received frames: %v", err)
	}
}

// TestStreamLSF: the MMDVM driver sends a preamble and LSF before the first
// frame it transmits of a stream, whatever its frame number, and ends a
// stream that another one takes over from with an EOT.
func TestStreamLSF(t *testing.T) {
	m := &MMDVM{sendCmds: make(chan []byte, 32), sleep: time.Sleep}
	a, err := m17.NewLSF("@ALL", "W2JJT", m17.LSFTypeStream, m17.LSFDataTypeVoice, 0)
	if err != nil {
		t.Fatal(err)
	}
	b, err := m17.NewLSF("@ALL", "AA5RL", m17.LSFTypeStream, m17.LSFDataTypeVoice, 0)
	if err != nil {
		t.Fatal(err)
	}
	send := func(sid, fn uint16, lsf *m17.LSF) {
		if err := m.TransmitVoiceStream(m17.NewStreamDatagram(sid, fn, lsf, make([]byte, 16))); err != nil {
			t.Fatal(err)
		}
	}
	sent := func() string {
		var s string
		for len(m.sendCmds) > 0 {
			cmd := <-m.sendCmds
			switch {
			case cmd[2] == mmdvmM17LinkSetup && cmd[4] == 0x77 && cmd[4+m17.BytesPerFrame-1] == 0x77:
				s += "P"
			case cmd[2] == mmdvmM17LinkSetup:
				s += "L"
			case cmd[2] == mmdvmM17Stream:
				s += "s"
			case cmd[2] == mmdvmM17EOT:
				s += "E"
			default:
				s += "?"
			}
		}
		return s
	}

	send(0xa, 14, &a) // joined late: not frame 0
	send(0xa, 15, &a)
	if got := sent(); got != "PLss" {
		t.Errorf("late join sent %q, want PLss", got)
	}
	send(0xb, 0, &b) // takes over while 0xa is on the air
	send(0xb, 1|0x8000, &b)
	if got := sent(); got != "EPLssE" {
		t.Errorf("takeover sent %q, want EPLssE", got)
	}
	send(0xc, 0, &a) // after a stream ended: no EOT
	if got := sent(); got != "PLs" {
		t.Errorf("new stream sent %q, want PLs", got)
	}
}

// TestPreambleBytes: 0x77 bytes are the LSF preamble's +3, -3 symbols.
func TestPreambleBytes(t *testing.T) {
	want := m17.AppendPreamble(nil, m17.LSFPreamble)[:8]
	got := m17.AppendSyncwordSymbols(nil, 0x7777)
	if !slices.Equal(got, want) {
		t.Errorf("0x77 bytes give symbols %v, want %v", got, want)
	}
}

// TestSendAfterClose: a reflector frame that reaches the transmit path
// after Close() is dropped rather than panicking with a send on a closed
// channel, and modemSend stops without writing anything to the closing
// port.
func TestSendAfterClose(t *testing.T) {
	var mu sync.Mutex
	var writes [][]byte
	p := &fakeModemPort{}
	p.onWrite = func(b []byte) {
		mu.Lock()
		writes = append(writes, b)
		mu.Unlock()
	}
	m := &MMDVM{port: p, sendCmds: make(chan []byte, 10), space: 10}
	done := make(chan struct{})
	go func() { m.modemSend(); close(done) }()

	m.writeEOT()
	deadline := time.Now().Add(time.Second)
	for len(m.sendCmds) > 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	mu.Lock()
	sent := len(writes)
	mu.Unlock()

	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	m.writeEOT() // panicked before the fix
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("modemSend still running a second after Close()")
	}
	mu.Lock()
	defer mu.Unlock()
	if sent != 1 || len(writes) != 1 {
		t.Errorf("wrote %d frames before Close() and %d in all, want 1 and 1", sent, len(writes))
	}
	for _, w := range writes {
		if w == nil {
			t.Error("modemSend wrote a nil frame")
		}
	}
}
