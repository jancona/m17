package modem

import (
	"errors"
	"log"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jancona/m17"
)

// resettableRegs is a fake chip that can be reset, or stop answering.
type resettableRegs struct {
	*fakeSX1255Regs
	dead  atomic.Bool
	reads atomic.Int32
}

func newResettableRegs() *resettableRegs {
	return &resettableRegs{fakeSX1255Regs: newFakeSX1255Regs()}
}

func (f *resettableRegs) readReg(addr byte) (byte, error) {
	f.reads.Add(1)
	if f.dead.Load() {
		return 0, errors.New("no answer")
	}
	return f.fakeSX1255Regs.readReg(addr)
}

// reset puts the registers back to those seen on a chip that had been reset.
func (f *resettableRegs) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.regs = [32]byte{
		regControlSX1255:   0x01,
		regRXFreqMSBSX1255: 0xC0, regRXFreqMidSX1255: 0xE3, regRXFreqLSBSX1255: 0x8E,
		regTXFreqMSBSX1255: 0xC0, regTXFreqMidSX1255: 0xE3, regTXFreqLSBSX1255: 0x8E,
		regVersionSX1255:   expectedVersionSX1255,
		regPLLStatusSX1255: 0x03,
	}
}

func (f *resettableRegs) get(addr byte) byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.regs[addr]
}

// configure stands in for SX1255.bringUp, which is a stub but on Linux.
func (f *resettableRegs) configure() error {
	if f.dead.Load() {
		return errors.New("no answer")
	}
	for _, r := range chipRegsSX1255 {
		f.writeReg(r.addr, r.want)
	}
	return nil
}

// fakeCapture is a capture device clocked by regs: four times too fast if
// they are at their power-on values.
type fakeCapture struct {
	regs *resettableRegs
	stop atomic.Bool

	mu       sync.Mutex
	restarts int
	errs     []error // what the next reads return, in turn
}

func (c *fakeCapture) Read([]byte) error {
	if c.stop.Load() {
		runtime.Goexit() // captureLoop has no other end
	}
	c.mu.Lock()
	if len(c.errs) > 0 {
		err := c.errs[0]
		c.errs = c.errs[1:]
		c.mu.Unlock()
		return err
	}
	c.mu.Unlock()
	took := captureReadFramesSX1255 * time.Second / sampleRateSX1255
	if c.regs.get(regI2SRate1SX1255) != i2sRate1SX1255 {
		took /= 4
	}
	time.Sleep(took)
	return nil
}
func (c *fakeCapture) Drop() error { return nil }
func (c *fakeCapture) Prepare() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.restarts++
	return nil
}
func (c *fakeCapture) Close() {}

func (c *fakeCapture) restarted() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.restarts
}

func (c *fakeCapture) fail(errs ...error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.errs = errs
}

// watched is a modem on fakes with its watcher and capture loop running.
type watched struct {
	m      *SX1255
	regs   *resettableRegs
	capt   *fakeCapture
	pb     *fakePlayback
	log    *syncBuffer
	tries  atomic.Int32
	finish func()
}

// startWatched must be called in a synctest bubble; finish must be called
// before it ends. A nil bringUp stands for regs.configure.
func startWatched(t *testing.T, bringUp func(w *watched) error) *watched {
	t.Helper()
	w := &watched{regs: newResettableRegs(), log: &syncBuffer{}, pb: &fakePlayback{}}
	log.SetOutput(w.log)
	w.capt = &fakeCapture{regs: w.regs}
	m := &SX1255{spi: w.regs, playDev: w.pb, duplex: true,
		rxSamples: newRXQueue[byte]("SX1255", sampleRateSX1255*bytesPerIQSX1255, 500*time.Millisecond)}
	w.m = m
	m.txCond = sync.NewCond(&m.txMutex)
	m.watch.init()
	m.initTX()
	if bringUp == nil {
		bringUp = func(w *watched) error { return w.regs.configure() }
	}
	go m.watchChip(func() error { w.tries.Add(1); return bringUp(w) })
	go m.captureLoop(w.capt)
	w.finish = func() {
		m.watch.stop()
		w.capt.stop.Store(true)
		m.txTimer.Stop()
		m.txStallTimer.Stop()
		time.Sleep(2 * captureBackoffMaxSX1255) // until they have ended
		log.SetOutput(os.Stderr)
	}
	return w
}

// queued returns how many samples captureLoop has passed on since last asked.
func (w *watched) queued() int {
	q := w.m.rxSamples
	q.mu.Lock()
	defer q.mu.Unlock()
	n := len(q.waiting) / bytesPerIQSX1255
	q.waiting = nil
	return n
}

// A reset that shows only in the sample rate.
func TestSX1255ResetFoundByRate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := startWatched(t, nil)
		defer w.finish()
		time.Sleep(3 * time.Second)
		if n := w.regs.reads.Load(); n != 0 {
			t.Errorf("%d register reads with nothing wrong, want none", n)
		}

		w.regs.reset()
		time.Sleep(2 * time.Second)
		if n := w.tries.Load(); n != 1 {
			t.Fatalf("configured %d times, want once", n)
		}
		if n := w.capt.restarted(); n != 1 {
			t.Errorf("capture restarted %d times, want once", n)
		}
		if !w.m.watch.restartPlayback.Load() {
			t.Error("playback is not due to be restarted")
		}
		w.queued()
		time.Sleep(200 * time.Millisecond)
		if w.queued() == 0 {
			t.Error("no samples received after the recovery")
		}
		s := w.log.String()
		if n := strings.Count(s, "[WARN]"); n != 1 {
			t.Errorf("%d warnings, want 1:\n%s", n, s)
		}
		if !strings.Contains(s, "register 0x00 is 0x01, not 0x03, register 0x12 is 0x00, not 0x22, register 0x13 is 0x00, not 0x2C") ||
			!strings.Contains(s, "[INFO] SX1255 configured again after 1 attempt\n") {
			t.Errorf("log:\n%s", s)
		}
	})
}

// A capture error has the chip checked at once, and left alone if it is right.
func TestSX1255CheckedAfterCaptureError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := startWatched(t, nil)
		defer w.finish()
		time.Sleep(time.Second)
		w.capt.fail(syscall.EPIPE)
		time.Sleep(time.Second)
		if n := w.regs.reads.Load(); n != int32(len(chipRegsSX1255)) {
			t.Errorf("%d register reads after an overrun, want one of each", n)
		}
		if w.tries.Load() != 0 {
			t.Error("configured a chip that was not reset")
		}

		w.regs.reset()
		w.capt.fail(syscall.EPIPE)
		time.Sleep(50 * time.Millisecond) // too short to measure the rate
		if n := w.tries.Load(); n != 1 {
			t.Errorf("configured %d times, want once", n)
		}
	})
}

// A chip that doesn't answer is tried less and less often, with little logged,
// and nothing is received or sent meanwhile.
func TestSX1255DeadChipBacksOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := startWatched(t, nil)
		defer w.finish()
		w.regs.reset()
		w.regs.dead.Store(true)
		time.Sleep(time.Second)
		w.queued()
		w.pb.take()
		for _, sd := range testStream(t, 3) {
			if err := w.m.TransmitVoiceStream(sd); err != nil {
				t.Errorf("voice frame: %v, want it dropped", err)
			}
		}
		if err := w.m.TransmitPacket(m17.Packet{}); !errors.Is(err, errChipLostSX1255) {
			t.Errorf("packet: %v, want %v", err, errChipLostSX1255)
		}
		if ops := w.pb.take(); len(ops) != 0 {
			t.Errorf("playback used with the chip lost: %q", ops)
		}

		time.Sleep(10 * time.Minute)
		// 2, 4, 8, 16, 32 and then 60 s apart
		if n := w.tries.Load(); n < 10 || n > 20 {
			t.Errorf("%d attempts in 10 minutes, want about 14", n)
		}
		if n := w.queued(); n != 0 {
			t.Errorf("%d samples of a chip that was reset were passed on", n)
		}
		s := w.log.String()
		if warn, errs := strings.Count(s, "[WARN]"), strings.Count(s, "[ERROR]"); warn != 1 || errs > 5 {
			t.Errorf("%d warnings and %d errors in 10 minutes, want 1 and at most 5:\n%s", warn, errs, s)
		}

		w.regs.dead.Store(false)
		time.Sleep(chipRetryMaxSX1255 + time.Second)
		if w.queued() == 0 {
			t.Error("no samples received once the chip answered again")
		}
	})
}

// A chip that is reset over and over is not configured without a pause.
func TestSX1255RepeatedResetsBackOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := startWatched(t, nil)
		defer w.finish()
		for range 600 {
			w.regs.reset()
			time.Sleep(time.Second)
		}
		if n := w.tries.Load(); n < 10 || n > 20 {
			t.Errorf("%d attempts in 10 minutes, want about 14", n)
		}
	})
}

// A reset while idle, not noticed yet: TX must not go on at the power-on
// frequency.
func TestSX1255NoTXAfterReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := startWatched(t, nil)
		defer w.finish()
		w.regs.reset()
		if err := w.m.setTX(true); !errors.Is(err, errChipLostSX1255) {
			t.Fatalf("setTX: %v, want %v", err, errChipLostSX1255)
		}
		time.Sleep(50 * time.Millisecond)
		if n := w.tries.Load(); n != 1 {
			t.Errorf("configured %d times, want once: trying to transmit asks for a check", n)
		}
		if err := w.m.setTX(true); err != nil {
			t.Errorf("setTX after the recovery: %v", err)
		}
	})
}

// The transmitting goroutine restarts playback, before its next write.
func TestSX1255PlaybackRestartedAfterReset(t *testing.T) {
	m, pb, _ := testTXSX1255(t)
	m.watch.restartPlayback.Store(true)
	for range 2 {
		if err := m.sx1255WriteIQ(make([]complex128, 10), func() string { return "a test" }); err != nil {
			t.Fatal(err)
		}
	}
	if ops, want := pb.take(), []string{"drop", "prepare", "write 10", "write 10"}; !slices.Equal(ops, want) {
		t.Errorf("%q, want %q", ops, want)
	}
}

// TX on and off and the AGC's gain changes wait for a recovery under way, and
// a modem that was closed is not configured. In real time: a goroutine that
// waits for a mutex holds up a synctest bubble.
func TestSX1255RecoveryExcludesOthers(t *testing.T) {
	m, _, _ := testTXSX1255(t)
	regs := newResettableRegs()
	m.spi = regs
	m.watch.init()
	if err := m.setTX(true); err != nil {
		t.Fatal(err)
	}
	var busy atomic.Bool
	started := make(chan struct{})
	bringUp := func() error {
		busy.Store(true)
		close(started)
		time.Sleep(200 * time.Millisecond)
		busy.Store(false)
		return regs.configure()
	}
	recovered := make(chan error)
	go func() { recovered <- m.recoverChip(bringUp) }()
	<-started
	if err := m.setAGCGain(agcGain{12, 24}); err != nil {
		t.Error(err)
	}
	if busy.Load() {
		t.Error("the AGC changed the gain during a recovery")
	}
	if err := <-recovered; err != nil {
		t.Error(err)
	}

	started = make(chan struct{})
	go func() { recovered <- m.recoverChip(bringUp) }()
	<-started
	if err := m.setTX(false); err != nil {
		t.Error(err)
	}
	if busy.Load() {
		t.Error("TX switched off during a recovery")
	}
	if err := <-recovered; err != nil {
		t.Error(err)
	}

	m.watch.stop()
	if err := m.recoverChip(func() error { t.Error("configured after stop"); return nil }); err != nil {
		t.Error(err)
	}
}

func TestCaptureRate(t *testing.T) {
	read := func(r *captureRate, now *time.Time, n int, took time.Duration) (fast int) {
		for range n {
			*now = now.Add(took)
			if r.tooFast(captureReadFramesSX1255, *now) {
				fast++
			}
		}
		return fast
	}
	// How long a read takes at the right rate, and how many make up d
	const took = captureReadFramesSX1255 * time.Second / sampleRateSX1255
	reads := func(d time.Duration) int { return int(d / took) }
	now := time.Now()
	var r captureRate
	if n := read(&r, &now, reads(10*time.Second), took); n != 0 {
		t.Errorf("too fast %d times at the right rate", n)
	}
	// Held up for the length of the capture buffer, then catching up
	const buffer = captureBufferSizeSX1255 * time.Second / sampleRateSX1255
	for range 20 {
		now = now.Add(buffer)
		if n := read(&r, &now, reads(buffer), 0) + read(&r, &now, reads(400*time.Millisecond), took); n != 0 {
			t.Error("too fast after a delay")
		}
	}
	if n := read(&r, &now, reads(4*time.Second), took/4); n < 6 || n > 8 {
		t.Errorf("too fast %d times in 4 s of signal at 4 times the rate, want about 7", n)
	}
}
