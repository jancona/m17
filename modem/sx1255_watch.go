package modem

import (
	"errors"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"
)

// Recovery from a reset of the SX1255 while the gateway runs.
//
// A supply dip, a glitch on the reset line or static can put the chip back to
// its power-on settings. It then has its receiver off and clocks the I2S bus at
// 500 kSa/s instead of 125, so recovering ALSA alone leaves the gateway deaf,
// and busy with four times the samples, until it is restarted.
//
// The capture goroutine asks for a check after a read error, and when samples
// come far too fast. The watcher goroutine reads back the registers that tell
// a configured chip from a reset one, and if they are wrong configures the
// chip again, as at startup. The capture goroutine never waits for SPI, and an
// ALSA device is only restarted by the goroutine that uses it: the watcher
// tells them to.

const (
	// chipRateWindowSX1255 is how much signal the capture rate is measured
	// over, in frames: 500 ms at the right rate. Much shorter, and the
	// capture buffer (131 ms), read in one go after a delay, would look like
	// a high rate.
	chipRateWindowSX1255 = sampleRateSX1255 / 2

	// chipRateLimitSX1255 is how many times too fast samples must come for
	// the chip to be checked. After a reset it is 4.
	chipRateLimitSX1255 = 2

	// chipRetryMinSX1255 and chipRetryMaxSX1255 bound the time between two
	// attempts to configure the chip, which doubles with each. It starts from
	// the least again once the chip has gone chipStableSX1255 without one.
	chipRetryMinSX1255 = 2 * time.Second
	chipRetryMaxSX1255 = time.Minute
	chipStableSX1255   = 5 * time.Minute
)

// What the capture goroutine does with the samples it reads.
const (
	chipOKSX1255      = iota
	chipLostSX1255    // drop them: the chip has lost its settings
	chipRestartSX1255 // restart the capture device: the chip was configured again
)

// errChipLostSX1255 is returned instead of transmitting with a chip that has
// lost its settings, which would be on the wrong frequency.
var errChipLostSX1255 = errors.New("SX1255 has lost its settings and is being configured again")

// chipWatchSX1255 is what the watcher shares with the other goroutines. With
// the zero value, as in tests of other parts, the chip is never checked.
type chipWatchSX1255 struct {
	check    chan struct{} // asks the watcher for a check
	done     chan struct{}
	stopOnce sync.Once

	state atomic.Int32 // chipOKSX1255, chipLostSX1255 or chipRestartSX1255

	// restartPlayback tells the transmitting goroutine to restart the
	// playback device before its next write.
	restartPlayback atomic.Bool
}

func (w *chipWatchSX1255) init() {
	w.check, w.done = make(chan struct{}, 1), make(chan struct{})
}

// request asks for a check of the chip, without waiting for it.
func (w *chipWatchSX1255) request() {
	select {
	case w.check <- struct{}{}:
	default: // one is due already
	}
}

func (w *chipWatchSX1255) stop() {
	w.stopOnce.Do(func() {
		if w.done != nil {
			close(w.done)
		}
	})
}

func (w *chipWatchSX1255) stopped() bool {
	select {
	case <-w.done:
		return true
	default:
		return false
	}
}

// chipRegsSX1255 are the registers that tell a configured chip from one that
// was reset, with the bits to compare. The TX bits of 0x00 come and go, and
// the low two bits of 0x13 are not settings.
var chipRegsSX1255 = []struct{ addr, mask, want byte }{
	{regControlSX1255, modeRefEnableSX1255 | modeRXEnableSX1255, modeRefEnableSX1255 | modeRXEnableSX1255},
	{regI2SRate0SX1255, 0xFF, i2sRate0SX1255},
	{regI2SRate1SX1255, 0xFC, i2sRate1SX1255},
}

// checkChip reads back chipRegsSX1255. It returns an error that says what is
// wrong, or nil.
func (m *SX1255) checkChip() error {
	var errs []error
	for _, r := range chipRegsSX1255 {
		got, err := m.spi.readReg(r.addr)
		if err != nil {
			errs = append(errs, err)
		} else if (got^r.want)&r.mask != 0 {
			errs = append(errs, fmt.Errorf("register 0x%02X is 0x%02X, not 0x%02X", r.addr, got, r.want))
		}
	}
	if len(errs) == 0 {
		return nil
	}
	s := errs[0].Error()
	for _, err := range errs[1:] {
		s += ", " + err.Error()
	}
	return errors.New(s)
}

// watchChip checks the chip when asked to, and configures it again with
// bringUp if it has lost its settings, until the watch is stopped.
func (m *SX1255) watchChip(bringUp func() error) {
	w := &m.watch
	var pace chipPaceSX1255
	for {
		select {
		case <-w.done:
			return
		case <-w.check:
		}
		if m.checkChip() == nil {
			continue
		}
		// Make sure: configuring the chip costs a second or two of reception
		lost := m.checkChip()
		if lost == nil {
			continue
		}
		if w.stopped() {
			return
		}
		w.state.Store(chipLostSX1255)
		log.Printf("[WARN] SX1255 was reset or has stopped answering (%v); configuring it again. "+
			"If this keeps happening, check the supply", lost)

		for tries := 1; ; tries++ {
			select {
			case <-w.done:
				return
			case <-time.After(pace.wait(time.Now())):
			}
			err := m.recoverChip(bringUp)
			pace.tried(time.Now())
			if w.stopped() {
				return
			}
			if err == nil {
				log.Printf("[INFO] SX1255 configured again after %s", plural(tries, "attempt"))
				break
			}
			if tries <= 3 || tries%10 == 0 {
				log.Printf("[ERROR] SX1255 could not be configured again (%s), still trying: %v",
					plural(tries, "attempt"), err)
			}
		}
		// Requests from before the recovery are out of date
		select {
		case <-w.check:
		default:
		}
		w.restartPlayback.Store(true)
		w.state.Store(chipRestartSX1255)
	}
}

// recoverChip configures the chip with bringUp, then puts back what has
// changed since startup: the AGC's gain, and TX if it is on.
func (m *SX1255) recoverChip(bringUp func() error) error {
	m.chipMutex.Lock()
	defer m.chipMutex.Unlock()
	if m.watch.stopped() {
		return nil // Close or Reset has the chip now
	}
	if err := bringUp(); err != nil {
		return err
	}
	if err := m.checkChip(); err != nil {
		return fmt.Errorf("SX1255 settings did not take: %w", err)
	}
	if g := m.agcGain; g != nil {
		if err := m.sx1255SetRXGains(g.lna, g.pga); err != nil {
			return fmt.Errorf("SX1255 set the AGC's gain: %w", err)
		}
	}
	if m.txOn {
		if err := m.sx1255EnableTX(true); err != nil {
			return fmt.Errorf("SX1255 enable TX: %w", err)
		}
	}
	return nil
}

// setTX switches the transmitter on or off. It won't switch it on if the chip
// has lost its settings: at its power-on frequency, 386 MHz, for one.
func (m *SX1255) setTX(on bool) error {
	if on && m.watch.state.Load() == chipLostSX1255 {
		return errChipLostSX1255 // don't wait for the recovery
	}
	m.chipMutex.Lock()
	defer m.chipMutex.Unlock()
	if !on {
		m.txOn = false
		return m.sx1255EnableTX(false)
	}
	// A reset may not have been noticed yet
	reg, err := m.spi.readReg(regControlSX1255)
	if err != nil {
		return err
	}
	if m.watch.state.Load() == chipLostSX1255 || reg&modeRXEnableSX1255 == 0 {
		m.watch.request()
		return errChipLostSX1255
	}
	if err := m.sx1255EnableTX(true); err != nil {
		return err
	}
	m.txOn = true
	return nil
}

// setAGCGain sets the receive gains for the AGC, and records them for
// recoverChip.
func (m *SX1255) setAGCGain(g agcGain) error {
	m.chipMutex.Lock()
	defer m.chipMutex.Unlock()
	if err := m.sx1255SetRXGains(g.lna, g.pga); err != nil {
		return err
	}
	m.agcGain = &g
	return nil
}

// chipPaceSX1255 spaces out the attempts to configure the chip.
type chipPaceSX1255 struct {
	last  time.Time // the last attempt; zero if none
	delay time.Duration
}

// wait returns how long to wait before the next attempt.
func (p *chipPaceSX1255) wait(now time.Time) time.Duration {
	if p.last.IsZero() || now.Sub(p.last) >= chipStableSX1255 {
		*p = chipPaceSX1255{}
		return 0
	}
	return max(0, p.last.Add(p.delay).Sub(now))
}

// tried records an attempt that ended at now, whether or not it worked: a chip
// that keeps being reset is not configured again and again without a pause.
func (p *chipPaceSX1255) tried(now time.Time) {
	p.last = now
	p.delay = min(max(2*p.delay, chipRetryMinSX1255), chipRetryMaxSX1255)
}

// captureRate finds samples that come far faster than the configured chip
// makes them.
type captureRate struct {
	start  time.Time // zero: starts with the next read
	frames int
}

// tooFast takes a read of frames that ended at now. It reports, once for each
// chipRateWindowSX1255, whether they came too fast.
func (r *captureRate) tooFast(frames int, now time.Time) bool {
	if r.start.IsZero() {
		r.start = now
		return false
	}
	r.frames += frames
	if r.frames < chipRateWindowSX1255 {
		return false
	}
	took := now.Sub(r.start)
	fast := took*chipRateLimitSX1255 < time.Duration(r.frames)*time.Second/sampleRateSX1255
	*r = captureRate{start: now}
	return fast
}
