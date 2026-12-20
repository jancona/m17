package modem

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"sync"
	"time"

	"github.com/jancona/m17"

	"github.com/go-zeromq/zmq4"
	"go.bug.st/serial"
	"gopkg.in/ini.v1"
)

// CC1200 V2 commands
const (
	cc1200CmdPing = iota
	//SET
	cc1200CmdSetRXFreq
	cc1200CmdSetTXFreq
	cc1200CmdSetTXPower
	cc1200CmdSetReserved
	cc1200CmdSetFreqCorr
	cc1200CmdSetAFC
	cc1200CmdTXStart
	cc1200CmdRXStart
	cc1200CmdRXData
	cc1200CmdTXData
	cc1200CmdDbgEnable
	cc1200CmdDbgTxt
)

// The GET commands get a block of their own, so iota restarts at 0 and they
// number from 0x80 as in the firmware.
const (
	cc1200CmdGetIdent = iota + 0x80
	cc1200CmdGetCaps
	cc1200CmdGetRXFreq
	cc1200CmdGetTXFreq
	cc1200CmdGetTXPower
	cc1200CmdGetFreqCorr
	cc1200CmdGetBSBBuff
	cc1200CmdGetRSSI
)

const (
	cc1200ErrOK         = iota //all good
	cc1200ErrTrxPLL            //TRX PLL lock error
	cc1200ErrTrxSPI            //TRX SPI comms error
	cc1200ErrRange             //value out of range
	cc1200ErrCmdMalform        //malformed command
	cc1200ErrBusy              //busy!
	cc1200ErrBuffFull          //buffer full
	cc1200ErrNOP               //nothing to do
	cc1200ErrOther
)

var errBadCmd = errors.New("bad command")

type commandV2 struct {
	cmd  byte
	size uint16
	data []byte
}

func newCommandV2FromBytes(buf []byte) (commandV2, error) {
	var ret commandV2
	ret.cmd = buf[0]
	_, err := binary.Decode(buf[1:3], binary.LittleEndian, &ret.size)
	if err != nil {
		return ret, fmt.Errorf("parse commandV2 size: %v", err)
	}
	if ret.size < 4 || ret.size > 963 {
		return ret, errBadCmd
	}
	// Heuristics to detect bad commands
	switch {
	// All commands the firmware sends as of Dec. 2025
	case ret.cmd == cc1200CmdPing && ret.size == 7:
		fallthrough
	case ret.cmd == cc1200CmdSetRXFreq && ret.size == 4:
		fallthrough
	case ret.cmd == cc1200CmdSetTXFreq && ret.size == 4:
		fallthrough
	case ret.cmd == cc1200CmdSetTXPower && ret.size == 4:
		fallthrough
	case ret.cmd == cc1200CmdSetFreqCorr && ret.size == 4:
		fallthrough
	case ret.cmd == cc1200CmdSetAFC && ret.size == 4:
		fallthrough
	case ret.cmd == cc1200CmdTXStart && ret.size == 4:
		fallthrough
	case ret.cmd == cc1200CmdRXStart && ret.size == 4:
		fallthrough
	case ret.cmd == cc1200CmdRXData && ret.size == 963:
		fallthrough
	case ret.cmd == cc1200CmdTXData && ret.size == 4:
		fallthrough
	// case ret.cmd == cc1200CmdDbgEnable && ret.size == 4:
	// 	fallthrough
	case ret.cmd == cc1200CmdDbgTxt && ret.size <= 131:
		fallthrough
	case ret.cmd == cc1200CmdGetIdent && ret.size <= 131:
		fallthrough
	case ret.cmd == cc1200CmdGetCaps && ret.size <= 4:
		fallthrough
	case ret.cmd == cc1200CmdGetRXFreq && ret.size <= 7:
		fallthrough
	case ret.cmd == cc1200CmdGetTXFreq && ret.size <= 7:
		fallthrough
	// case ret.cmd == cc1200CmdGetTXPower  && ret.size <= :
	// 	fallthrough
	// case ret.cmd == cc1200CmdGetFreqCorr  && ret.size <= :
	// 	fallthrough
	case ret.cmd == cc1200CmdGetBSBBuff && ret.size <= 4:
		fallthrough
	case ret.cmd == cc1200CmdGetRSSI && ret.size <= 4:
		ret.data = make([]byte, ret.size-3)
		copy(ret.data, buf[3:])
		return ret, nil
	default:
		return ret, errBadCmd
	}
}

func newCommandV2(cmd byte, data []byte) commandV2 {
	var ret commandV2
	ret.cmd = cmd
	ret.size = uint16(len(data) + 3)
	ret.data = data
	// log.Printf("[DEBUG] newCommandV2(%d, [% x]): %v", cmd, data, ret)
	return ret
}

func (c commandV2) Bytes() ([]byte, error) {
	ret := make([]byte, c.size)
	ret[0] = c.cmd
	_, err := binary.Encode(ret[1:3], binary.LittleEndian, c.size)
	if err == nil {
		copy(ret[3:], c.data)
	}
	return ret, err
}
func (c commandV2) String() string {
	return fmt.Sprintf("cmd: %d, size: %d, data: [% x]", c.cmd, c.size, c.data)
}

const (
	txIdleCC1200 = iota
	txActiveCC1200
)

// txTimeout must be greater than this!
const endTXWait = 8 * m17.FrameTime
const txTimeout = endTXWait + 2*m17.FrameTime

// txStallCC1200 is how long a voice stream may go without a frame before the
// transmission is ended with an EOT. A reflector stream whose last frame never
// comes would otherwise run on until the safety timeout switched TX off, with
// no EOT for receivers. A frame that comes within it continues the stream.
// Reflector frames often arrive up to about 270 ms apart, which the modem's
// buffer rides through, so it is longer than the SX1255's. It stays under
// txTimeout, which endStalledStream resets before it writes the EOT.
const txStallCC1200 = 8 * m17.FrameTime

// packetEndMargin is how long TX stays on after a packet's last symbol should
// have gone out: the modem starts sending a few tens of ms after the first
// write, and switching off sooner clips the EOT.
const packetEndMargin = 2 * m17.FrameTime

// cc1200TXBlock is the number of baseband samples, one byte each, in a TX-data
// command: 40 ms. The firmware takes no other size (its BSB_SIZE).
const cc1200TXBlock = samplesPerSecond * int(m17.FrameTime/time.Millisecond) / 1000

// cc1200RXBlock is the number of samples, one byte each, in an RX-data message
// from the modem: 40 ms.
const cc1200RXBlock = 960

// cc1200RXWait returns how long to wait, having read the header of an RX-data
// message, before reading its samples.
//
// The modem sends the message in one go, which takes about 21 ms at 460800
// baud, and a read returns as soon as there is anything to return, about 8
// bytes. Reading all the while takes some 3000 reads a second. Nothing can be
// done with the samples until the last has arrived, so wait until they should
// have, and then read them together.
//
// The wait is at most half the time between messages. That way the receiver
// keeps up, and catches up after a delay, even if the port is faster than its
// Speed setting says, as a USB one may be.
func cc1200RXWait(baudRate int) time.Duration {
	const most = cc1200RXBlock * time.Second / samplesPerSecond / 2
	if baudRate <= 0 {
		return 0
	}
	// 10 bits to a byte: start, 8 data, stop
	return min(cc1200RXBlock*10*time.Second/time.Duration(baudRate), most)
}

// Values calculated by SP5WWP to apply a 48us pre-emphasis
var iirBParam = []float64{2.8233128196365653, -1.0349763850514728}
var iirAParam = []float64{1.0, 0.7883364345850924}

type gpioLine interface {
	SetValue(value int) error
	Close() error
}

type CC1200 struct {
	modem     io.ReadWriteCloser
	rxWait    time.Duration  // see cc1200RXWait
	rxSamples *rxQueue[byte] // from the modem, one int8 each
	txMod     *BasebandModulator
	frameSink func(typ uint16, softBits []m17.SoftBit)

	mutex     sync.Mutex
	txState   int         // protected by mutex
	txPending []byte      // baseband short of a whole block; only the transmitting goroutine uses it
	txTimer   *time.Timer // safety timeout: switches TX off if no data is sent
	txDrained time.Time   // when the modem's TX buffer will have played out

	cmdSource  chan commandV2
	nRST       gpioLine
	boot0      gpioLine
	debugLog   *os.File
	lastTXData time.Time
	ident      string

	// txStreamMutex serializes TransmitVoiceStream and endStalledStream, and
	// guards the fields below it.
	txStreamMutex sync.Mutex
	txStreamID    uint16      // stream being transmitted
	txSource      string      // who it is from; see streamSource
	txLICH        lichCounter // its LICH_CNT
	txLastFN      uint16      // frame number of its last frame written
	txLastFrame   time.Time   // when that frame was written
	txStallTimer  *time.Timer // ends the stream if no frame follows; see txStallCC1200
}

// cc1200Config is the CC1200 HAT's [Modem] settings.
type cc1200Config struct {
	port                     string
	speed, nRSTPin, boot0Pin int
	zmqPort                  int
}

// cc1200Settings reads and checks the CC1200 HAT's [Modem] settings: Speed,
// NRSTPin and Boot0Pin must be set.
func cc1200Settings(modemCfg *ini.Section) (cc1200Config, error) {
	var errs []error
	required := func(key string) int {
		v, err := modemCfg.Key(key).Int()
		if err != nil {
			errs = append(errs, fmt.Errorf("modem %s must be set to a whole number", key))
		}
		return v
	}
	c := cc1200Config{
		port:     modemCfg.Key("Port").String(),
		speed:    required("Speed"),
		nRSTPin:  required("NRSTPin"),
		boot0Pin: required("Boot0Pin"),
		zmqPort:  modemCfg.Key("ZMQPort").MustInt(),
	}
	return c, errors.Join(errs...)
}

func NewCC1200(
	rxFrequency uint32,
	txFrequency uint32,
	power int8,
	frequencyCorr int16,
	afc bool,
	modemCfg *ini.Section) (*CC1200, error) {
	st, err := cc1200Settings(modemCfg)
	if err != nil {
		return nil, err
	}
	port, baudRate, nRSTPin, boot0Pin, zmqPort := st.port, st.speed, st.nRSTPin, st.boot0Pin, st.zmqPort

	ret := &CC1200{
		rxWait:     cc1200RXWait(baudRate),
		rxSamples:  newRXQueue[byte]("CC1200", samplesPerSecond, time.Second),
		txMod:      NewBasebandModulator(),
		cmdSource:  make(chan commandV2, 1),
		lastTXData: time.Now(),
	}
	ret.initTX()

	log.Printf("[DEBUG] Opening modem")
	err = ret.gpioSetup(nRSTPin, boot0Pin)
	if err != nil {
		return nil, err
	}
	mode := &serial.Mode{
		BaudRate: baudRate,
	}
	ret.modem, err = serial.Open(port, mode)
	if err != nil {
		return nil, fmt.Errorf("modem open: %w", err)
	}
	var zmqSource chan byte
	if zmqPort > 0 {
		zmqSource = make(chan byte, samplesPerSecond)
		pub := zmq4.NewPub(context.Background())
		// defer pub.Close()
		err := pub.Listen(fmt.Sprintf("tcp://*:%d", zmqPort))
		if err != nil {
			log.Fatalf("Could not listen on ZeroMQ port %d: %v", zmqPort, err)
		}
		go func() {
			buf := make([]byte, 0, 2048)
			for {
				buf = append(buf, <-zmqSource)
				if len(buf) == 2048 {
					pub.Send(zmq4.NewMsg(buf))
					buf = make([]byte, 0, 2048)
				}
			}
		}()
	}

	go ret.processReceivedData(zmqSource)
	log.Printf("[DEBUG] ping()")
	_, err = ret.commandWithResponse(newCommandV2(cc1200CmdPing, []byte{}))
	if err != nil {
		return nil, fmt.Errorf("test PING: %w", err)
	}
	// The IDENT string is informational, so a modem that doesn't answer is
	// not an error.
	ret.ident, err = ret.getIdent()
	if err != nil {
		log.Printf("[WARN] getIdent: %v", err)
	} else {
		log.Printf("[INFO] CC1200 modem ident: %q", ret.ident)
	}
	// ret.debugLog, err = os.OpenFile("/home/jim/debug.sym", os.O_CREATE|os.O_WRONLY, 0644)
	// if err != nil {
	// 	log.Printf("[DEBUG] Failure opening debug log: %v", err)
	// } else {
	// 	log.Printf("[DEBUG] Opened debug log: %v", ret.debugLog)
	// }
	err = ret.setRXFreq(rxFrequency)
	if err != nil {
		return nil, fmt.Errorf("setRXFreq: %w", err)
	}
	err = ret.setTXFreq(txFrequency)
	if err != nil {
		return nil, fmt.Errorf("setTXFreq: %w", err)
	}
	err = ret.setTXPower(power)
	if err != nil {
		return nil, fmt.Errorf("setTXPower: %w", err)
	}
	err = ret.setFreqCorrection(frequencyCorr)
	if err != nil {
		return nil, fmt.Errorf("setFreqCorrection: %w", err)
	}
	err = ret.setAFC(afc)
	if err != nil {
		return nil, fmt.Errorf("setAFC: %w", err)
	}

	return ret, nil
}

func (m *CC1200) StartDecoding(sink func(typ uint16, softBits []m17.SoftBit)) {
	m.frameSink = sink
	rx, search := newCC1200RX(), newSymbolSearch(sink, basebandSPS)
	go m.rxSamples.run(func(samples []byte) { search.Process(rx.Process(samples)) })
}

func (m *CC1200) processReceivedData(zmqSource chan byte) {
	var buf []byte
	var prevCmd commandV2
	var badBuf []byte
	var badCnt int
	for {
		var n int
		var err error
		if badBuf == nil {
			buf = make([]byte, 3) // cmd + size
			n, err = io.ReadFull(m.modem, buf)
			if err != nil {
				log.Printf("[ERROR] Error reading cmd from modem: %v", err)
				break
			}
		} else {
			// Advance one byte and try again
			// Shift the last two bytes to the left and add an empty one to read into
			buf = append(buf[1:], 0)
			// Read buf[2] so now we have three again
			n, err = io.ReadFull(m.modem, buf[2:])
			if err != nil {
				log.Printf("[ERROR] Error reading cmd from modem: %v", err)
				break
			}
		}
		// buf has cmd + size but not data
		cmd, err := newCommandV2FromBytes(buf)
		if err == errBadCmd {
			// save the bad bytes to log them
			badBuf = append(badBuf, buf[3-n:]...)
			badCnt += n
			continue
		} else if err != nil {
			log.Printf("[ERROR] Error building command: %v", err)
			break
		}

		if cmd.cmd == cc1200CmdRXData {
			time.Sleep(m.rxWait)
		}
		_, err = io.ReadFull(m.modem, cmd.data)
		if err != nil {
			log.Printf("[ERROR] Error reading data from modem: %v", err)
			break
		}
		// if badCnt > 0 {
		// 	log.Printf("[ERROR] received %v bad bytes: [% x]\n    prev cmd: %v\n    next cmd: %v", badCnt, badBuf, prevCmd, cmd)
		// }
		badBuf = nil
		badCnt = 0
		prevCmd = cmd
		if cmd.cmd == cc1200CmdRXData {
			m.rxSamples.offer(cmd.data)
			if zmqSource != nil {
				for _, b := range cmd.data {
					select {
					case zmqSource <- b:
						// sent
					default:
						// pipeline is full, so drop it
					}
				}
			}
		} else {
			select {
			case m.cmdSource <- cmd:
			default:
				// Channel is full, so drop this cmd
				log.Printf("[ERROR] processReceivedData dropped cmd: %d, size: %d, prevCmd: %d, size: %d",
					cmd.cmd, cmd.size, prevCmd.cmd, prevCmd.size)
			}
		}
	}
}

// cc1200RXHzPerUnit converts the CC1200's IIR-filtered discriminator output
// to the Hz of deviation the shared baseband receiver takes. It is the ratio
// of the two receivers' matched-filter scalings, so the CC1200 decodes
// exactly as it did when it scaled by RXSymbolScalingCoeff itself; it is not
// an independent calibration of the chip.
const cc1200RXHzPerUnit = RXSymbolScalingCoeff / rxScalingCoeffHz

// cc1200TXUnitsPerHz converts baseband in Hz to the CC1200's CFM_TX_DATA_IN
// units: TXSymbolScalingCoeff × sqrt(5) per symbol unit, as before.
const cc1200TXUnitsPerHz = TXSymbolScalingCoeff / SymbolDeviationHz

// cc1200RX is the CC1200's receive chain:
//
//	modem samples → float64 → IIR filter → Hz → shared baseband receiver
type cc1200RX struct {
	samples  []float64
	iir      *IIRFilter
	hz       *Scaler[float64]
	baseband *basebandRX
}

func newCC1200RX() *cc1200RX {
	baseband, err := newBasebandRX(BasebandSampleRate)
	if err != nil {
		// BasebandSampleRate is a supported rate.
		panic(err)
	}
	return &cc1200RX{
		iir:      NewIIRFilter(iirBParam, iirAParam),
		hz:       NewScaler(cc1200RXHzPerUnit),
		baseband: baseband,
	}
}

// Process returns the symbols for a block of samples as the modem sends them,
// one int8 to a byte. They are overwritten by the next call.
func (rx *cc1200RX) Process(samples []byte) []float32 {
	rx.samples = rx.samples[:0]
	for _, b := range samples {
		rx.samples = append(rx.samples, float64(int8(b)))
	}
	return rx.baseband.Process(rx.hz.Process(rx.iir.Process(rx.samples)))
}

func (m *CC1200) setNRSTGPIO(set bool) error {
	if m.nRST == nil {
		// Emulation mode
		return nil
	}
	log.Printf("[DEBUG] setNRSTGPIO(%v)", set)
	if set {
		return m.nRST.SetValue(1)
	}
	return m.nRST.SetValue(0)
}

func (m *CC1200) setBoot0GPIO(set bool) error {
	if m.boot0 == nil {
		// Emulation mode
		return nil
	}
	log.Printf("[DEBUG] setBoot0GPIO(%v)", set)
	if set {
		return m.boot0.SetValue(1)
	}
	return m.boot0.SetValue(0)
}

// Reset the modem
func (m *CC1200) Reset() error {
	log.Print("[DEBUG] modem Reset()")
	err1 := m.setBoot0GPIO(false)
	err2 := m.setNRSTGPIO(false)
	time.Sleep(50 * time.Millisecond)
	err3 := m.setNRSTGPIO(true)
	errs := errors.Join(err1, err2, err3)
	if errs != nil {
		return fmt.Errorf("modem reset: %w", errs)
	}
	return nil
}

// Close the modem
// initTX sets up the transmit timers, stopped until there is something to send.
func (m *CC1200) initTX() {
	m.txTimer = time.AfterFunc(txTimeout, func() {
		log.Printf("[DEBUG] TX timeout")
		m.stopTX()
		m.Start()
	})
	m.txTimer.Stop()
	m.txStallTimer = time.AfterFunc(txStallCC1200, m.endStalledStream)
	m.txStallTimer.Stop()
	m.txState = txIdleCC1200
}

func (m *CC1200) Close() error {
	log.Print("[DEBUG] modem Close()")
	m.stopRX()
	m.stopTX()
	m.nRST.Close()
	m.boot0.Close()
	if m.debugLog != nil {
		m.debugLog.Close()
	}
	return m.modem.Close()
}

func (m *CC1200) TransmitPacket(p m17.Packet) error {
	log.Printf("[DEBUG] TransmitPacket: %v", p)
	m.stopRX()
	time.Sleep(2 * time.Millisecond)
	m.startTX()
	time.Sleep(10 * time.Millisecond)

	// writeSymbols returns once the modem has buffered the symbols, which
	// for a long packet is several hundred ms before they are on the air.
	// Count their samples, which include the filter's tail after the EOT, so
	// TX stays on until the last one has gone out.
	started := time.Now()
	sent := 0

	// Preamble, LSF, packet frames, EOT
	bursts, err := packetBursts(p)
	if err != nil {
		return err
	}
	for _, syms := range bursts {
		n, err := m.writeSymbols(syms)
		if err != nil {
			return fmt.Errorf("failed to send packet: %w", err)
		}
		sent += n
	}
	err = m.flushTXData()
	if err != nil {
		return fmt.Errorf("failed to send packet: %w", err)
	}
	log.Printf("[DEBUG] Finished TransmitPacket")
	onAir := started.Add(time.Duration(sent) * time.Second / samplesPerSecond)
	wait := time.Until(onAir.Add(packetEndMargin))
	m.txTimer.Reset(wait + txTimeout)
	time.Sleep(wait)
	log.Printf("[DEBUG] Finished TransmitPacket wait")
	m.stopTX()
	m.Start()
	return nil
}

func (m *CC1200) TransmitVoiceStream(sd m17.StreamDatagram) error {
	m.txStreamMutex.Lock()
	defer m.txStreamMutex.Unlock()
	// log.Printf("[DEBUG] TransmitVoiceStream id: %04x, fn: %04x, last: %v", sd.StreamID, sd.FrameNumber, sd.LastFrame)
	m.mutex.Lock()
	firstFrame := m.txState != txActiveCC1200
	m.mutex.Unlock()
	// Another stream can take over while one is on the air: a duplex
	// gateway repeating local RF over reflector audio. End the old stream so
	// receivers start the new one from its LSF, not from the LICH, and
	// don't see its frame numbers jump backwards.
	handover := !firstFrame && sd.StreamID != m.txStreamID
	m.txStreamID = sd.StreamID
	if handover {
		log.Printf("[DEBUG] Stream %04x takes over, sending EOT", sd.StreamID)
	}
	if firstFrame || handover {
		log.Printf("[DEBUG] Sending LSF for stream %x, lsf: %v", sd.StreamID, sd.LSF)
	}
	if sd.LastFrame {
		log.Printf("[DEBUG] Sending EOT for stream %04x, fn %04x", sd.StreamID, sd.FrameNumber)
	}
	// [EOT,] [preamble, LSF,] stream frame[, EOT]
	if firstFrame || handover {
		m.txLICH = 0
		m.txSource = streamSource(sd.LSF)
	}
	bursts, err := streamFrameBursts(sd, firstFrame, handover, m.txLICH.next())
	if err != nil {
		return err
	}
	if firstFrame {
		m.stopRX()
		time.Sleep(2 * time.Millisecond)
		m.startTX()
		time.Sleep(10 * time.Millisecond)
	}
	for _, syms := range bursts {
		_, err = m.writeSymbols(syms)
		if err != nil {
			return fmt.Errorf("failed to send stream: %w", err)
		}
	}
	if sd.LastFrame {
		err = m.flushTXData()
		if err != nil {
			return fmt.Errorf("failed to send stream: %w", err)
		}
		log.Printf("[DEBUG] Finished TransmitVoiceStream")
		time.Sleep(endTXWait)
		log.Printf("[DEBUG] Finished TransmitVoiceStream wait")
		m.stopTX()
		m.Start()
		return nil
	}
	m.txLastFN = sd.FrameNumber
	m.txLastFrame = time.Now()
	m.txStallTimer.Reset(txStallCC1200)
	return nil
}

// endStalledStream ends a voice stream whose frames have stopped coming
// without a last frame, as a reflector stream does when its last packet is
// lost or the sender never sends one. It sends an EOT so that receivers end
// the call, waits for it to go out, and switches TX off. A frame that comes
// later starts a fresh transmission, with preamble and LSF.
func (m *CC1200) endStalledStream() {
	m.txStreamMutex.Lock()
	defer m.txStreamMutex.Unlock()
	if time.Since(m.txLastFrame) < txStallCC1200 {
		// A frame came while this waited for the lock, and reset the timer.
		return
	}
	m.mutex.Lock()
	active := m.txState == txActiveCC1200
	m.mutex.Unlock()
	if !active {
		return
	}
	// The stall is being dealt with: keep the safety timeout for a write
	// that hangs, not for this.
	m.txTimer.Reset(txTimeout)
	log.Printf("[INFO] CC1200 stream %04x %s stopped after frame %04x without a last frame; ending it with an EOT",
		m.txStreamID, m.txSource, m.txLastFN&0x7fff)
	_, err := m.writeSymbols(m17.AppendEOT(nil))
	if err == nil {
		err = m.flushTXData()
	}
	if err != nil {
		log.Printf("[WARN] CC1200 EOT after stalled stream: %v", err)
	} else {
		// Stay on until what the modem has buffered, the EOT last, has gone
		// out, as TransmitPacket does.
		wait := time.Until(m.txDrained.Add(packetEndMargin))
		m.txTimer.Reset(wait + txTimeout)
		time.Sleep(wait)
	}
	m.stopTX()
	m.Start()
}

func (m *CC1200) startTX() error {
	log.Printf("[DEBUG] startTX()")
	// Drop what a transmission that was cut off left behind
	m.txPending = nil
	err := m.commandWithErrResponse(newCommandV2(cc1200CmdTXStart, []byte{1}))
	if err != nil {
		log.Printf("[ERROR] startTX(): %v", err)
		return fmt.Errorf("start TX: %w", err)
	}
	m.mutex.Lock()
	m.txState = txActiveCC1200
	m.mutex.Unlock()
	// log.Printf("[DEBUG] startTX() txTimer.Reset")
	m.txTimer.Reset(txTimeout)
	return nil
}

func (m *CC1200) stopTX() {
	log.Print("[DEBUG] modem stopTX()")
	m.mutex.Lock()
	// Only stop if we've started
	if m.txState == txActiveCC1200 {
		m.mutex.Unlock()
		// log.Print("[DEBUG] modem stopping TX")
		err := m.commandWithErrResponse(newCommandV2(cc1200CmdTXStart, []byte{0}))
		if err != nil {
			log.Printf("[ERROR] stopTX(): %v", err)
		}
		m.mutex.Lock()
		m.txState = txIdleCC1200
	}
	m.mutex.Unlock()
	// log.Printf("[DEBUG] stopTX() txTimer.Stop")
	m.txTimer.Stop()
	if m.txStallTimer != nil {
		m.txStallTimer.Stop()
	}
}

func (m *CC1200) setTXFreq(freq uint32) error {
	log.Printf("[DEBUG] setTXFreq(%v)", freq)
	data, err := binary.Append(nil, binary.LittleEndian, freq)
	if err != nil {
		return fmt.Errorf("encode set TX freq: %w", err)
	}

	cmd := newCommandV2(cc1200CmdSetTXFreq, data)
	err = m.commandWithErrResponse(cmd)
	if err != nil {
		return fmt.Errorf("send set TX freq: %w", err)
	}
	return nil
}

// txPowerByte encodes a TX power for the modem's CMD_SET_TX_POWER, which
// takes a signed byte in quarter-dB steps (the firmware accepts -16 to +14
// dBm, raw -64 to +56).
func txPowerByte(dbm int8) byte {
	return byte(int8(int(dbm) * 4))
}

func (m *CC1200) setTXPower(dbm int8) error {
	log.Printf("[DEBUG] setTXPower(%v)", dbm)
	cmd := newCommandV2(cc1200CmdSetTXPower, []byte{txPowerByte(dbm)})
	err := m.commandWithErrResponse(cmd)
	if err != nil {
		return fmt.Errorf("send set TX power: %w", err)
	}
	return nil
}

func (m *CC1200) Start() error {
	// log.Printf("[DEBUG] Start()")
	m.mutex.Lock()
	m.txState = txIdleCC1200
	m.mutex.Unlock()
	// log.Printf("[DEBUG] sending start cmd")
	err := m.commandWithErrResponse(newCommandV2(cc1200CmdRXStart, []byte{1}))
	if err != nil {
		log.Printf("[ERROR] Start(): %v", err)
		return fmt.Errorf("send set RX start error: %w", err)
	}
	// log.Printf("[DEBUG] end Start()")
	return nil
}

func (m *CC1200) stopRX() error {
	m.mutex.Lock()
	// Only stop if we've started
	if m.txState == txIdleCC1200 {
		m.mutex.Unlock()
		log.Printf("[DEBUG] stopRX()")
		err := m.commandWithErrResponse(newCommandV2(cc1200CmdRXStart, []byte{0}))
		if err != nil {
			log.Printf("[ERROR] stopRX(): %v", err)
			return fmt.Errorf("send set RX stop: %w", err)
		}
		m.mutex.Lock()
	}
	m.mutex.Unlock()
	return nil
}
func (m *CC1200) setRXFreq(freq uint32) error {
	log.Printf("[DEBUG] setRXFreq(%v)", freq)
	data, err := binary.Append(nil, binary.LittleEndian, freq)
	if err != nil {
		return fmt.Errorf("encode set RX freq: %w", err)
	}

	cmd := newCommandV2(cc1200CmdSetRXFreq, data)
	err = m.commandWithErrResponse(cmd)
	if err != nil {
		return fmt.Errorf("send set RX freq: %w", err)
	}
	return nil
}
func (m *CC1200) setAFC(afc bool) error {
	log.Printf("[DEBUG] setAFC(%v)", afc)
	var err error
	var a byte
	if afc {
		a = 1
	}
	cmd := newCommandV2(cc1200CmdSetAFC, []byte{a})
	err = m.commandWithErrResponse(cmd)
	if err != nil {
		return fmt.Errorf("send set AFC: %w", err)
	}
	return nil
}
func (m *CC1200) getIdent() (string, error) {
	log.Printf("[DEBUG] getIdent()")
	resp, err := m.commandWithResponse(newCommandV2(cc1200CmdGetIdent, []byte{}))
	if err != nil {
		return "", fmt.Errorf("send get ident: %w", err)
	}
	if resp.cmd != cc1200CmdGetIdent {
		return "", fmt.Errorf("unexpected response to get ident: %v", resp)
	}
	return string(resp.data), nil
}

// Ident returns the IDENT string the modem reported at startup, which names
// the hardware and its firmware version.
func (m *CC1200) Ident() string {
	return m.ident
}
func (m *CC1200) setFreqCorrection(corr int16) error {
	log.Printf("[DEBUG] setFreqCorrection(%v)", corr)
	data, err := binary.Append(nil, binary.LittleEndian, corr)
	if err != nil {
		return fmt.Errorf("encode set RX freq: %w", err)
	}
	cmd := newCommandV2(cc1200CmdSetFreqCorr, data)
	err = m.commandWithErrResponse(cmd)
	if err != nil {
		return fmt.Errorf("send set freq corr: %w", err)
	}
	return nil
}

// writeSymbols modulates symbols and sends the baseband to the modem in whole
// blocks. It returns the number of samples the symbols came to.
//
// A frame of symbols is one block, but an EOT also brings the filter's tail.
// Samples short of a block are held back for the next call, so that when one
// stream takes over from another, the new one's preamble follows the old one's
// tail directly. Padding there instead would leave an extra 40 ms in the
// modem's buffer for the rest of a live stream, about 320 ms by its EOT, which
// is all that endTXWait allows for. At the end of the transmission, flushTXData sends what is held back.
func (m *CC1200) writeSymbols(symbols []m17.Symbol) (int, error) {
	baseband := m.txMod.Modulate(symbols)
	for _, hz := range baseband {
		m.txPending = append(m.txPending, byte(int8(hz*cc1200TXUnitsPerHz)))
	}
	for len(m.txPending) >= cc1200TXBlock {
		block := m.txPending[:cc1200TXBlock]
		m.txPending = m.txPending[cc1200TXBlock:]
		err := m.writeTXBlock(block)
		if err != nil {
			return 0, err
		}
	}
	return len(baseband), nil
}

// flushTXData ends a transmission: it sends the samples writeSymbols held
// back, if any, with zeros (unmodulated carrier) to fill the block.
func (m *CC1200) flushTXData() error {
	if len(m.txPending) == 0 {
		return nil
	}
	block := make([]byte, cc1200TXBlock)
	copy(block, m.txPending)
	m.txPending = nil
	return m.writeTXBlock(block)
}

// writeTXBlock sends one block of cc1200TXBlock samples, waiting for room in
// the modem's buffer.
func (m *CC1200) writeTXBlock(buf []byte) error {
	if m.debugLog != nil {
		_, err := m.debugLog.Write(buf)
		if err != nil {
			log.Printf("[DEBUG] Failed to write to debug log: %v", err)
		}
	}
	since := time.Since(m.lastTXData)
	if since > 4*m17.FrameTime {
		log.Printf("[DEBUG] Last TX data sent %v ago", since.Round(time.Millisecond))
	}
	m.lastTXData = time.Now()
	cmd := newCommandV2(cc1200CmdTXData, buf)
	resp := byte(cc1200ErrBuffFull)
	for resp == cc1200ErrBuffFull {
		rc, err := m.commandWithResponse(cmd)
		if err != nil {
			return fmt.Errorf("commandWithResponse error: %w", err)
		}
		// log.Printf("[DEBUG] writeSymbols() txTimer.Reset")
		m.txTimer.Reset(txTimeout)
		resp = rc.data[0]
		if resp == cc1200ErrBuffFull {
			// log.Printf("[DEBUG] flow control")
			// Wait a bit, then retry
			time.Sleep(m17.FrameTime)
		}
	}
	if resp != cc1200ErrOK {
		return fmt.Errorf("writeSymbols response: %x", resp)
	}
	// The block plays out after those already buffered, or now if the
	// buffer has run dry.
	if now := time.Now(); m.txDrained.Before(now) {
		m.txDrained = now
	}
	m.txDrained = m.txDrained.Add(m17.FrameTime)
	return nil
}

func (m *CC1200) command(cmd commandV2) error {
	// log.Printf("[DEBUG] command(): %v", cmd)
	b, err := cmd.Bytes()
	if err != nil {
		return fmt.Errorf("command: %w", err)
	}
	// log.Printf("[DEBUG] modem.Write(): [% x]", b)
	_, err = m.modem.Write(b)
	if err != nil {
		log.Printf("[ERROR] modem.Write([% x]): %v", b, err)
		return fmt.Errorf("command: %w", err)
	}
	return nil
}
func (m *CC1200) commandWithResponse(cmd commandV2) (commandV2, error) {
	// log.Printf("[DEBUG] commandWithResponse() sending: %v", cmd)
	// clear old responses
	for more := true; more; {
		select {
		case c := <-m.cmdSource:
			log.Printf("[DEBUG] old response: %v", c)
			more = true
		default:
			more = false
		}
	}

	err := m.command(cmd)
	if err != nil {
		return commandV2{}, err
	}
	var resp commandV2
	select {
	case resp = <-m.cmdSource:
	case <-time.After(txTimeout / 2):
		err = fmt.Errorf("response to command %v timed out", cmd)
	}
	return resp, err
}
func (m *CC1200) commandWithErrResponse(cmd commandV2) error {
	// log.Printf("[DEBUG] commandWithErrResponse() sending: %v", cmd)
	var err error
	var respErr int
	respCmd, err := m.commandWithResponse(cmd)
	if err != nil {
		return fmt.Errorf("commandWithErrResponse error: %w", err)
	}
	// log.Printf("[DEBUG] respBuf: % x", respBuf)
	switch len(respCmd.data) {
	case 1:
		respErr = int(respCmd.data[0])
	case 4:
		_, err = binary.Decode(respCmd.data, binary.LittleEndian, respErr)
		if err != nil {
			return fmt.Errorf("parse modem response: %v", err)
		}
	default:
		return fmt.Errorf("unexpected response: %#v", respCmd)
	}
	if respErr != 0 {
		log.Printf("[ERROR] commandWithErrResponse: %x", respErr)
		return fmt.Errorf("modem response: %d", respErr)
	}
	return nil
}
