package modem

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"runtime"
	"syscall"
	"time"

	"github.com/jancona/m17"

	"github.com/jancona/alsa"
)

const (
	// channelsSX1255 is stereo (I=left, Q=right)
	channelsSX1255 = 2

	// bytesPerIQSX1255 is the size of one IQ sample: 2 channels of S32_LE.
	bytesPerIQSX1255 = channelsSX1255 * 4

	// captureBufferSizeSX1255 is the ALSA buffer size in frames.
	// Power of two for BCM2835 compatibility.
	captureBufferSizeSX1255 = 16384

	// capturePeriodSizeSX1255 is the ALSA period size in frames, for
	// playback, and for capture without the AGC.
	capturePeriodSizeSX1255 = 4096

	// captureReadFramesSX1255 is how many frames each capture read asks for:
	// 20 ms at the SX1255's true sample rate.
	captureReadFramesSX1255 = sampleRateSX1255 * 20 / 1000

	// agcPeriodSizeSX1255 and agcReadFramesSX1255 are the capture's period
	// and read size with the AGC on: 8 ms each. Samples reach the gateway a
	// period at a time, so the period bounds how soon the AGC can see a
	// strong signal arrive; see sx1255_agc.go. They are not used without the
	// AGC because they cost CPU: a single-core Pi that repeats in duplex
	// can't keep up with them.
	agcPeriodSizeSX1255 = 1024
	agcReadFramesSX1255 = sampleRateSX1255 * 8 / 1000

	// rxScalingCoeffSX1255 scales the RRC matched-filter output so that symbols
	// land on the ±1/±3 grid. It matters more than it looks: m17.SyncDistance
	// compares symbols to ±3 in absolute terms against a fixed threshold, so a
	// constellation that is a factor k off the grid carries a sync-distance
	// floor of 12·|k−1| before any noise, against thresholds of 4.5 and 5.0.
	//
	// Derived from TestSX1255Loopback, which feeds a signal built by this repo's
	// own TX DSP at the nominal ±2400 Hz through the receive chain. Because the
	// symbols going in are known exactly, the recovered constellation gives the
	// coefficient directly, with no channel, noise or unknown transmitter in the
	// path. The sweeps in TestSX1255CaptureSweep agree, favouring 1.10-1.24 on
	// both the synthetic reference and an off-air capture. Those figures were
	// for demodulation at 12.5 kSa/s; at the current 25 kSa/s the demodulator's
	// radians per sample halve, so the coefficient doubles (1.24 -> 2.48). The
	// loopback now implies 2.29 for a signal at exactly nominal deviation; 2.48
	// suits real transmitters, which tend to run a few percent low (an MMDVM
	// capture decodes at 0.05% BER with 2.48 and 0.4% with 2.29).
	//
	// The previous value of 1.54 put the constellation 24% high, spending ~2.9
	// of the sync-distance budget before a signal arrived — which strong signals
	// survive and marginal ones do not. That error was receive-side: the
	// transmitter was separately confirmed on air to be within ~2% of a
	// commercial radio, measured through the same receiver.
	rxScalingCoeffSX1255 = 2.48

	// sx1255DemodRate is the rate the SX1255 receiver demodulates FM at,
	// after decimating 125 kSa/s by 5.
	sx1255DemodRate = sampleRateSX1255 / 5

	// afcRearmSX1255 is how long the AFC's carrier trigger stays disarmed
	// after the AGC raises the gain (see FMDemodAFC.Rearm). The samples at
	// the new gain usually come through 30-50 ms after the receive goroutine
	// re-arms, but rxSamples holds up to 500 ms if the receive chain falls
	// behind. Gain only goes up after AGCRelease of quiet, so the cost is a
	// carrier keying up within this time of a release.
	afcRearmSX1255 = 400 * time.Millisecond

	// dcIdleSX1255 and dcCarrierSX1255 are the time constants of the DC
	// removal without and with a carrier (see ComplexDCRemoval). Preambles
	// last up to about 0.2 s, so in 2 s little of one is learned, and the
	// receiver still recovers within some 10 s if the DC level steps.
	dcIdleSX1255    = 80 * time.Millisecond
	dcCarrierSX1255 = 2 * time.Second

	// basebandDCAvgCntSX1255 is the averaging window of the software AFC, in
	// samples at the post-decimation rate (25 kSa/s). 4000 samples = 160 ms,
	// about four M17 frames. See newSX1255RXTuned for why this exists.
	//
	// Swept against the issue #6 capture (TestSX1255CaptureSweep): accepted
	// syncs rise from 13 with no correction to ~104 at 10 ms and ~124 at 1.6 s,
	// so the exact window matters little. The choice is a trade-off between
	// averaging over enough frames not to track the data (M17 is only roughly
	// DC-balanced over a frame) and converging early enough in an over to catch
	// the m17.LSF. 160 ms converges in about four frames.
	basebandDCAvgCntSX1255 = 4000

	// dcClipSX1255: with the AGC on, IQ samples of this magnitude or more are
	// left out of the IQ DC average (see ComplexDCRemoval): -6 dBFS, the most
	// the AGC leaves a signal at. Above it the receiver may be overloaded: it
	// compresses before it clips.
	dcClipSX1255 = 0.5

	// captureBackoffMinSX1255 and captureBackoffMaxSX1255 bound the retry delay
	// after a failed capture recovery, so an unrecoverable device (for example a
	// stopped I2S master clock) does not spin or flood the log.
	captureBackoffMinSX1255 = 100 * time.Millisecond
	captureBackoffMaxSX1255 = 2 * time.Second

	// captureReopenAfterSX1255 is the number of consecutive failed recoveries
	// after which the capture device is closed and reopened from scratch.
	captureReopenAfterSX1255 = 5
)

// logALSADevice reports what a device actually negotiated.
//
// The rate is advisory. NegotiateRate is deliberately skipped (see
// sx1255OpenCapture), so the driver resolves the open interval itself: a kernel
// patched to accept 125000 pins it there, while a stock bcm2835-i2s settles on
// its minimum. Either way the SX1255 is the I2S master and clocks the bus at
// sampleRateSX1255, and every ALSA threshold is counted in frames rather than
// seconds, so a rate the driver merely believes changes nothing — hence
// "advisory" rather than a warning about a mismatch.
//
// Buffer and period size are worth logging because they set the underrun
// margin: playback starts after one period and xruns after two buffers.
func logALSADevice(kind string, dev *alsa.Device, bufSize, periodSize int) {
	bf := dev.BufferFormat()
	rateNote := "advisory"
	if bf.Rate != sampleRateSX1255 {
		rateNote = fmt.Sprintf("advisory, differs from the SX1255's %d Hz", sampleRateSX1255)
	}
	log.Printf("[INFO] ALSA %s device opened: %s, %d channels, %v, buffer=%d, period=%d frames; driver rate %d Hz (%s)",
		kind, dev.Path, bf.Channels, bf.SampleFormat, bufSize, periodSize, bf.Rate, rateNote)
}

// pcmPlayback is the part of an ALSA playback device that the transmitter uses.
// It is an *alsa.Device, but for tests.
type pcmPlayback interface {
	Write(buf []byte, frames int) error
	Drain() error
	Drop() error
	Prepare() error
	Close()
}

// pcmCapture is the part of an ALSA capture device that captureLoop uses.
// It is an *alsa.Device, but for tests.
type pcmCapture interface {
	Read(buf []byte) error
	Drop() error
	Prepare() error
	Close()
}

// recoverALSA returns a device to the PREPARED state after an xrun.
//
// Device.Prepare() issues SNDRV_PCM_IOCTL_HW_PARAMS first, and the kernel only
// accepts that in the OPEN or SETUP state — from XRUN it fails with EBADFD
// ("file descriptor in bad state"). Drop() moves the stream to SETUP from any
// running or errored state, after which Prepare() is legal. Calling Prepare()
// alone can therefore never recover a stream that has actually xrun.
func recoverALSA(dev interface {
	Drop() error
	Prepare() error
}) error {
	if err := dev.Drop(); err != nil {
		return fmt.Errorf("ALSA drop: %w", err)
	}
	if err := dev.Prepare(); err != nil {
		return fmt.Errorf("ALSA prepare: %w", err)
	}
	return nil
}

// sx1255OpenCapture finds and opens an ALSA PCM capture device.
// deviceHint is the device Path (e.g., "/dev/snd/pcmC0D1c"), the device
// Title, or hw:CARD[,DEVICE]. If empty, the device is chosen by the rules in
// selectALSADevice.
func sx1255OpenCapture(deviceHint string, periodFrames int) (*alsa.Device, error) {
	cards, err := alsa.OpenCards()
	if err != nil {
		return nil, fmt.Errorf("ALSA open cards: %w", err)
	}
	defer alsa.CloseCards(cards)

	captureDevice, err := pickALSADevice(cards, false, deviceHint, -1)
	if err != nil {
		return nil, err
	}

	err = captureDevice.Open()
	if err != nil {
		return nil, fmt.Errorf("ALSA open capture device %s: %w", captureDevice.Path, err)
	}

	_, err = captureDevice.NegotiateChannels(channelsSX1255)
	if err != nil {
		captureDevice.Close()
		return nil, fmt.Errorf("ALSA negotiate channels: %w", err)
	}

	// Skip NegotiateRate. The SX1255 is the I2S master and clocks at
	// 125 kSa/s. After Open() + NegotiateChannels, the driver already
	// constrains the rate interval to [125000, 125000]. Calling
	// NegotiateRate triggers a refine ioctl that fails due to
	// interdependent buffer/period constraints even though the rate
	// itself is valid. Letting Prepare() commit the hwparams directly
	// works because it uses SNDRV_PCM_HW_PARAMS (not HW_REFINE).

	// Use S32_LE to match the genericstereoaudiocodec overlay's 32-bit TDM slot width.
	_, err = captureDevice.NegotiateFormat(alsa.S32_LE)
	if err != nil {
		captureDevice.Close()
		return nil, fmt.Errorf("ALSA negotiate format S32_LE: %w", err)
	}

	bufSize, err := captureDevice.NegotiateBufferSize(captureBufferSizeSX1255, 8192, 4096)
	if err != nil {
		log.Printf("[DEBUG] ALSA: buffer size negotiation failed: %v, using default", err)
		bufSize = 0
	}

	periodSize, err := captureDevice.NegotiatePeriodSize(periodFrames, 2048, 1024, 4096)
	if err != nil {
		log.Printf("[DEBUG] ALSA: period size negotiation failed: %v, using default", err)
		periodSize = 0
	}

	err = captureDevice.Prepare()
	if err != nil {
		captureDevice.Close()
		return nil, fmt.Errorf("ALSA prepare: %w", err)
	}

	logALSADevice("capture", captureDevice, bufSize, periodSize)
	return captureDevice, nil
}

// captureSizes returns the ALSA period and the read size for capture, in
// frames: short ones with the AGC, which has to see a strong signal soon after
// it arrives, and otherwise longer ones, which cost less CPU.
func (m *SX1255) captureSizes() (period, read int) {
	if m.agc != nil {
		return agcPeriodSizeSX1255, agcReadFramesSX1255
	}
	return capturePeriodSizeSX1255, captureReadFramesSX1255
}

// captureLoop reads IQ samples from ALSA and queues them, as they are, for the
// receive chain.
func (m *SX1255) captureLoop(dev pcmCapture) {
	// Pin this goroutine to an OS thread for real-time audio performance
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	// Optional raw IQ capture, for off-line analysis with the tools in
	// sx1255_capture_test.go. ALSA hw devices are exclusive, so arecord cannot
	// read the SX1255 while the gateway holds it — this is the only way to get a
	// capture that reflects the register configuration the gateway actually
	// applied. Opened here so it stays local to this goroutine: nothing else
	// touches it, so there is no shared state to guard.
	//
	// Bounded by duration: at 125 kSa/s stereo S32_LE this writes 1 MB/s, which
	// would fill a Pi's card in short order if left running.
	var rawIQ *os.File
	rawIQLeft := m.rawIQSeconds * sampleRateSX1255 * bytesPerIQSX1255
	if m.rawIQPath != "" {
		f, err := os.Create(m.rawIQPath)
		if err != nil {
			log.Printf("[ERROR] Cannot open raw IQ capture %s: %v", m.rawIQPath, err)
		} else {
			rawIQ = f
			log.Printf("[INFO] Writing %d s of raw IQ to %s (S32_LE stereo, %d Sa/s)",
				m.rawIQSeconds, m.rawIQPath, sampleRateSX1255)
		}
	}
	defer func() {
		if rawIQ != nil {
			rawIQ.Close()
		}
	}()
	// Deliberately not dev.NewBufferDuration(): that sizes from the rate the
	// driver negotiated, which is only 125000 on a kernel patched to accept it.
	// A stock bcm2835-i2s rejects 125000 and the kernel resolves the open
	// interval to its minimum (8000), which would make each read a 15th of the
	// audio we expect and multiply the syscall rate to match. Since the SX1255
	// is the I2S master the true rate is sampleRateSX1255 either way, so size
	// reads from that and ignore the driver's belief.
	periodFrames, readFrames := m.captureSizes()
	readBuf := make([]byte, readFrames*bytesPerIQSX1255)

	consecutiveErrors := 0
	backoff := captureBackoffMinSX1255
	var rate captureRate

	for {
		var err error
		if m.watch.state.CompareAndSwap(chipRestartSX1255, chipOKSX1255) {
			err = recoverALSA(dev)
			rate = captureRate{}
		}
		if err == nil {
			err = dev.Read(readBuf)
		}
		if err != nil {
			m.watch.request() // the chip may have been reset
			rate = captureRate{}
			consecutiveErrors++
			// Log the first few, then only occasionally: a dead I2S clock
			// produces one of these every read, indefinitely.
			if consecutiveErrors <= 3 || consecutiveErrors%50 == 0 {
				log.Printf("[WARN] ALSA capture read error (%d): %v", consecutiveErrors, err)
			}
			if rerr := recoverALSA(dev); rerr != nil {
				if consecutiveErrors <= 3 || consecutiveErrors%50 == 0 {
					log.Printf("[ERROR] ALSA capture recovery failed (%d): %v", consecutiveErrors, rerr)
				}
				// Recovery is not getting us anywhere — the device itself may
				// be wedged. Close and reopen it from scratch.
				if consecutiveErrors%captureReopenAfterSX1255 == 0 {
					newDev, oerr := sx1255OpenCapture(m.alsaCapture, periodFrames)
					if oerr != nil {
						log.Printf("[ERROR] ALSA capture reopen failed: %v", oerr)
					} else {
						log.Printf("[WARN] ALSA capture device reopened after %d errors", consecutiveErrors)
						dev.Close()
						dev = newDev
						m.setCaptureDevice(newDev)
					}
				}
			}
			time.Sleep(backoff)
			backoff = min(backoff*2, captureBackoffMaxSX1255)
			continue
		}
		if consecutiveErrors > 0 {
			log.Printf("[INFO] ALSA capture recovered after %d errors", consecutiveErrors)
		}
		consecutiveErrors = 0
		backoff = captureBackoffMinSX1255
		if rate.tooFast(readFrames, time.Now()) {
			m.watch.request()
		}

		if rawIQ != nil {
			n := min(len(readBuf), rawIQLeft)
			if _, werr := rawIQ.Write(readBuf[:n]); werr != nil {
				log.Printf("[ERROR] Raw IQ capture write failed: %v", werr)
				rawIQ.Close()
				rawIQ = nil
			} else if rawIQLeft -= n; rawIQLeft <= 0 {
				log.Printf("[INFO] Raw IQ capture complete: %s", m.rawIQPath)
				rawIQ.Close()
				rawIQ = nil
			}
		}

		// In simplex the receiver hears our own transmission. Dropping the
		// samples, rather than zeroing them, leaves the DC removal and AFC
		// estimates where they were before TX.
		// Those of a chip that was reset are no use, and come too fast.
		if m.rxMuted() || m.watch.state.Load() != chipOKSX1255 {
			if m.agc != nil {
				m.agc.discard()
			}
			continue
		}
		if m.agc != nil {
			m.agc.measure(readBuf, time.Now())
		}

		// This drops the samples if the receive chain has fallen too far
		// behind, rather than block the audio thread.
		m.rxSamples.offer(readBuf)
	}
}

// openALSACapture opens the ALSA capture device and starts the capture
// goroutine.
func (m *SX1255) openALSACapture() error {
	periodFrames, _ := m.captureSizes()
	dev, err := sx1255OpenCapture(m.alsaCapture, periodFrames)
	if err != nil {
		return err
	}
	m.setCaptureDevice(dev)
	m.captureCard = cardFromPath(dev.Path)

	go m.captureLoop(dev)

	return nil
}

// setCaptureDevice records the live capture device. captureLoop may swap the
// device out on reopen while Close() reads it from another goroutine, so the
// handle is guarded.
func (m *SX1255) setCaptureDevice(dev pcmCapture) {
	m.captMutex.Lock()
	defer m.captMutex.Unlock()
	m.captDev = dev
}

// captureDevice returns the live capture device, or nil if it is not open.
func (m *SX1255) captureDevice() pcmCapture {
	m.captMutex.Lock()
	defer m.captMutex.Unlock()
	return m.captDev
}

// sx1255OpenPlayback finds and opens an ALSA PCM playback device.
// deviceHint takes the same forms as for sx1255OpenCapture. Without one it
// prefers a device on preferCard, the card the capture device is on: the
// SX1255 card has both, and this keeps HDMI from being picked for transmit.
// The device is configured for S32_LE stereo at the I2S master rate (125 kSa/s).
func sx1255OpenPlayback(deviceHint string, preferCard int) (*alsa.Device, error) {
	cards, err := alsa.OpenCards()
	if err != nil {
		return nil, fmt.Errorf("ALSA open cards: %w", err)
	}
	defer alsa.CloseCards(cards)

	playbackDevice, err := pickALSADevice(cards, true, deviceHint, preferCard)
	if err != nil {
		return nil, err
	}

	err = playbackDevice.Open()
	if err != nil {
		return nil, fmt.Errorf("ALSA open playback device %s: %w", playbackDevice.Path, err)
	}

	_, err = playbackDevice.NegotiateChannels(channelsSX1255)
	if err != nil {
		playbackDevice.Close()
		return nil, fmt.Errorf("ALSA negotiate channels: %w", err)
	}

	// Skip NegotiateRate — see comment in sx1255OpenCapture.
	// The SX1255 I2S master clock constrains the rate to 125 kSa/s.

	_, err = playbackDevice.NegotiateFormat(alsa.S32_LE)
	if err != nil {
		playbackDevice.Close()
		return nil, fmt.Errorf("ALSA negotiate format S32_LE: %w", err)
	}

	bufSize, err := playbackDevice.NegotiateBufferSize(captureBufferSizeSX1255, 8192, 4096)
	if err != nil {
		log.Printf("[DEBUG] ALSA playback: buffer size negotiation failed: %v, using default", err)
		bufSize = 0
	}

	periodSize, err := playbackDevice.NegotiatePeriodSize(capturePeriodSizeSX1255, 2048, 1024)
	if err != nil {
		log.Printf("[DEBUG] ALSA playback: period size negotiation failed: %v, using default", err)
		periodSize = 0
	}

	err = playbackDevice.Prepare()
	if err != nil {
		playbackDevice.Close()
		return nil, fmt.Errorf("ALSA playback prepare: %w", err)
	}

	logALSADevice("playback", playbackDevice, bufSize, periodSize)
	return playbackDevice, nil
}

// openALSAPlayback opens the ALSA playback device for TX.
func (m *SX1255) openALSAPlayback() error {
	dev, err := sx1255OpenPlayback(m.alsaPlayback, m.captureCard)
	if err != nil {
		return err
	}
	m.playDev = dev
	return nil
}

// txStartBurstsSX1255 is how many bursts (40 ms each) are made before a
// transmission starts to play. Playback starts as soon as an ALSA period (33 ms)
// is written, so if the first burst were written alone, the next would have to
// be ready within 40 ms, which a slow core misses. Three fit in the 131 ms
// buffer, so writing them doesn't block.
const txStartBurstsSX1255 = 3

// sx1255WriteBursts converts bursts of M17 symbols to IQ samples and writes them
// to the ALSA playback device. start says that a transmission starts with them:
// the first txStartBurstsSX1255 are then written together. what says what
// the bursts are, for the log, such as "frame 002a of stream 0182 from
// N0CALL (local)".
func (m *SX1255) sx1255WriteBursts(bursts [][]m17.Symbol, start bool, what func() string) error {
	return m.modulateBursts(bursts, start, func(iq []complex128) error {
		if err := m.sx1255WriteIQ(iq, what); err != nil {
			return err
		}
		// Data is still flowing: push back the safety timeout. Without this a
		// packet longer than the timeout (about 8 frames) had its PA switched
		// off part way through.
		if m.txTimer != nil {
			m.txTimer.Reset(txTimeoutSX1255)
		}
		return nil
	})
}

// modulateBursts passes the IQ samples of bursts to write, a burst at a time
// but for those at the start of a transmission (see sx1255WriteBursts).
func (m *SX1255) modulateBursts(bursts [][]m17.Symbol, start bool, write func([]complex128) error) error {
	together := 1
	if start {
		together = txStartBurstsSX1255
	}
	for len(bursts) > 0 {
		n := min(together, len(bursts))
		var iq []complex128
		for _, syms := range bursts[:n] {
			iq = append(iq, m.modulate(syms)...)
		}
		if err := write(iq); err != nil {
			return err
		}
		bursts, together = bursts[n:], 1
	}
	return nil
}

// modulate converts M17 symbols to IQ samples via the TX DSP pipeline.
//
// Pipeline: symbols → BasebandModulator (RRC pulse shaping, Hz) → resample 24k→125k → FM mod → IQ
//
// The DSP state (pulse shaper, resampler, FM modulator) persists on the modem
// struct so that consecutive calls produce a continuous waveform.
func (m *SX1255) modulate(symbols []m17.Symbol) []complex128 {
	// 1. RRC pulse shaping: symbols → baseband in Hz at 24 kSa/s (5 sps).
	// Symbol ±3 produces ±2400 Hz deviation.
	baseband24k := m.txMod.Modulate(symbols)

	// 2. Rational resample: 24 kSa/s → 125 kSa/s (ratio 125/24)
	baseband125k := m.txResampler.Process(baseband24k)

	// 3. FM modulate: baseband → complex IQ at 125 kSa/s. The baseband is
	// already in Hz, so one unit is one Hz of deviation.
	return m.txFMMod.Modulate(baseband125k, 1.0)
}

// packIQ packs IQ samples as stereo S32_LE, the format of the playback device.
func packIQ(iq []complex128) []byte {
	const bytesPerFrame = 8 // 2 channels × 4 bytes (S32_LE)
	buf := make([]byte, len(iq)*bytesPerFrame)

	for i, sample := range iq {
		// Scale float64 [-1.0, 1.0] → int32, with clamping
		iVal := real(sample)
		qVal := imag(sample)

		// Clamp to prevent int32 overflow
		if iVal > 1.0 {
			iVal = 1.0
		} else if iVal < -1.0 {
			iVal = -1.0
		}
		if qVal > 1.0 {
			qVal = 1.0
		} else if qVal < -1.0 {
			qVal = -1.0
		}

		iSample := int32(iVal * 2147483647.0)
		qSample := int32(qVal * 2147483647.0)

		offset := i * bytesPerFrame
		binary.LittleEndian.PutUint32(buf[offset:offset+4], uint32(iSample))
		binary.LittleEndian.PutUint32(buf[offset+4:offset+8], uint32(qSample))
	}
	return buf
}

// sx1255WriteIQ writes IQ samples, of what (see sx1255WriteBursts), to the
// ALSA playback device.
func (m *SX1255) sx1255WriteIQ(iq []complex128, what func() string) error {
	buf := packIQ(iq)
	frames := len(iq)
	if m.watch.restartPlayback.Swap(false) {
		// If this fails, so does the write, which tries again
		_ = recoverALSA(m.playDev)
	}
	err := m.playDev.Write(buf, frames)
	if err != nil {
		if errors.Is(err, syscall.EPIPE) {
			// An underrun: the playback buffer (131 ms) played out before
			// this was written. On reflector voice that is usually a gap in
			// the stream from the network; a busy CPU can also do it. The
			// caller sums them up for the stream or packet.
			m.txUnderruns.Add(1)
			log.Printf("[DEBUG] SX1255 transmit buffer ran dry: %s came late", what())
		} else {
			log.Printf("[WARN] SX1255 playback write error at %s, recovering: %v", what(), err)
		}
		if perr := recoverALSA(m.playDev); perr != nil {
			log.Printf("[ERROR] ALSA playback recovery failed: %v", perr)
			return fmt.Errorf("ALSA playback recovery: %w", perr)
		}
		err = m.playDev.Write(buf, frames)
		if err != nil {
			return fmt.Errorf("ALSA playback write after recovery: %w", err)
		}
	}
	return nil
}

// sx1255RX is the SX1255's receive chain:
//
//	125 kSa/s complex IQ
//	→ Polyphase decimating FIR (125k → 25k, channel filter)
//	→ DC removal, slowed while a carrier is present
//	→ FM demodulator with AFC (complex IQ → real instantaneous frequency)
//	→ scale radians per sample to Hz
//	→ Rational resampler (25k → 24k, ratio 24/25)  } the shared baseband
//	→ RRC matched filter (5 sps at 24 kSa/s → symbols) } receiver, basebandRX
//
// It takes IQ rather than an ALSA device so the chain can also be driven from
// a recorded capture — see sx1255_capture_test.go.
type sx1255RX struct {
	iq       []complex128
	channel  *PolyphaseDecimator
	demod    *FMDemodAFC
	hz       *Scaler[float64]
	baseband *basebandRX
}

func newSX1255RX() *sx1255RX {
	return newSX1255RXTuned(basebandDCAvgCntSX1255, rxScalingCoeffSX1255)
}

// newSX1255RXTuned is newSX1255RX with the two empirical parameters exposed,
// so they can be swept against a recorded capture.
func newSX1255RXTuned(basebandDCAvgCnt int, scalingCoeff float64) *sx1255RX {
	// Polyphase decimating FIR: 125 kSa/s → 25 kSa/s
	// Channel filter: 12.5 kHz bandwidth at 125 kSa/s input
	//
	// Not 12.5 kSa/s: at that rate the complex band only spans ±6.25 kHz,
	// too little room around an M17 signal (about ±4.8 kHz) for the FM
	// demodulator, and a clean signal came out with about 2% bit errors.
	// At 25 kSa/s the same capture decodes with about 0.05%.
	//
	// The passband is rounded off, 1.5 dB down at 4 kHz: recordings of real
	// radios have fewer bit errors that way than with a flat one. Rounding it
	// more costs signals that are 2 kHz or more off frequency.
	channelTaps := softenFilter(designChannelFilter(12500, float64(sampleRateSX1255), 170),
		1.5, 4000, float64(sampleRateSX1255), 15)
	channel := NewPolyphaseDecimator(channelTaps, 5)

	// FM demodulator and software AFC: complex IQ → instantaneous frequency
	// (radians/sample) with the carrier offset removed.
	//
	// A receive/transmit carrier offset lands here as a constant offset on the
	// demodulated frequency. The complex DC removal cannot touch it: that
	// one clears LO leakage in the IQ, whereas a frequency error is DC *after*
	// demodulation. The SX1255 has no microcontroller and so no hardware AFC
	// (on CC1200 and MMDVM this is a firmware feature), which left this path
	// with no offset correction at all.
	//
	// It matters because m17.SyncDistance compares symbols to ±3 in absolute terms:
	// a bias of b symbol units adds 4·|b| to every sync distance, against
	// thresholds of 4.5 and 5.0. A capture from issue #6 showed −0.87 units
	// (≈ −700 Hz, only ~1.6 ppm at 431 MHz — ordinary crystal tolerance), which
	// spent 3.48 of that 4.5 budget and left the receiver unable to sync.
	//
	// The averaging window is a compromise: long enough not to track the data
	// (M17 is only DC-balanced over a frame or so), short enough to converge
	// early in an over. The estimate restarts when a carrier arrives, so it
	// converges within the preamble instead of starting from whatever the
	// idle noise averaged to (see FMDemodAFC). The power averages are about
	// 1 ms and 100 ms at 25 kSa/s. A count below 2 turns the AFC off.
	demod := NewFMDemodAFC(basebandDCAvgCnt, 25, 2500)
	demod.dc = NewComplexDCRemoval(dcIdleSX1255.Seconds()*sx1255DemodRate, dcCarrierSX1255.Seconds()*sx1255DemodRate)

	// Radians per sample → Hz of deviation, the unit of the shared baseband
	// receiver.
	hz := NewScaler(sx1255DemodRate / (2 * math.Pi))

	// No IIR pre-emphasis filter — that's CC1200-specific. The FM demodulator
	// output doesn't need the same compensation as the CC1200's baseband.

	// Shared baseband receiver: rational resampler 25 kSa/s → 24 kSa/s (ratio
	// 24/25), then RRC matched filter → symbols. scalingCoeff is per radian
	// per sample at sx1255DemodRate, so restate it per Hz.
	baseband, err := newBasebandRXScaled(sx1255DemodRate, scalingCoeff*2*math.Pi/sx1255DemodRate)
	if err != nil {
		// sx1255DemodRate is a supported rate.
		panic(err)
	}
	return &sx1255RX{channel: channel, demod: demod, hz: hz, baseband: baseband}
}

// ProcessRaw is Process for IQ as read from ALSA: stereo S32_LE, left=I,
// right=Q. The SX1255 data is MSB-aligned within 32-bit frames.
func (rx *sx1255RX) ProcessRaw(raw []byte) []float32 {
	rx.iq = rx.iq[:0]
	for ; len(raw) >= bytesPerIQSX1255; raw = raw[bytesPerIQSX1255:] {
		i := int32(binary.LittleEndian.Uint32(raw[0:4]))
		q := int32(binary.LittleEndian.Uint32(raw[4:8]))
		// Normalize int32 to float64 [-1.0, 1.0]
		rx.iq = append(rx.iq, complex(float64(i)/2147483648.0, float64(q)/2147483648.0))
	}
	return rx.Process(rx.iq)
}

// Process returns the symbols for a block of IQ. They are overwritten by the
// next call.
func (rx *sx1255RX) Process(iq []complex128) []float32 {
	return rx.baseband.Process(rx.hz.Process(rx.demod.Process(rx.channel.Process(iq))))
}
