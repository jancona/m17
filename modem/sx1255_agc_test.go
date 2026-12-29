package modem

import (
	"bytes"
	"encoding/binary"
	"errors"
	"log"
	"math"
	"math/rand"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jancona/m17"
	"gopkg.in/ini.v1"
)

func TestAGCSteps(t *testing.T) {
	pga := []agcGain{{0, 22}, {0, 20}, {0, 18}, {0, 16}, {0, 14}, {0, 12}, {0, 10}, {0, 8}, {0, 6}, {0, 4}, {0, 2}, {0, 0}}
	low := append([]agcGain{{48, 24}, {42, 24}, {36, 24}, {24, 24}, {12, 24}, {0, 24}}, pga...)
	for _, tc := range []struct {
		maxLNA, maxPGA uint8
		want           []agcGain
	}{
		// The PGA never goes below 24 dB, whatever is configured
		{48, 0, low},
		{48, 24, low},
		{48, 25, low},
		{48, 28, append([]agcGain{{48, 28}, {48, 26}}, low...)},
		{48, 30, append([]agcGain{{48, 30}, {48, 28}, {48, 26}}, low...)},
		{48, 40, append([]agcGain{{48, 30}, {48, 28}, {48, 26}}, low...)},
		// The configured LNA gain is the most the AGC uses
		{36, 24, low[2:]},
		{24, 28, append([]agcGain{{24, 28}, {24, 26}, {24, 24}, {12, 24}, {0, 24}}, pga...)},
		{30, 24, low[2:]}, // 30 is not an LNA gain: 24 and 36 are as near, ties go up
		{0, 0, low[5:]},
	} {
		if got := agcSteps(tc.maxLNA, tc.maxPGA); !slices.Equal(got, tc.want) {
			t.Errorf("agcSteps(%d, %d) = %v, want %v", tc.maxLNA, tc.maxPGA, got, tc.want)
		}
	}
}

// rawIQ packs n frames of I/Q, all with the same values, as read from ALSA.
func rawIQ(n int, i, q int32) []byte {
	buf := make([]byte, n*bytesPerIQSX1255)
	for k := 0; k < n; k++ {
		binary.LittleEndian.PutUint32(buf[k*8:], uint32(i))
		binary.LittleEndian.PutUint32(buf[k*8+4:], uint32(q))
	}
	return buf
}

func TestAGCMeter(t *testing.T) {
	var mt agcMeter
	start := time.Unix(1000, 0)
	read := time.Duration(agcReadFramesSX1255) * time.Second / sampleRateSX1255
	now := start.Add(read)
	// Windows are whole reads: six 8 ms reads are not enough, the seventh
	// completes the window
	for k := 0; k < 6; k++ {
		if _, ok := mt.add(rawIQ(agcReadFramesSX1255, 1000, -1000), now); ok {
			t.Fatalf("window complete after %d reads", k+1)
		}
		now = now.Add(read)
	}
	// Half scale, in Q and negative: -6 dBFS
	l, ok := mt.add(rawIQ(agcReadFramesSX1255, 10, math.MinInt32/2), now)
	if !ok {
		t.Fatal("window not complete after 7 reads")
	}
	if math.Abs(l.peakDB-(-6.02)) > 0.01 || !l.end.Equal(now) || !l.start.Equal(start) {
		t.Errorf("level = %+v, want -6.02 dBFS from %v to %v", l, start, now)
	}
	// The next window starts afresh; a strong read ends it at once, and the
	// most negative sample is full scale and must not overflow
	mt.add(rawIQ(agcReadFramesSX1255, 0, 0), now)
	l, ok = mt.add(rawIQ(agcReadFramesSX1255, math.MinInt32, 0), now.Add(read))
	if !ok || math.Abs(l.peakDB) > 0.001 || !l.start.Equal(now.Add(-read)) {
		t.Errorf("full-scale read: complete %v, level %+v, want 0 dBFS from %v", ok, l, now.Add(-read))
	}
	// At -6 dBFS the window goes on; just above, it ends
	if _, ok := mt.add(rawIQ(agcReadFramesSX1255, int32(agcHighPeak), 0), now); ok {
		t.Error("a read at -6 dBFS ended the window")
	}
	if l, ok := mt.add(rawIQ(agcReadFramesSX1255, int32(agcHighPeak)+1000, 0), now); !ok || math.Abs(l.peakDB-agcHighDBFS) > 0.01 {
		t.Errorf("a read just above -6 dBFS: complete %v, level %+v", ok, l)
	}
	if peakDBFS(0) > -150 {
		t.Errorf("silence = %.1f dBFS", peakDBFS(0))
	}
}

// agcRun drives an agcLoop as the modem does: it applies each change at once.
type agcRun struct {
	t   *testing.T
	a   *agcLoop
	now time.Time
}

func newAGCRun(t *testing.T, maxPGA uint8) *agcRun {
	// A release of 1 s, as on a handheld, keeps these tests short
	r := &agcRun{t: t, a: newAGCLoop(48, maxPGA, time.Second), now: time.Unix(1000, 0)}
	r.a.changed(0, r.now)
	r.wait(time.Second)
	return r
}

func (r *agcRun) wait(d time.Duration) { r.now = r.now.Add(d) }

// window is a level measured over the 50 ms up to end.
func window(db float64, end time.Time) agcLevel {
	return agcLevel{peakDB: db, start: end.Add(-50 * time.Millisecond), end: end}
}

// level feeds one 50 ms window, 60 ms after the last, and returns the gain
// afterwards.
func (r *agcRun) level(db float64) agcGain {
	r.wait(60 * time.Millisecond)
	if pos := r.a.level(window(db, r.now), r.now); pos != r.a.pos {
		r.a.changed(pos, r.now)
	}
	return r.a.gain()
}

func (r *agcRun) expect(db float64, want agcGain) {
	r.t.Helper()
	if got := r.level(db); got != want {
		r.t.Fatalf("after %.1f dBFS: gain %v, want %v", db, got, want)
	}
}

func TestAGCAttack(t *testing.T) {
	r := newAGCRun(t, 0)
	r.expect(-20, agcGain{48, 24}) // in the window: no change
	r.expect(-2, agcGain{0, 24})   // overload: 48 dB less
	// A window that started before the change had settled shows the old gain
	r.expect(0, agcGain{0, 24})
	r.wait(agcSettleSX1255)
	r.expect(0, agcGain{0, 0}) // still overloaded: 24 dB more, the PGA below 24
	r.wait(agcSettleSX1255)
	r.expect(0, agcGain{0, 0}) // nothing left to take
}

// stepAt puts r at gain g, settled.
func (r *agcRun) stepAt(g agcGain) {
	r.t.Helper()
	i := slices.Index(r.a.steps, g)
	if i < 0 {
		r.t.Fatalf("no step %v", g)
	}
	r.a.changed(i, r.now)
	r.wait(agcSettleSX1255)
}

// Below PGA 24 a cut cannot relieve the stage before the PGA, only the ADC,
// so cuts go by the ADC's level.
func TestAGCCutBelowPGA24(t *testing.T) {
	r := newAGCRun(t, 0)
	r.stepAt(agcGain{0, 12})
	// -16 dBFS at PGA 12 is no reason for a cut, however long it lasts. Read
	// as with PGA 24, -4, it was: each cut left the reading as it was, and the
	// PGA went all the way down.
	for k := 0; k < 40; k++ {
		r.expect(-16, agcGain{0, 12})
	}
	r.expect(-4, agcGain{0, 6}) // 6 dB less
	r.wait(agcSettleSX1255)
	r.expect(-1, agcGain{0, 0}) // overloaded: what is left
}

// A trim, short of overload, takes no step bigger than 6 dB for 2 dB asked
// for, or 12 dB for 6: at LNA 12 the next step down is 12 dB, too big for a
// 2 dB trim in the middle of a packet.
func TestAGCTrimStepLimit(t *testing.T) {
	r := newAGCRun(t, 0)
	r.stepAt(agcGain{12, 24})
	for k := 0; k < 40; k++ {
		r.expect(-10, agcGain{12, 24}) // 2 dB asked for, 12 the next step
	}
	r.expect(-5, agcGain{0, 24}) // 6 dB asked for: 12 is allowed
	r.wait(agcSettleSX1255)
	r.expect(-10, agcGain{0, 22}) // the PGA has 2 dB steps
}

func TestAGCReleaseBelowPGA24(t *testing.T) {
	r := newAGCRun(t, 0)
	r.a.changed(len(r.a.steps)-1, r.now) // LNA 0, PGA 0
	r.wait(agcSettleSX1255)
	// -60 dBFS at PGA 0 reads as -36: after a second, 16 dB back, the
	// release target being -20
	for k := 0; k < 16; k++ { // 15 × 60 ms + the first window: 0.95 s
		r.expect(-60, agcGain{0, 0})
	}
	r.expect(-60, agcGain{0, 16})
}

func TestAGCSmallSteps(t *testing.T) {
	r := newAGCRun(t, 30)
	// 2 dB less: one PGA step
	r.expect(-10, agcGain{48, 28})
	r.wait(agcSettleSX1255)
	// 6 dB less: PGA 28 > 26 > 24 is only 4, so the LNA goes to 42
	r.expect(-5, agcGain{42, 24})
	r.wait(agcSettleSX1255)
	// 2 dB less with the PGA at its floor: the whole next LNA step
	r.expect(-11, agcGain{36, 24})
}

func TestAGCRelease(t *testing.T) {
	r := newAGCRun(t, 0)
	r.expect(0, agcGain{0, 24})
	r.wait(agcSettleSX1255)

	// Quiet, but not for a second yet
	for k := 0; k < 15; k++ {
		r.expect(-55, agcGain{0, 24})
	}
	// After a second below -30 dBFS, as much back as brings the loudest
	// peak of that second, -50, to -20: 30 dB, from 24 to 54 in all, and
	// the steps are 48 and 60
	r.expect(-50, agcGain{0, 24})
	r.expect(-55, agcGain{24, 24})
}

func TestAGCReleaseAtLeastOneStep(t *testing.T) {
	r := newAGCRun(t, 0)
	r.expect(0, agcGain{0, 24})
	r.wait(agcSettleSX1255)
	// -31 dBFS asks for 11 dB, less than the 12 of the next step up, but
	// that step is taken
	for k := 0; k < 20 && r.a.gain() == (agcGain{0, 24}); k++ {
		r.level(-31)
	}
	if g := r.a.gain(); g != (agcGain{12, 24}) {
		t.Fatalf("gain %v, want LNA 12", g)
	}
	r.wait(agcSettleSX1255)
	// -21 dBFS is not quiet: no change however long it lasts
	for k := 0; k < 40; k++ {
		r.expect(-21, agcGain{12, 24})
	}
}

func TestAGCReleaseInterrupted(t *testing.T) {
	r := newAGCRun(t, 0)
	r.expect(0, agcGain{0, 24})
	r.wait(agcSettleSX1255)
	for k := 0; k < 12; k++ {
		r.expect(-50, agcGain{0, 24})
	}
	// A level in the window restarts the second
	r.expect(-25, agcGain{0, 24})
	for k := 0; k < 12; k++ {
		r.expect(-50, agcGain{0, 24})
	}
}

func TestAGCIgnoresStaleAndHeld(t *testing.T) {
	a := newAGCLoop(48, 0, time.Second)
	now := time.Unix(1000, 0)
	if pos := a.level(window(0, now.Add(-agcStaleSX1255-time.Millisecond)), now); pos != 0 {
		t.Errorf("stale level changed the gain to step %d", pos)
	}
	a.hold(now.Add(time.Second))
	if pos := a.level(window(0, now), now); pos != 0 {
		t.Errorf("held level changed the gain to step %d", pos)
	}
	// A window that ends after the hold but started within it is held too
	if pos := a.level(window(0, now.Add(time.Second+40*time.Millisecond)), now.Add(time.Second)); pos != 0 {
		t.Errorf("window started in the hold changed the gain to step %d", pos)
	}
	end := now.Add(time.Second + 50*time.Millisecond)
	if pos := a.level(window(0, end), end); pos == 0 {
		t.Error("level after the hold did not change the gain")
	}
}

func TestSX1255AGCHoldsDuringTX(t *testing.T) {
	g := newSX1255AGC()
	now := time.Now()
	read := rawIQ(agcReadFramesSX1255, math.MaxInt32/2, 0)
	reads := agcWindowFramesSX1255/agcReadFramesSX1255 + 1 // one window
	g.holdTX()
	for k := 0; k < 10; k++ {
		g.measure(read, now)
	}
	if len(g.levels) != 0 {
		t.Fatalf("%d levels measured while transmitting", len(g.levels))
	}
	g.releaseTX()
	// Still within the hold after the transmission
	for k := 0; k < 3; k++ {
		g.measure(read, time.Now())
	}
	if len(g.levels) != 0 {
		t.Fatalf("%d levels measured just after transmitting", len(g.levels))
	}
	later := time.Now().Add(agcTXHoldSX1255)
	for k := 0; k < reads; k++ {
		g.measure(read, later)
	}
	if len(g.levels) != 1 {
		t.Fatalf("%d levels after the hold, want 1", len(g.levels))
	}
	// A full channel drops levels rather than block the capture goroutine
	for k := 0; k < 10*reads; k++ {
		g.measure(read, later)
	}
	if len(g.levels) != cap(g.levels) {
		t.Fatalf("%d levels queued, want %d", len(g.levels), cap(g.levels))
	}
}

// runAGC starts g.run with a set that records the gains; done is closed
// when run returns.
func runAGC(t *testing.T, g *sx1255AGC, release time.Duration, set func(agcGain) error) (gains chan agcGain, done chan struct{}) {
	t.Helper()
	gains, done = make(chan agcGain, 20), make(chan struct{})
	go func() {
		defer close(done)
		g.run(48, 0, release, func(x agcGain) error {
			gains <- x
			if set != nil {
				return set(x)
			}
			return nil
		})
	}()
	t.Cleanup(func() {
		g.stop()
		<-done
	})
	return gains, done
}

func expectGain(t *testing.T, gains chan agcGain, want agcGain) {
	t.Helper()
	select {
	case got := <-gains:
		if got != want {
			t.Fatalf("set %v, want %v", got, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("no gain set, want %v", want)
	}
}

// waitSettle waits until the AGC uses levels again after a change: until
// a window of now (see now) starts after it has settled.
func waitSettle() { time.Sleep(agcSettleSX1255 + 70*time.Millisecond) }

// now is a window ending now.
func now(db float64) agcLevel { return window(db, time.Now()) }

func TestSX1255AGCRun(t *testing.T) {
	g := newSX1255AGC()
	gains, _ := runAGC(t, g, time.Second, nil)
	expectGain(t, gains, agcGain{48, 24}) // starts with the most gain
	var seen uint32
	if !g.raisedSince(&seen) || g.raisedSince(&seen) {
		t.Fatal("the start, possibly more gain than configured, must re-arm the AFC once")
	}

	waitSettle()
	g.levels <- now(0)
	expectGain(t, gains, agcGain{0, 24})
	if g.raisedSince(&seen) {
		t.Fatal("a cut re-armed the AFC: the carrier really is there")
	}

	// A second of quiet gives gain back, which must re-arm the AFC
	waitSettle()
	for end := time.Now().Add(1200 * time.Millisecond); time.Now().Before(end); time.Sleep(60 * time.Millisecond) {
		g.levels <- now(-70) // 50 dB to -20 dBFS: all of it
	}
	expectGain(t, gains, agcGain{48, 24})
	if !g.raisedSince(&seen) {
		t.Fatal("giving gain back did not re-arm the AFC")
	}

	var off *sx1255AGC
	if off.raisedSince(&seen) {
		t.Fatal("no AGC, yet raised")
	}
}

func TestSX1255AGCStop(t *testing.T) {
	g := newSX1255AGC()
	gains, done := runAGC(t, g, time.Second, nil)
	expectGain(t, gains, agcGain{48, 24})
	g.stop()
	g.stop() // twice is harmless
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("run did not return after stop")
	}
	g.measure(rawIQ(agcReadFramesSX1255, 0, 0), time.Now()) // nor does a late capture block
}

func TestSX1255AGCLogging(t *testing.T) {
	var buf safeBuffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	g := newSX1255AGC()
	fail := atomic.Bool{}
	fail.Store(true)
	gains, done := runAGC(t, g, time.Second, func(agcGain) error {
		if fail.Load() {
			return errors.New("SPI write reg 0x0C: input/output error")
		}
		return nil
	})
	expectGain(t, gains, agcGain{48, 24}) // fails
	// Held for agcRetrySX1255 after a failure: these levels write nothing
	for k := 0; k < 5; k++ {
		g.levels <- now(0)
		time.Sleep(60 * time.Millisecond)
	}
	select {
	case x := <-gains:
		t.Fatalf("gain %v written during the retry hold", x)
	default:
	}
	fail.Store(false)
	time.Sleep(agcRetrySX1255)
	// Two cuts in a row, then quiet: one INFO line for both
	for _, want := range []agcGain{{0, 24}, {0, 0}} {
		g.levels <- now(0)
		expectGain(t, gains, want)
		waitSettle()
	}
	for end := time.Now().Add(agcCutLogSX1255 + 100*time.Millisecond); time.Now().Before(end); time.Sleep(60 * time.Millisecond) {
		// -45 dBFS at PGA 0 reads as -21: no change
		g.levels <- now(-45)
	}
	g.stop()
	<-done

	out := buf.String()
	count := func(s string) int { return strings.Count(out, s) }
	if n := count("[ERROR]"); n != 1 {
		t.Errorf("%d ERROR lines, want 1:\n%s", n, out)
	}
	if n := count("[WARN] SX1255 AGC: setting the receive gain works again, after 1 failure"); n != 1 {
		t.Errorf("%d recovery lines, want 1:\n%s", n, out)
	}
	if n := count("[INFO] SX1255 AGC: strong signal"); n != 1 {
		t.Errorf("%d INFO lines for the cuts, want 1:\n%s", n, out)
	}
	if !strings.Contains(out, "to LNA 0 / PGA 0 dB in 2 steps") {
		t.Errorf("the summary doesn't sum up the two cuts:\n%s", out)
	}
	if n := count("[DEBUG] SX1255 AGC: peak"); n != 2 {
		t.Errorf("%d DEBUG lines, want one per change:\n%s", n, out)
	}
}

// safeBuffer is a bytes.Buffer for a logger used by several goroutines.
type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestFMDemodAFCRearm: the AGC giving gain back steps the noise up by more
// than carrierRiseSX1255. Without a re-arm the AFC takes that for a carrier
// arriving that never goes, and a real carrier then doesn't restart the
// offset estimate: it read 488 Hz after 100 ms for a carrier 1 kHz off.
func TestFMDemodAFCRearm(t *testing.T) {
	const rate = sx1255DemodRate
	hold := afcRearmSX1255.Seconds() * rate
	// The samples at the new gain come 60 ms after the re-arm as usual, or
	// 300 ms later when the receive chain has fallen behind
	for _, tc := range []struct{ stepDB, delayMS float64 }{{12, 60}, {24, 60}, {36, 60}, {12, 300}, {24, 300}, {36, 300}} {
		stepDB := tc.stepDB
		r := rand.New(rand.NewSource(1))
		f := NewFMDemodAFC(4000, 25, 2500)
		noise := func(amp float64) complex128 { return complex(r.NormFloat64()*amp, r.NormFloat64()*amp) }
		g := 1e-3
		for range rate { // 1 s of noise
			f.process(noise(g))
		}
		// The AGC raises the gain and the receive goroutine re-arms the
		// AFC; samples at the new gain come later
		f.Rearm(hold)
		for range int(rate * tc.delayMS / 1000) {
			f.process(noise(g))
		}
		g *= math.Pow(10, stepDB/20)
		for range rate { // 1 s of noise at the new gain
			f.process(noise(g))
		}
		if f.carrier {
			t.Errorf("step %.0f dB %.0f ms late: the noise at the new gain counts as a carrier", stepDB, tc.delayMS)
			continue
		}
		// A carrier 30 dB above the noise, 1 kHz off frequency
		ph, w, restarted := 0.0, 2*math.Pi*1000/rate, false
		for range rate / 10 {
			ph += w
			n0 := f.n
			f.process(complex(math.Cos(ph), math.Sin(ph))*complex(g*31.6, 0) + noise(g))
			restarted = restarted || f.n < n0
		}
		if hz := f.offset * rate / (2 * math.Pi); !restarted || math.Abs(hz-1000) > 30 {
			t.Errorf("step %.0f dB %.0f ms late: restarted=%v, offset after 100 ms %.0f Hz, want 1000", stepDB, tc.delayMS, restarted, hz)
		}
	}
}

func TestSX1255RXGainConfig(t *testing.T) {
	for _, tc := range []struct {
		cfg      string
		lna, pga uint8
		agc      bool
	}{
		{"", 24, 0, false},
		{"LNAGain = 36\nPGAGain = 4", 36, 4, false},
		// With the AGC, unset gains default to the most sensitive setting
		{"AGC = true", 48, 24, true},
		{"AGC = true\nLNAGain =\nPGAGain = ", 48, 24, true},
		{"AGC = true\nLNAGain = 24", 24, 24, true},
		{"AGC = true\nLNAGain = 0\nPGAGain = 0", 0, 0, true},
		{"AGC = false\nPGAGain = 10", 24, 10, false},
	} {
		f, err := ini.Load([]byte("[Modem]\n" + tc.cfg))
		if err != nil {
			t.Fatal(err)
		}
		lna, pga, agc := sx1255RXGainConfig(f.Section("Modem"))
		if lna != tc.lna || pga != tc.pga || agc != tc.agc {
			t.Errorf("%q: LNA %d, PGA %d, AGC %v; want %d, %d, %v", tc.cfg, lna, pga, agc, tc.lna, tc.pga, tc.agc)
		}
	}
}

// The short capture period and reads cost CPU that a single-core Pi doesn't
// have to spare, so they are for the AGC only.
func TestSX1255CaptureSizes(t *testing.T) {
	if period, read := (&SX1255{}).captureSizes(); period != 4096 || read != 2500 {
		t.Errorf("without the AGC: period %d, reads of %d frames, want 4096 and 2500", period, read)
	}
	if period, read := (&SX1255{agc: newSX1255AGC()}).captureSizes(); period != 1024 || read != 1000 {
		t.Errorf("with the AGC: period %d, reads of %d frames, want 1024 and 1000", period, read)
	}
}

func TestAGCDefaultRelease(t *testing.T) {
	// On a hotspot the gain stays down between the overs of a nearby station
	a := newAGCLoop(48, 0, agcReleaseSX1255)
	now := time.Unix(1000, 0)
	a.changed(a.down(12), now)
	now = now.Add(agcSettleSX1255)
	cut := a.pos
	for k := 1; k <= 160; k++ { // 9.6 s of quiet
		now = now.Add(60 * time.Millisecond)
		if pos := a.level(window(-50, now), now); pos != cut {
			t.Fatalf("gain given back after %v of quiet", time.Duration(k)*60*time.Millisecond)
		}
	}
	for k := 0; k < 10; k++ {
		now = now.Add(60 * time.Millisecond)
		if pos := a.level(window(-50, now), now); pos != cut {
			return
		}
	}
	t.Fatal("gain not given back after 10 s of quiet")
}

// The AGC is for the SX1255 only: the CC1200 and MMDVM modems have their own
// receivers and gain control, and must not read the setting.
func TestAGCOnlySX1255(t *testing.T) {
	for typ, keys := range modemKeys {
		has := slices.ContainsFunc(keys, func(k modemKey) bool { return k.name == "AGC" || k.name == "AGCRelease" })
		if has != (typ == "sx1255") {
			t.Errorf("modem type %s reads the AGC settings: %v", typ, has)
		}
	}
}

// TestSX1255StrongPacket: an SMS from a handheld next to the hotspot arrives
// at full gain and overloads the receiver, which clips unevenly, as the
// SX1255 does: at -1.0 but +0.86. A packet has one LSF, 40 ms after its
// preamble starts, so the AGC must cut the gain before then, and what the
// clipping leaves behind must not spoil the rest. With the IQ DC removal
// averaging the clipped samples in, the DC they leave loses the packet.
func TestSX1255StrongPacket(t *testing.T) {
	p := testPacket(t)
	bursts, err := packetBursts(*p)
	if err != nil {
		t.Fatal(err)
	}
	m := &SX1255{
		txMod:       NewBasebandModulator(),
		txResampler: NewRationalResampler(125, 24),
		txFMMod:     NewBatchFMModulator(sampleRateSX1255),
	}
	var sig []complex128
	if err := m.modulateBursts(bursts, true, func(iq []complex128) error { sig = append(sig, iq...); return nil }); err != nil {
		t.Fatal(err)
	}
	const ms = sampleRateSX1255 / 1000
	// receive is the IQ at the receiver: 200 ms of noise, then the packet,
	// 12 dB over full scale until the cut, cutMS in, and 48 dB less after
	receive := func(cutMS int) []complex128 {
		r := rand.New(rand.NewSource(1))
		noise := 1e-3
		var iq []complex128
		for range 200 * ms {
			iq = append(iq, complex(r.NormFloat64()*noise, r.NormFloat64()*noise))
		}
		for n, s := range append(sig, make([]complex128, 200*ms)...) {
			amp, nz := 4.0, noise
			if n >= cutMS*ms {
				amp, nz = amp/251, nz/251 // 48 dB less: -36 dBFS
			}
			v := s*complex(amp, 0) + complex(r.NormFloat64()*nz, r.NormFloat64()*nz)
			clip := func(x float64) float64 { return min(max(x, -1), 0.86) }
			iq = append(iq, complex(clip(real(v)), clip(imag(v))))
		}
		return iq
	}
	for _, tc := range []struct {
		cutMS  int
		dcClip float64
		want   bool
	}{
		{5, dcClipSX1255, true},
		{10, dcClipSX1255, true},
		{20, dcClipSX1255, true},
		{30, dcClipSX1255, true},
		{30, 0, false}, // every sample in the DC average, as without the AGC
	} {
		rx := newSX1255RX()
		rx.demod.dc.clip = tc.dcClip
		got := 0
		var text string
		dec := m17.NewDecoder(
			func(lsf m17.LSF, ber float64) error { return nil },
			func(lsf m17.LSF, payload []byte, sid, fn uint16, ber float64) error { return nil },
			func(lsf m17.LSF, ber float64) error { return nil },
			func(lsf m17.LSF, sid, fn uint16, ber float64) error { return nil },
			func(lsf m17.LSF, payload []byte, ber float64) error { got++; text = string(payload); return nil },
		)
		var syms []m17.Symbol
		for block := range slices.Chunk(receive(tc.cutMS), agcReadFramesSX1255) {
			for _, s := range rx.Process(block) {
				syms = append(syms, m17.Symbol(s))
			}
		}
		const sps = 5
		need := 2*(m17.SymbolsPerFrame*sps) + 16*sps
		for off := 0; off+need < len(syms); {
			dist, typ, dc := syncDistance(syms, off, sps)
			if dist >= syncThreshold(typ) {
				off++
				continue
			}
			rest, pld, _ := extractPayload(dist, dc, typ, syms[off:], sps)
			dec.DecodeFrame(typ, pld)
			off += len(syms[off:]) - len(rest)
		}
		if (got == 1) != tc.want {
			t.Errorf("cut %d ms in, DC clip %.2f: %d packets (%q), want decoded %v", tc.cutMS, tc.dcClip, got, text, tc.want)
		}
	}
}
