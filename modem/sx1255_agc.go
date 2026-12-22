package modem

import (
	"fmt"
	"log"
	"math"
	"sync"
	"sync/atomic"
	"time"
)

// Receive AGC for the SX1255.
//
// The SX1255 has no AGC of its own, and no fixed setting suits every signal:
// with too little gain a weak station is lost in the receiver's own noise,
// with too much a handheld a few metres away overloads the front end. Both
// show up as a rising bit error rate.
//
// The AGC watches the largest |I| or |Q| of the raw samples, before any
// filtering, over windows of about 60 ms, and steps the LNA and PGA gains
// over SPI:
//
//   - peak above -1 dBFS (clipping): 12 dB less, 24 dB if it still clips
//   - peak above -6 dBFS: 6 dB less
//   - peak above -12 dBFS: 2 dB less
//   - -30 to -12 dBFS: no change; the width of this band is the hysteresis
//   - below -30 dBFS for the release time (AGCRelease, 10 s by default): as
//     much more as brings the largest peak of that time to -20 dBFS, at least
//     one step
//
// Giving gain back in one go matters: one step at a time leaves the receiver
// deaf to a weak station for a long time after a strong one. Giving it back
// too soon costs too: a hotspot hears the same nearby stations over and over,
// and if the gain is back up between their overs, each over starts by
// overloading the receiver, and the gain steps fall on the preamble and the
// LSF. Hence the release time is seconds, not the one second a handheld uses.
//
// The configured gains (LNAGain, PGAGain) are the most the AGC uses. Gain comes
// off the PGA first, down to 24 dB, then the LNA, 48 > 42 > 36 > 24 > 12 > 0,
// then the rest of the PGA, down to 0 dB, and goes back in the reverse order.
//
// The PGA goes below 24 dB only as the last resort. The stage before it clips
// at a fixed level, which shows near full scale only with at least 24 dB of
// PGA gain: with less, an overloaded receiver would read well below full scale
// and look fine. So below 24 dB the levels are read as they would be with 24
// dB, (24 - PGA) dB higher, and the AGC errs towards less gain. (On a LinHT
// two attenuators come before this; the hotspot HAT has none, and a handheld
// next to it still overloads it with the LNA at 0 dB and the PGA at 24.)
//
// There is no freeze during a received stream. M17 is constant-envelope
// 4FSK, so only the brief transient of a gain change can cost a few symbols,
// which FEC covers, and after the first few hundred milliseconds of a strong
// signal the gain rarely changes.
//
// The AGC holds while we transmit and for agcTXHoldSX1255 after, so our own
// signal, or what is left of it in the capture buffers, does not count.
//
// It cannot see a strong signal outside the sampled bandwidth, which can
// still desensitise the receiver.

const (
	// agcWindowFramesSX1255 is the shortest measurement window, in frames.
	// Windows are whole capture reads, so in practice 3 × 20 ms = 60 ms.
	agcWindowFramesSX1255 = sampleRateSX1255 * 50 / 1000

	// agcSettleSX1255 is how long after a gain change measurements are
	// ignored: the window that was open, plus what was in the capture
	// buffers when the gain changed.
	agcSettleSX1255 = 150 * time.Millisecond

	// agcTXHoldSX1255 is how long after a transmission measurements are
	// ignored, so that buffered samples of it do not count.
	agcTXHoldSX1255 = 300 * time.Millisecond

	// agcStaleSX1255: a measurement older than this is ignored.
	agcStaleSX1255 = 500 * time.Millisecond

	// agcReleaseSX1255 is how long by default the peak must stay below
	// agcLowDBFS before gain is given back.
	agcReleaseSX1255 = 10 * time.Second

	agcClipDBFS   = -1.0
	agcHighDBFS   = -6.0
	agcUpperDBFS  = -12.0
	agcLowDBFS    = -30.0
	agcTargetDBFS = -20.0

	// agcMinPGASX1255 is the lowest PGA gain the AGC uses; see above.
	agcMinPGASX1255 = 24
)

// agcGain is one setting of the receive gains.
type agcGain struct {
	lna, pga uint8
}

func (g agcGain) total() int { return int(g.lna) + int(g.pga) }

// agcSteps returns the gain settings the AGC moves through, from the most
// gain to the least: the PGA from maxPGA down to 24 dB in 2 dB steps with
// the LNA at maxLNA, then the LNA down to 0 dB with the PGA at 24, then the
// PGA down to 0 dB. maxLNA is taken as the nearest gain the LNA has, maxPGA
// as at least 24 dB.
func agcSteps(maxLNA, maxPGA uint8) []agcGain {
	_, maxLNA = sx1255LNACode(maxLNA)
	maxPGA = min(max(maxPGA, agcMinPGASX1255), 30) &^ 1
	var steps []agcGain
	for pga := maxPGA; pga > agcMinPGASX1255; pga -= 2 {
		steps = append(steps, agcGain{maxLNA, pga})
	}
	for _, g := range sx1255LNAGains {
		if g.db <= maxLNA {
			steps = append(steps, agcGain{g.db, agcMinPGASX1255})
		}
	}
	for pga := agcMinPGASX1255 - 2; pga >= 0; pga -= 2 {
		steps = append(steps, agcGain{0, uint8(pga)})
	}
	return steps
}

// agcPeak is a measured peak as it would read with at least 24 dB of PGA
// gain; see above.
func agcPeak(db float64, g agcGain) float64 {
	if g.pga < agcMinPGASX1255 {
		db += float64(agcMinPGASX1255 - int(g.pga))
	}
	return db
}

// agcLevel is the peak of one measurement window, in dB of full scale, and
// when the window ended.
type agcLevel struct {
	peakDB float64
	end    time.Time
}

// agcMeter finds the peak of the raw capture, window by window. It runs on
// the capture goroutine and must stay cheap.
type agcMeter struct {
	peak   int64
	frames int
}

// add measures one capture read: stereo S32_LE, left=I, right=Q. It returns
// the level once a window is complete.
func (mt *agcMeter) add(raw []byte, now time.Time) (agcLevel, bool) {
	for ; len(raw) >= bytesPerIQSX1255; raw = raw[bytesPerIQSX1255:] {
		i := int64(int32(uint32(raw[0]) | uint32(raw[1])<<8 | uint32(raw[2])<<16 | uint32(raw[3])<<24))
		q := int64(int32(uint32(raw[4]) | uint32(raw[5])<<8 | uint32(raw[6])<<16 | uint32(raw[7])<<24))
		if i < 0 {
			i = -i
		}
		if q < 0 {
			q = -q
		}
		mt.peak = max(mt.peak, i, q)
		mt.frames++
	}
	if mt.frames < agcWindowFramesSX1255 {
		return agcLevel{}, false
	}
	l := agcLevel{peakDB: peakDBFS(mt.peak), end: now}
	mt.reset()
	return l, true
}

// reset discards the window measured so far.
func (mt *agcMeter) reset() { *mt = agcMeter{} }

// peakDBFS returns a sample magnitude in dB of full scale (2^31).
func peakDBFS(peak int64) float64 {
	if peak <= 0 {
		return -200
	}
	return 20 * math.Log10(float64(peak)/2147483648.0)
}

// agcLoop decides the gain from the measured levels. It holds no lock: one
// goroutine owns it.
type agcLoop struct {
	steps   []agcGain
	pos     int           // index into steps of the gain in use
	release time.Duration // quiet time before gain is given back

	lastClip    bool      // the previous decision was for clipping
	ignoreUntil time.Time // levels of windows ending before this are ignored
	lowSince    time.Time // start of the run of levels below agcLowDBFS; zero if none
	lowPeak     float64   // the largest peak in that run
}

func newAGCLoop(maxLNA, maxPGA uint8, release time.Duration) *agcLoop {
	return &agcLoop{steps: agcSteps(maxLNA, maxPGA), release: release}
}

func (a *agcLoop) gain() agcGain { return a.steps[a.pos] }

// hold ignores levels of windows that end before t, and forgets what has
// been measured so far.
func (a *agcLoop) hold(t time.Time) {
	if t.After(a.ignoreUntil) {
		a.ignoreUntil = t
	}
	a.lastClip = false
	a.lowSince = time.Time{}
}

// level takes one measurement, received at now, and returns the index of the
// gain to use, which is a.pos if it is to stay. The caller applies it and
// then calls changed.
func (a *agcLoop) level(l agcLevel, now time.Time) int {
	if now.Sub(l.end) > agcStaleSX1255 || l.end.Before(a.ignoreUntil) {
		return a.pos
	}
	peak := agcPeak(l.peakDB, a.gain())
	var less float64
	switch {
	case peak > agcClipDBFS:
		less = 12
		if a.lastClip {
			less = 24
		}
	case peak > agcHighDBFS:
		less = 6
	case peak > agcUpperDBFS:
		less = 2
	}
	a.lastClip = peak > agcClipDBFS
	if less > 0 {
		a.lowSince = time.Time{}
		return a.down(less)
	}

	if peak >= agcLowDBFS {
		a.lowSince = time.Time{}
		return a.pos
	}
	if a.lowSince.IsZero() {
		// The run starts with this window, about a window before it ended
		a.lowSince = l.end.Add(-agcWindowFramesSX1255 * time.Second / sampleRateSX1255)
		a.lowPeak = peak
	}
	a.lowPeak = max(a.lowPeak, peak)
	if l.end.Sub(a.lowSince) < a.release {
		return a.pos
	}
	a.lowSince = time.Time{}
	return a.up(agcTargetDBFS - a.lowPeak)
}

// down returns the step with at least db dB less gain than the current one,
// or the least gain there is.
func (a *agcLoop) down(db float64) int {
	cur := a.steps[a.pos].total()
	for i := a.pos + 1; i < len(a.steps); i++ {
		if float64(cur-a.steps[i].total()) >= db {
			return i
		}
	}
	return len(a.steps) - 1
}

// up returns the step with the most gain that is at most db dB above the
// current one, and at least the next step up.
func (a *agcLoop) up(db float64) int {
	if a.pos == 0 {
		return 0
	}
	cur := a.steps[a.pos].total()
	best := a.pos - 1
	for i := best - 1; i >= 0; i-- {
		if float64(a.steps[i].total()-cur) > db {
			break
		}
		best = i
	}
	return best
}

// changed records that the gain at index pos took effect at t. Whether the
// last level clipped is kept: if the first level at the new gain still
// clips, the next step is bigger.
func (a *agcLoop) changed(pos int, t time.Time) {
	a.pos = pos
	a.ignoreUntil = t.Add(agcSettleSX1255)
	a.lowSince = time.Time{}
}

// sx1255AGC connects the AGC to the modem: the capture goroutine sends it
// levels, its own goroutine decides and writes the gains, so the capture
// goroutine never waits for SPI (each register access takes about 10 ms).
type sx1255AGC struct {
	levels chan agcLevel
	meter  agcMeter // capture goroutine only

	// holdUntil (Unix nanoseconds) holds the AGC while we transmit and just
	// after; see holdTX and releaseTX.
	holdUntil atomic.Int64

	// raised counts the times the gain went up. The receive goroutine
	// re-arms the AFC's carrier detector when it changes: see
	// FMDemodAFC.Rearm.
	raised atomic.Uint32

	done     chan struct{}
	stopOnce sync.Once
}

const (
	// agcCutLogSX1255: cuts closer together than this are one run of
	// cuts, summed up in one INFO line once it is over.
	agcCutLogSX1255 = time.Second

	// agcRetrySX1255 is how long the AGC waits after a failed gain write.
	agcRetrySX1255 = time.Second

	// agcFailLogSX1255: after the first, every this many failed gain
	// writes in a row are logged.
	agcFailLogSX1255 = 100
)

func newSX1255AGC() *sx1255AGC {
	return &sx1255AGC{levels: make(chan agcLevel, 4), done: make(chan struct{})}
}

// raisedSince reports whether the gain went up since *seen, which it
// updates. Called by the receive goroutine; false on a nil AGC (off).
func (g *sx1255AGC) raisedSince(seen *uint32) bool {
	if g == nil {
		return false
	}
	n := g.raised.Load()
	if n == *seen {
		return false
	}
	*seen = n
	return true
}

// stop ends run. levels is not closed: the capture goroutine may still be
// sending.
func (g *sx1255AGC) stop() { g.stopOnce.Do(func() { close(g.done) }) }

// measure takes one capture read. Called by the capture goroutine.
func (g *sx1255AGC) measure(raw []byte, now time.Time) {
	if now.UnixNano() < g.holdUntil.Load() {
		g.meter.reset()
		return
	}
	if l, ok := g.meter.add(raw, now); ok {
		select {
		case g.levels <- l:
		default: // the AGC is behind; this level would be stale anyway
		}
	}
}

// discard drops the window measured so far, as for samples the receiver
// does not see. Called by the capture goroutine.
func (g *sx1255AGC) discard() { g.meter.reset() }

// holdTX holds the AGC from now until releaseTX.
func (g *sx1255AGC) holdTX() { g.holdUntil.Store(math.MaxInt64) }

// releaseTX lets the AGC measure again once agcTXHoldSX1255 has passed.
func (g *sx1255AGC) releaseTX() {
	g.holdUntil.Store(time.Now().Add(agcTXHoldSX1255).UnixNano())
}

// run decides and applies the gains, starting with the most there is in the
// configuration (maxLNA, maxPGA), until stop. set writes a gain to the chip.
//
// Logging follows docs/logging.md: each change at DEBUG; at INFO one line
// for each run of cuts (a strong signal arriving) and one for each time gain
// is given back, so a few lines per transmission at most.
func (g *sx1255AGC) run(maxLNA, maxPGA uint8, release time.Duration, set func(agcGain) error) {
	a := newAGCLoop(maxLNA, maxPGA, release)
	log.Printf("[INFO] SX1255 AGC on: at most LNA %d dB, PGA %d dB; gain given back after %v below %.0f dBFS",
		a.gain().lna, a.gain().pga, release, agcLowDBFS)

	// A run of cuts not logged yet
	var cut struct {
		n        int
		from, to agcGain
		peak     float64
		last     time.Time
	}
	logCuts := func() {
		if cut.n == 0 {
			return
		}
		log.Printf("[INFO] SX1255 AGC: strong signal (peak %.1f dBFS), gain down from LNA %d / PGA %d dB to LNA %d / PGA %d dB in %s",
			cut.peak, cut.from.lna, cut.from.pga, cut.to.lna, cut.to.pga, plural(cut.n, "step"))
		cut.n = 0
	}

	fails := 0
	// apply writes the gain at pos, reporting whether it took
	apply := func(pos int) bool {
		err := set(a.steps[pos])
		now := time.Now()
		if err != nil {
			fails++
			if fails == 1 || fails%agcFailLogSX1255 == 0 {
				log.Printf("[ERROR] SX1255 AGC: setting the receive gain failed (%s in a row): %v", plural(fails, "time"), err)
			}
			// What the chip has now is unknown; measure again before
			// deciding anything else.
			a.hold(now.Add(agcRetrySX1255))
			return false
		}
		if fails > 0 {
			log.Printf("[WARN] SX1255 AGC: setting the receive gain works again, after %s", plural(fails, "failure"))
			fails = 0
		}
		a.changed(pos, now)
		return true
	}

	// The chip has the configured gains; this may be more
	if apply(0) {
		g.raised.Add(1)
	}

	for {
		var l agcLevel
		select {
		case <-g.done:
			logCuts()
			return
		case l = <-g.levels:
		}
		now := time.Now()
		if cut.n > 0 && now.Sub(cut.last) >= agcCutLogSX1255 {
			logCuts()
		}
		if hold := g.holdUntil.Load(); now.UnixNano() < hold || l.end.UnixNano() < hold-int64(agcTXHoldSX1255) {
			// Transmitting, or this window was measured before a
			// transmission ended: forget what was measured.
			a.hold(now)
			continue
		}
		pos := a.level(l, now)
		if pos == a.pos {
			continue
		}
		from, to := a.gain(), a.steps[pos]
		if !apply(pos) {
			continue
		}
		log.Printf("[DEBUG] SX1255 AGC: peak %.1f dBFS, gain LNA %d / PGA %d dB -> LNA %d / PGA %d dB",
			l.peakDB, from.lna, from.pga, to.lna, to.pga)
		if to.total() > from.total() {
			g.raised.Add(1)
			logCuts()
			log.Printf("[INFO] SX1255 AGC: quiet for %v (peak %.1f dBFS), gain up from LNA %d / PGA %d dB to LNA %d / PGA %d dB",
				release, l.peakDB, from.lna, from.pga, to.lna, to.pga)
			continue
		}
		if cut.n == 0 {
			cut.from, cut.peak = from, l.peakDB
		}
		cut.n++
		cut.to, cut.last = to, now
		cut.peak = max(cut.peak, l.peakDB)
	}
}

// plural returns "1 step", "2 steps".
func plural(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}
