package modem

import (
	"errors"
	"fmt"
	"log"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jancona/m17"

	"gopkg.in/ini.v1"
)

// SX1255 TX state constants
const (
	txIdleSX1255   = iota
	txPacketSX1255 // TX PA enabled, transmitting
	txStreamSX1255
)

// txTimeoutSX1255 is the safety timeout — auto-disable TX PA if no data
// sent within this duration. Must be longer than the Drain + TX tail time.
const txTimeoutSX1255 = endTXWait + 2*m17.FrameTime

// txStallSX1255 is how long a voice stream may go without a frame before the
// transmission is ended with an EOT. A reflector stream whose last frame never
// comes would otherwise keep the PA on, with the playback buffer (131 ms)
// run dry, until the safety timeout switched it off with no EOT for receivers.
// It is longer than the buffer, so a frame that comes late but within it still
// continues the stream (recovering the playback device), and shorter than
// txTimeoutSX1255, which stays for a transmission that is truly stuck.
const txStallSX1255 = 6 * m17.FrameTime

// txTailSX1255 is how long TX stays on after the playback buffer has drained.
const txTailSX1255 = 2 * m17.FrameTime

// rxHoldoffSX1255 is how long a simplex receiver stays muted after the PA is
// switched off. Samples reach captureLoop up to an ALSA period (4096 frames,
// about 33 ms) after they were taken, plus scheduling delay, so a read just
// after the PA goes off can still hold the end of our own transmission.
const rxHoldoffSX1255 = 3 * m17.FrameTime

// SX1255 register addresses
const (
	regControlSX1255    = 0x00
	regRXFreqMSBSX1255  = 0x01
	regRXFreqMidSX1255  = 0x02
	regRXFreqLSBSX1255  = 0x03
	regTXFreqMSBSX1255  = 0x04
	regTXFreqMidSX1255  = 0x05
	regTXFreqLSBSX1255  = 0x06
	regVersionSX1255    = 0x07
	regTXDACGainSX1255  = 0x08
	regTXFilterBWSX1255 = 0x0A
	regTXDACTapsSX1255  = 0x0B
	regRXLNAPGASX1255   = 0x0C
	regRXBWFilterSX1255 = 0x0D
	regRXPLLBWSX1255    = 0x0E
	regLoopbackSX1255   = 0x10
	regPLLStatusSX1255  = 0x11
	regI2SRate0SX1255   = 0x12
	regI2SRate1SX1255   = 0x13
)

// What sx1255SetRate sets the I2S registers to; see there.
const (
	i2sRate0SX1255 = 0x22
	i2sRate1SX1255 = 0x2C
)

// SX1255 control register (0x00) bits
const (
	// modeRefEnableSX1255 powers the reference oscillator and PLL bias. Nothing
	// else in the chip clocks without it, including the I2S master output.
	modeRefEnableSX1255    = 0x01
	modeRXEnableSX1255     = 0x02
	modeTXEnableSX1255     = 0x04 // TX frontend
	modeDriverEnableSX1255 = 0x08 // PA driver

	// modeMaskSX1255 covers the bits above; the rest of 0x00 is reserved.
	modeMaskSX1255 = modeRefEnableSX1255 | modeRXEnableSX1255 | modeTXEnableSX1255 | modeDriverEnableSX1255
)

// pllLockTimeoutSX1255 bounds how long bring-up waits for the RX PLL to lock.
const pllLockTimeoutSX1255 = 500 * time.Millisecond

// txPLLLockTimeoutSX1255 bounds the TX PLL check in startTX. It is much shorter
// than the RX budget because it sits directly in front of the preamble on every
// transmission — the check is a diagnostic, so it must not delay a TX that is
// otherwise fine. One SPI readback is ~10 ms, and the PLL locks well inside this.
const txPLLLockTimeoutSX1255 = 100 * time.Millisecond

// SX1255 clock frequency (32 MHz crystal)
const clkFreqSX1255 = 32.0e6

// sampleRateSX1255 is the I2S sample rate from the SX1255 chip (125 kSa/s).
const sampleRateSX1255 = 125000

// Expected chip version
const expectedVersionSX1255 = 0x11

// sx1255Regs is the SX1255's register interface: a *spiDevice, but for tests.
type sx1255Regs interface {
	writeReg(addr, val byte) error
	readReg(addr byte) (byte, error)
	// writeRegNow and readRegNow skip the pause after the access; see
	// spiDevice.writeRegNow.
	writeRegNow(addr, val byte) error
	readRegNow(addr byte) (byte, error)
	close() error
}

// SX1255 implements the Modem interface for the SX1255 RF transceiver HAT.
// Unlike MMDVM and CC1200 modems which have on-board microcontrollers, the SX1255
// is a raw IQ analog front-end — all baseband DSP is performed in software.
//
// The SX1255 supports full-duplex operation: RX runs continuously even during TX.
// In simplex the receiver is on the transmit frequency and decodes our own
// transmission, so captured samples are discarded while TX is on.
type SX1255 struct {
	spi      sx1255Regs
	resetPin gpioLine

	// watch configures the chip again if it is reset; see sx1255_watch.go.
	// chipMutex keeps that apart from TX on and off and the AGC's gain
	// changes. It guards the fields below it, and is taken after txMutex.
	watch     chipWatchSX1255
	chipMutex sync.Mutex
	txOn      bool     // setTX has TX on
	agcGain   *agcGain // the last gain set by the AGC; nil if none

	// captDev is swapped out by captureLoop when it has to reopen a wedged
	// device, so it is guarded by captMutex. Use captureDevice()/setCaptureDevice().
	captMutex sync.Mutex
	captDev   pcmCapture

	playDev   pcmPlayback
	rxSamples *rxQueue[byte] // raw IQ, as read from ALSA
	frameSink func(typ uint16, softBits []m17.SoftBit)

	// TX state (full-duplex: RX never stops)
	txMutex sync.Mutex
	txCond  *sync.Cond
	txState int         // txIdleSX1255, txPacketSX1255 or txStreamSX1255  (protected by mutexs above)
	txTimer *time.Timer // safety timeout to disable TX PA

	// txStreamMutex serializes TransmitVoiceStream and endStalledStream, and
	// guards the fields below it.
	txStreamMutex sync.Mutex
	txStreamID    uint16      // stream being transmitted
	txSource      string      // who it is from; see streamSource
	txLICH        lichCounter // its LICH_CNT
	txLastFN      uint16      // frame number of its last frame written
	txLastFrame   time.Time   // when that frame was written
	txStallTimer  *time.Timer // ends the stream if no frame follows; see txStallSX1255

	// duplex leaves RX running during TX. Without it, captureLoop drops
	// samples taken before rxMutedUntil (Unix nanoseconds): startTX sets it to
	// the far future before enabling the PA, and stopTX sets it to the end of
	// the holdoff once the PA is off.
	duplex       bool
	rxMutedUntil atomic.Int64

	// txUnderruns counts the playback buffer running dry, for the summary of
	// the stream or packet being transmitted.
	txUnderruns atomic.Int32

	// TX DSP state — persists across writeSymbols calls within a transmission
	txMod       *BasebandModulator
	txResampler *RationalResampler
	txFMMod     *BatchFMModulator

	// Configuration
	rxFreq       uint32 // Hz, corrected
	txFreq       uint32
	spiPath      string
	gpioChip     string
	resetPinN    int
	alsaCapture  string
	alsaPlayback string
	captureCard  int    // ALSA card of the open capture device, -1 if unknown
	rawIQPath    string // if set, captureLoop dumps raw IQ here for off-line analysis
	rawIQSeconds int
	lnaGain      uint8
	pgaGain      uint8
	agc          *sx1255AGC // receive AGC; nil if off
	dacGain      int8
	mixerGain    float32
}

// Ident returns "SX1255". The HAT has no firmware of its own, and the chip
// version is checked at startup.
func (m *SX1255) Ident() string {
	return "SX1255"
}

// NewSX1255 creates and initializes an SX1255 modem from INI configuration.
func NewSX1255(
	rxFrequency uint32,
	txFrequency uint32,
	frequencyCorr int16,
	modemCfg *ini.Section,
	duplex bool,
) (*SX1255, error) {
	spiPath := modemCfg.Key("SPIDevice").MustString("/dev/spidev0.0")
	gpioChip := modemCfg.Key("GPIOChip").MustString("gpiochip0")
	resetPin := modemCfg.Key("ResetPin").MustInt(25)
	alsaCapture := modemCfg.Key("ALSACaptureDevice").MustString("")
	alsaPlayback := modemCfg.Key("ALSAPlaybackDevice").MustString("")
	lnaGain, pgaGain, agcOn := sx1255RXGainConfig(modemCfg)
	agcRelease := time.Duration(modemCfg.Key("AGCRelease").MustFloat64(agcReleaseSX1255.Seconds()) * float64(time.Second))
	if agcRelease < time.Second {
		agcRelease = time.Second
	}
	dacGain := modemCfg.Key("DACGain").MustInt(-3)
	mixerGain := modemCfg.Key("MixerGain").MustFloat64(-12)
	// Diagnostics: dump raw IQ for off-line analysis. ALSA hw devices are
	// exclusive, so arecord cannot read the SX1255 while the gateway holds it.
	rawIQPath := modemCfg.Key("RawIQCapture").MustString("")
	rawIQSeconds := modemCfg.Key("RawIQSeconds").MustInt(20)

	m := &SX1255{
		txState:      txIdleSX1255,
		rxFreq:       rxFrequency + uint32(frequencyCorr),
		txFreq:       txFrequency + uint32(frequencyCorr),
		duplex:       duplex,
		rxSamples:    newRXQueue[byte]("SX1255", sampleRateSX1255*bytesPerIQSX1255, 500*time.Millisecond),
		spiPath:      spiPath,
		gpioChip:     gpioChip,
		resetPinN:    resetPin,
		alsaCapture:  alsaCapture,
		alsaPlayback: alsaPlayback,
		captureCard:  -1,
		rawIQPath:    rawIQPath,
		rawIQSeconds: rawIQSeconds,
		lnaGain:      lnaGain,
		pgaGain:      pgaGain,
		dacGain:      int8(dacGain),
		mixerGain:    float32(mixerGain),
	}
	m.txCond = sync.NewCond(&m.txMutex)
	m.watch.init() // before the capture goroutine starts, too
	if agcOn {
		// Before the capture goroutine starts, which feeds it
		m.agc = newSX1255AGC()
	}

	// Open SPI
	var err error
	spi, err := openSPI(spiPath)
	if err != nil {
		return nil, fmt.Errorf("SX1255 open SPI: %w", err)
	}
	m.spi = spi

	// Setup GPIO
	err = m.gpioSetup(gpioChip, resetPin)
	if err != nil {
		m.spi.close()
		return nil, fmt.Errorf("SX1255 GPIO setup: %w", err)
	}

	err = m.bringUp()
	if err != nil {
		m.spi.close()
		return nil, err
	}

	// Open ALSA capture device and build RX DSP pipeline
	err = m.openALSACapture()
	if err != nil {
		m.spi.close()
		return nil, fmt.Errorf("SX1255 ALSA capture: %w", err)
	}

	// Open ALSA playback device for TX
	err = m.openALSAPlayback()
	if err != nil {
		m.spi.close()
		return nil, fmt.Errorf("SX1255 ALSA playback: %w", err)
	}

	m.initTX()

	if m.agc != nil {
		// From here on the AGC owns the receive gains. LNAGain and PGAGain
		// are the most it uses, the PGA taken as at least 24 dB.
		go m.agc.run(m.lnaGain, m.pgaGain, agcRelease, m.setAGCGain)
	}
	go m.watchChip(m.bringUp)

	log.Printf("[INFO] SX1255 modem initialized: RX=%d Hz, TX=%d Hz, ALSA Capture=%s, ALSA Playback=%s", rxFrequency, txFrequency, alsaCapture, alsaPlayback)
	return m, nil
}

// sx1255RXGainConfig reads the receive gains and whether the AGC is on. With
// the AGC the gains are the most it uses, and their defaults are the most
// sensitive setting, LNA 48 and PGA 24 dB, instead of the compromise used
// without it.
func sx1255RXGainConfig(modemCfg *ini.Section) (lna, pga uint8, agc bool) {
	agc = modemCfg.Key("AGC").MustBool(false)
	lnaDefault, pgaDefault := uint(24), uint(0)
	if agc {
		lnaDefault, pgaDefault = 48, 24
	}
	set := func(k string) bool { return strings.TrimSpace(modemCfg.Key(k).String()) != "" }
	lna, pga = uint8(lnaDefault), uint8(pgaDefault)
	if set("LNAGain") {
		lna = uint8(modemCfg.Key("LNAGain").MustUint(lnaDefault))
	}
	if set("PGAGain") {
		pga = uint8(modemCfg.Key("PGAGain").MustUint(pgaDefault))
	}
	return lna, pga, agc
}

// initTX sets up the TX DSP pipeline and the transmit timers.
func (m *SX1255) initTX() {
	m.txMod = NewBasebandModulator()
	m.txResampler = NewRationalResampler(125, 24) // 24 kSa/s → 125 kSa/s
	m.txFMMod = NewBatchFMModulator(float64(sampleRateSX1255))

	// TX safety timer: auto-disable TX PA on timeout
	m.txTimer = time.AfterFunc(txTimeoutSX1255, func() {
		log.Printf("[WARN] SX1255 TX timeout — auto-disabling TX PA")
		m.stopTX()
	})
	m.txTimer.Stop() // don't start until we actually TX
	m.txStallTimer = time.AfterFunc(txStallSX1255, m.endStalledStream)
	m.txStallTimer.Stop()
}

// bringUp configures the chip, at startup and after it was reset, and waits
// until it clocks the I2S bus.
func (m *SX1255) bringUp() error {
	// Reset and configure the chip, then confirm the RX PLL actually locked.
	// The SX1255 is the I2S bus master, so an unlocked RX PLL means no BCLK/WS
	// and an ALSA capture device that can never deliver a sample — better to
	// fail loudly here than to run for hours looking healthy but deaf.
	if err := m.configure(m.rxFreq, m.txFreq); err != nil {
		return err
	}
	if !m.sx1255WaitPLLLock(false, pllLockTimeoutSX1255) {
		log.Print("[WARN] SX1255 RX PLL not locked, retrying reset and configuration")
		if err := m.configure(m.rxFreq, m.txFreq); err != nil {
			return err
		}
		if !m.sx1255WaitPLLLock(false, pllLockTimeoutSX1255) {
			return errors.New("SX1255 RX PLL failed to lock: chip is producing no I2S clock — check the reference oscillator and supply")
		}
	}
	// TX PLL lock is deliberately not checked here: the TX path is disabled
	// until startTX() enables it, so its PLL cannot be locked yet. It is
	// checked in startTX() instead.

	// Wait for the I2S clock to stabilize before using ALSA.
	// The SX1255 is the I2S bus master; the BCM2835 I2S peripheral (slave)
	// needs a stable BCLK/WS before it can synchronize. Without this delay,
	// the first ALSA reads fail with EIO because the peripheral hasn't
	// locked onto the external clock yet.
	log.Print("[DEBUG] Waiting 500ms for I2S clock to stabilize...")
	time.Sleep(500 * time.Millisecond)
	return nil
}

// configure resets the SX1255 and applies the full register configuration:
// frequencies, I2S sample rate, gains, and RX on / TX off. It is safe to call
// repeatedly — bring-up retries it if the RX PLL does not lock the first time.
func (m *SX1255) configure(rxFreq, txFreq uint32) error {
	if err := m.sx1255Init(); err != nil {
		return fmt.Errorf("SX1255 init: %w", err)
	}
	if err := m.sx1255SetRXFreq(rxFreq); err != nil {
		return fmt.Errorf("SX1255 set RX freq: %w", err)
	}
	if err := m.sx1255SetTXFreq(txFreq); err != nil {
		return fmt.Errorf("SX1255 set TX freq: %w", err)
	}
	// Set sample rate (125 kSa/s)
	if err := m.sx1255SetRate(); err != nil {
		return fmt.Errorf("SX1255 set rate: %w", err)
	}

	// Gain failures are not fatal — the radio still works, just not at the
	// configured levels.
	if err := m.sx1255SetLNAGain(m.lnaGain); err != nil {
		log.Printf("[ERROR] SX1255 set LNA gain: %v", err)
	}
	if err := m.sx1255SetPGAGain(m.pgaGain); err != nil {
		log.Printf("[ERROR] SX1255 set PGA gain: %v", err)
	}
	if err := m.sx1255SetDACGain(m.dacGain); err != nil {
		log.Printf("[ERROR] SX1255 set DAC gain: %v", err)
	}
	if err := m.sx1255SetMixerGain(m.mixerGain); err != nil {
		log.Printf("[ERROR] SX1255 set mixer gain: %v", err)
	}

	if err := m.sx1255EnableRX(true); err != nil {
		return fmt.Errorf("SX1255 enable RX: %w", err)
	}
	// TX PA is disabled by default — it is enabled on demand by startTX()
	// when TransmitPacket or TransmitVoiceStream is called.
	if err := m.sx1255EnableTX(false); err != nil {
		log.Printf("[WARN] SX1255 disable TX: %v", err)
	}

	ctrlReg, _ := m.spi.readReg(regControlSX1255)
	log.Printf("[DEBUG] SX1255 control reg 0x00 = 0x%02X (ref_enable=%v, rx_enable=%v, tx_enable=%v, driver_enable=%v)",
		ctrlReg, ctrlReg&modeRefEnableSX1255 != 0, ctrlReg&modeRXEnableSX1255 != 0,
		ctrlReg&modeTXEnableSX1255 != 0, ctrlReg&modeDriverEnableSX1255 != 0)
	return nil
}

// sx1255WaitPLLLock polls the PLL status register until the requested PLL
// reports lock or timeout expires. readReg already paces itself at ~10 ms per
// access, so this polls at roughly that rate.
func (m *SX1255) sx1255WaitPLLLock(tx bool, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		txLocked, rxLocked := m.sx1255GetPLLStatus()
		if (tx && txLocked) || (!tx && rxLocked) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// StartDecoding registers the frame sink callback and starts the symbol processing goroutine.
func (m *SX1255) StartDecoding(sink func(typ uint16, softBits []m17.SoftBit)) {
	m.frameSink = sink
	rx, search := newSX1255RX(), newSymbolSearch(sink, basebandSPS)
	if m.agc != nil {
		rx.demod.dc.clip = dcClipSX1255
	}
	var seen uint32
	go m.rxSamples.run(func(raw []byte) {
		// The AGC raised the gain: the noise steps up, which the AFC must
		// not take for a carrier arriving (see FMDemodAFC.Rearm)
		if m.agc.raisedSince(&seen) {
			rx.demod.Rearm(afcRearmSX1255.Seconds() * sx1255DemodRate)
		}
		search.Process(rx.ProcessRaw(raw))
	})
}

// Start enables the RX path.
func (m *SX1255) Start() error {
	m.chipMutex.Lock()
	defer m.chipMutex.Unlock()
	return m.sx1255EnableRX(true)
}

// Reset performs a hardware reset of the SX1255 chip and re-initializes it.
//
// This deliberately leaves the chip quiescent — no frequencies, sample rate,
// gains, or RX/TX enable. It backs the "-reset" flag, which resets the hardware
// and exits, so leaving the chip in its post-reset default state is the point.
// Anything that wants a working radio afterwards should call configure().
func (m *SX1255) Reset() error {
	m.watch.stop() // it would configure the chip again
	m.chipMutex.Lock()
	defer m.chipMutex.Unlock()
	// sx1255Init begins with a hardware reset, so calling sx1255Reset first
	// would reset the chip twice.
	return m.sx1255Init()
}

// Close shuts down the SX1255 modem, releasing all resources.
func (m *SX1255) Close() error {
	m.watch.stop()
	if m.agc != nil {
		m.agc.stop()
	}
	m.stopTX()
	m.chipMutex.Lock()
	m.sx1255EnableRX(false)
	m.sx1255EnableTX(false)
	m.chipMutex.Unlock()
	if m.txTimer != nil {
		m.txTimer.Stop()
	}
	if m.txStallTimer != nil {
		m.txStallTimer.Stop()
	}
	if dev := m.captureDevice(); dev != nil {
		dev.Close()
	}
	if m.playDev != nil {
		m.playDev.Close()
	}
	if m.resetPin != nil {
		m.resetPin.Close()
	}
	if m.spi != nil {
		m.spi.close()
	}
	return nil
}

// startTX enables the SX1255 TX PA, resets DSP state, and starts the safety timer.
// In duplex RX keeps running; in simplex it is muted until stopTX.
func (m *SX1255) startTX(txState int) (bool, error) {
	if txState == txIdleSX1255 {
		return false, errors.New("cannot start txIdleSX1255")
	}
	m.txMutex.Lock()
	defer m.txMutex.Unlock()
	if m.txState == txState {
		// Already in the proper state, so this is not the first frame of a stream
		return false, nil
	}
	for m.txState != txIdleSX1255 {
		m.txCond.Wait() // blocks until Broadcast()
	}
	if m.watch.state.Load() == chipLostSX1255 {
		return false, errChipLostSX1255
	}
	log.Printf("[DEBUG] SX1255 TX on")

	// Return the ALSA playback device to PREPARED for a fresh transmission.
	// The stream state may be stale if time has passed since the last TX (or
	// since device open), and it may have xrun, so Drop() first — see
	// recoverALSA. If even that fails the device is wedged; reopen it.
	if err := recoverALSA(m.playDev); err != nil {
		log.Printf("[WARN] SX1255 ALSA playback recovery failed: %v, reopening device", err)
		// Hold on to the old handle until the reopen succeeds: openALSAPlayback
		// leaves m.playDev untouched on failure, so a failed reopen must not
		// leave a nil device behind for stopTX/Close to dereference.
		old := m.playDev
		if err := m.openALSAPlayback(); err != nil {
			return false, fmt.Errorf("SX1255 ALSA playback reopen: %w", err)
		}
		old.Close()
	}

	if !m.duplex {
		m.rxMutedUntil.Store(math.MaxInt64)
	}
	if m.agc != nil {
		m.agc.holdTX()
	}
	err := m.setTX(true)
	if err != nil {
		m.unmuteRX()
		if m.agc != nil {
			m.agc.releaseTX()
		}
		return false, fmt.Errorf("SX1255 enable TX: %w", err)
	}

	// Now that the TX path is powered its PLL should lock. If it does not, the
	// chip is not transmitting on frequency — and a supply that browns out when
	// the PA switches on can also stall the I2S master clock, which shows up
	// downstream as playback underruns.
	if !m.sx1255WaitPLLLock(true, txPLLLockTimeoutSX1255) {
		log.Print("[WARN] SX1255 TX PLL not locked after enabling TX — check the supply and antenna load")
	}

	// Reset TX DSP state for clean waveform start
	m.txMod.Reset()
	m.txResampler.Reset()
	m.txFMMod.Reset()

	m.txState = txState
	m.txTimer.Reset(txTimeoutSX1255)
	return true, nil
}

// stopTX drains the ALSA playback buffer, disables the SX1255 TX PA,
// and stops the safety timer. Drain() blocks until all buffered samples
// have been played out, then transitions the stream to SETUP state —
// ready for a clean Prepare() on the next transmission.
func (m *SX1255) stopTX() {
	m.txMutex.Lock()
	defer m.txMutex.Unlock()
	if m.txState == txIdleSX1255 {
		return
	}
	m.txState = txIdleSX1255
	m.txCond.Broadcast() // wake all waiting start() calls
	log.Print("[DEBUG] SX1255 TX off")

	// Drain waits for all buffered samples to play out, then the stream
	// transitions to SETUP state — ready for a clean Prepare() next time.
	if m.playDev != nil {
		if err := m.playDev.Drain(); err != nil {
			log.Printf("[WARN] SX1255 ALSA playback drain: %v", err)
		}
	}
	// The drain has already waited for the EOT to go out; allow a margin for
	// the last samples still in the I2S path. This used to sleep until
	// endTXWait after stopTX was called, which left about 200 ms of bare
	// carrier after every transmission.
	time.Sleep(txTailSX1255)
	if err := m.setTX(false); err != nil {
		log.Printf("[WARN] SX1255 disable TX: %v", err)
	}
	m.unmuteRX()
	if m.agc != nil {
		m.agc.releaseTX()
	}
	if m.txTimer != nil {
		m.txTimer.Stop()
	}
	if m.txStallTimer != nil {
		m.txStallTimer.Stop()
	}
}

// unmuteRX lets a simplex receiver hear again once the holdoff has passed.
func (m *SX1255) unmuteRX() {
	if !m.duplex {
		m.rxMutedUntil.Store(time.Now().Add(rxHoldoffSX1255).UnixNano())
	}
}

// rxMuted reports whether captured samples should be discarded because
// a simplex transmission is on the air or has only just ended.
func (m *SX1255) rxMuted() bool {
	return time.Now().UnixNano() < m.rxMutedUntil.Load()
}

// TransmitPacket sends a packet over RF.
func (m *SX1255) TransmitPacket(p m17.Packet) error {
	_, err := m.startTX(txPacketSX1255)
	defer m.stopTX()
	if err != nil {
		return err
	}
	time.Sleep(10 * time.Millisecond) // TX PA settle time

	// Preamble, LSF, packet frames, EOT
	bursts, err := packetBursts(p)
	if err != nil {
		return err
	}
	m.txUnderruns.Store(0)
	err = m.sx1255WriteBursts(bursts, true, func() string { return "part of a packet " + packetSource(p.LSF) })
	if n := m.txUnderruns.Swap(0); n > 0 {
		// A packet's frames are all made before they are written, so only
		// a busy CPU makes it late.
		log.Printf("[WARN] SX1255 transmit buffer ran dry %s during a packet %s: the gateway fell behind",
			times(n), packetSource(p.LSF))
	}
	if err != nil {
		return fmt.Errorf("failed to send packet: %w", err)
	}
	return nil
}

// TransmitVoiceStream sends a voice stream frame over RF.
func (m *SX1255) TransmitVoiceStream(sd m17.StreamDatagram) error {
	m.txStreamMutex.Lock()
	defer m.txStreamMutex.Unlock()
	firstFrame, err := m.startTX(txStreamSX1255)
	if errors.Is(err, errChipLostSX1255) {
		// Drop the frame. The loss is logged already, and an error would be
		// for every frame; the stream starts once the chip is back.
		return nil
	}
	if err != nil {
		return err
	}
	// Another stream can take over while one is on the air: a duplex
	// gateway repeating local RF over reflector audio. End the old stream so
	// receivers start the new one from its LSF, not from the LICH, and
	// don't see its frame numbers jump backwards.
	handover := !firstFrame && sd.StreamID != m.txStreamID
	if handover {
		m.logUnderruns()
		log.Printf("[DEBUG] SX1255 stream %04x takes over from %04x, sending EOT", sd.StreamID, m.txStreamID)
	}
	m.txStreamID = sd.StreamID
	if firstFrame {
		time.Sleep(10 * time.Millisecond) // TX PA settle time
	}

	// [EOT,] [preamble, LSF,] stream frame[, EOT]
	if firstFrame || handover {
		m.txLICH = 0
		m.txSource = streamSource(sd.LSF)
		m.txUnderruns.Store(0)
		log.Printf("[DEBUG] SX1255 transmitting stream %04x %s from frame %04x",
			sd.StreamID, m.txSource, sd.FrameNumber&0x7fff)
	}
	bursts, err := streamFrameBursts(sd, firstFrame, handover, m.txLICH.next())
	if err != nil {
		m.stopTX()
		return err
	}
	err = m.sx1255WriteBursts(bursts, firstFrame, func() string {
		return fmt.Sprintf("frame %04x of stream %04x %s", sd.FrameNumber&0x7fff, sd.StreamID, m.txSource)
	})
	if err != nil {
		m.stopTX()
		return fmt.Errorf("failed to send stream: %w", err)
	}

	if sd.LastFrame {
		m.logUnderruns()
		m.stopTX()
		return nil
	}
	m.txLastFN = sd.FrameNumber
	m.txLastFrame = time.Now()
	if m.txStallTimer != nil {
		m.txStallTimer.Reset(txStallSX1255)
	}
	return nil
}

// logUnderruns sums up, at INFO, the times the playback buffer ran dry
// while the stream being transmitted was sent, if it did. Each time is
// logged at DEBUG. Must be called with txStreamMutex held.
func (m *SX1255) logUnderruns() {
	if n := m.txUnderruns.Swap(0); n > 0 {
		log.Printf("[INFO] SX1255 stream %04x %s: the transmit buffer ran dry %s, when frames came late",
			m.txStreamID, m.txSource, times(n))
	}
}

// endStalledStream ends a voice stream whose frames have stopped coming
// without a last frame, as a reflector stream does when its last packet is
// lost or the sender never sends one. It sends an EOT so that receivers
// end the call, and switches the PA off. A frame that comes later starts a
// fresh transmission, with preamble and LSF.
func (m *SX1255) endStalledStream() {
	m.txStreamMutex.Lock()
	defer m.txStreamMutex.Unlock()
	if time.Since(m.txLastFrame) < txStallSX1255 {
		// A frame came while this waited for the lock, and reset the timer.
		return
	}
	m.txMutex.Lock()
	streaming := m.txState == txStreamSX1255
	m.txMutex.Unlock()
	if !streaming {
		return
	}
	dry := ""
	if n := m.txUnderruns.Swap(0); n > 0 {
		dry = fmt.Sprintf(" (the transmit buffer ran dry %s before that)", times(n))
	}
	log.Printf("[INFO] SX1255 stream %04x %s stopped after frame %04x without a last frame%s; ending it with an EOT",
		m.txStreamID, m.txSource, m.txLastFN&0x7fff, dry)
	// The playback buffer ran dry before the stall was noticed, so the device
	// has underrun. Restart it before writing, rather than have the write fail
	// and recover with a warning.
	if err := recoverALSA(m.playDev); err != nil {
		log.Printf("[WARN] SX1255 ALSA playback recovery before EOT failed: %v", err)
	} else if err := m.sx1255WriteBursts([][]m17.Symbol{m17.AppendEOT(nil)}, false, func() string {
		return fmt.Sprintf("the EOT of stream %04x %s", m.txStreamID, m.txSource)
	}); err != nil {
		log.Printf("[WARN] SX1255 EOT after stalled stream: %v", err)
	}
	m.stopTX()
}
