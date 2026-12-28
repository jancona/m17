package modem

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jancona/m17"

	"go.bug.st/serial"
	"gopkg.in/ini.v1"
)

var (
	ErrMMDVMReadTimeout         = errors.New("read timeout")
	ErrUnsupportedModemProtocol = errors.New("unsupported MMDVM protocol version")
	ErrModemNAK                 = errors.New("modem returned NAK")
)

var mmdvmValidSpeeds = []int{1200, 2400, 4800, 9600, 19200, 38400, 57600, 115200, 230400, 460800}

const (
	mmdvmFrameStart   = 0xE0
	mmdvmGetVersion   = 0x00
	mmdvmGetStatus    = 0x01
	mmdvmSetConfig    = 0x02
	mmdvmSetMode      = 0x03
	mmdvmSetFrequency = 0x04

	mmdvmM17LinkSetup = 0x45
	mmdvmM17Stream    = 0x46
	mmdvmM17Packet    = 0x47
	mmdvmM17Lost      = 0x48
	mmdvmM17EOT       = 0x49

	mmdvmSerialData = 0x80

	mmdvmTransparent = 0x90
	// mmdvmQSOInfo     = 0x91

	mmdvmDebug1    = 0xF1
	mmdvmDebug2    = 0xF2
	mmdvmDebug3    = 0xF3
	mmdvmDebug4    = 0xF4
	mmdvmDebug5    = 0xF5
	mmdvmDebugDump = 0xFA
	mmdvmACK       = 0x70
	mmdvmNAK       = 0x7F

	mmdvmReadBufferLen = 2000

	mmdvmCapabilities1DSTAR  = 0x01
	mmdvmCapabilities1DMR    = 0x02
	mmdvmCapabilities1YSF    = 0x04
	mmdvmCapabilities1P25    = 0x08
	mmdvmCapabilities1NXDN   = 0x10
	mmdvmCapabilities1M17    = 0x20
	mmdvmCapabilities1FM     = 0x40
	mmdvmCapabilities2POCSAG = 0x01
	mmdvmCapabilities2AX25   = 0x02

	mmdvmModeIdle = 0
	// mmdvmModeDSTAR  = 1
	// mmdvmModeDMR    = 2
	// mmdvmModeYSF    = 3
	// mmdvmModeP25    = 4
	// mmdvmModeNXDN   = 5
	// mmdvmModePOCSAG = 6
	mmdvmModeM17 = 7

	// mmdvmModeFM = 10

	// mmdvmModeCW      = 98
	// mmdvmModeLockout = 99
	// mmdvmModeError   = 100
	// mmdvmModeQuit    = 110

	// mmdvmTagHeader = 0x00
	// mmdvmTagData   = 0x01
	// mmdvmTagLost   = 0x02
	// mmdvmTagEOT    = 0x03
)
const (
	mmdvmSerialStateStart = iota
	mmdvmSerialStateLength1
	mmdvmSerialStateLength2
	mmdvmSerialStateType
	mmdvmSerialStateData
)
const (
	mmdvmHWTypeMMDVM = iota
	mmdvmHWTypeDVMEGA
	mmdvmHWTypeMMDVM_ZUMSPOT
	mmdvmHWTypeMMDVM_HS_HAT
	mmdvmHWTypeMMDVM_HS_DUAL_HAT
	mmdvmHWTypeNANO_HOTSPOT
	mmdvmHWTypeNANO_DV
	mmdvmHWTypeD2RG_MMDVM_HS
	mmdvmHWTypeMMDVM_HS
	mmdvmHWTypeOPENGD77_HS
	mmdvmHWTypeSKYBRIDGE
)

type MMDVMConfig struct {
	duplex     bool
	rxInvert   bool
	txInvert   bool
	pttInvert  bool
	debug      bool
	txDCOffset int8
	txDelay    uint16 // ms; sent in 10 ms units
	rxLevel    float32
	rxDCOffset int8

	m17Enabled bool
	m17TXLevel float32
	m17TXHang  byte // seconds
}

type MMDVM struct {
	frameSink func(typ uint16, softBits []m17.SoftBit)
	config    MMDVMConfig

	// What it takes to open the port and set the modem up again.
	portName    string
	speed       int
	rxFrequency uint32
	txFrequency uint32
	rfLevel     byte // RF power for MMDVM_HS boards, 0-255 (sent with SetFrequency)
	openPort    func() (io.ReadWriteCloser, error)
	sleep       func(time.Duration)

	sendCmds chan []byte

	mutex sync.Mutex
	// protected by mutex
	port            io.ReadWriteCloser
	gone            bool // the port failed; reopening it
	exit            bool
	lastStatusCheck time.Time
	lastTXData      time.Time
	space           int
	maxSpace        int // most free M17 buffer space seen: an empty buffer
	ident           string
	// end protected by mutex

	// Stream being transmitted, whether it is still open (its last frame
	// not yet sent), its LICH_CNT, and when the next frame is due. Only
	// TransmitVoiceStream uses them.
	txStreamID   uint16
	txStreamOpen bool
	txLICH       lichCounter
	txDue        time.Time

	capabilities    [2]byte
	hwType          byte
	protocolVersion byte
}

func NewMMDVM(
	rxFrequency uint32,
	txFrequency uint32,
	frequencyCorr int16,
	afc bool,
	modemCfg *ini.Section,
	duplex bool) (*MMDVM, error) {
	port, speed, rfLevel, config, err := mmdvmSettings(modemCfg, duplex)
	if err != nil {
		return nil, err
	}

	m := &MMDVM{
		portName:    port,
		speed:       speed,
		rxFrequency: rxFrequency + uint32(frequencyCorr),
		txFrequency: txFrequency + uint32(frequencyCorr),
		rfLevel:     rfLevel,
		sleep:       time.Sleep,
		sendCmds:    make(chan []byte, 100), // 4 seconds
		lastTXData:  time.Now(),
		config:      config,
	}
	m.openPort = func() (io.ReadWriteCloser, error) {
		p, err := serial.Open(m.portName, &serial.Mode{BaudRate: m.speed})
		if err != nil {
			return nil, err
		}
		// Reads wait up to mmdvmReadTimeout for data. A non-blocking read
		// (timeout 0) made modemReceive spin on an idle port, using a
		// whole core; on a Pi 3 with a Repeater Builder board that load
		// raised the board's receive error rate.
		p.SetReadTimeout(mmdvmReadTimeout)
		return p, nil
	}
	err = m.open()
	if err != nil {
		return nil, err
	}
	m.setExit(false)
	go m.modemReceive()
	go m.modemSend()
	return m, nil
}

// open opens the port and sets the modem up: version, frequencies, config
// and M17 mode.
func (m *MMDVM) open() error {
	log.Printf("[DEBUG] Opening MMDVM modem")
	p, err := m.openPort()
	if err != nil {
		return fmt.Errorf("modem open: %w", err)
	}
	m.setPort(p)
	err = m.readVersion()
	if err != nil {
		return err
	}
	err = m.setFrequency(m.rxFrequency, m.txFrequency, m.rfLevel)
	if errors.Is(err, ErrModemNAK) {
		// MMDVM_HS firmware refuses frequencies outside its bands
		// (144-148, 219-225, 420-475 and 842-950 MHz, without 145.8-146.0
		// and 435-438 MHz, the satellite segments)
		return fmt.Errorf("the modem refused RXFrequency %d / TXFrequency %d: outside the bands its firmware allows: %w",
			m.rxFrequency, m.txFrequency, err)
	}
	if err != nil {
		return err
	}
	err = m.writeConfig()
	if err != nil {
		return err
	}
	return m.setMode(mmdvmModeM17)
}

func (m *MMDVM) getPort() io.ReadWriteCloser {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	return m.port
}

// ProtocolVersion is the modem's protocol version (1 or 2), known once it
// has answered GetVersion.
func (m *MMDVM) ProtocolVersion() int { return int(m.protocolVersion) }

// Ident returns the description the modem gave in its GetVersion reply, which
// names the hardware and its firmware version.
func (m *MMDVM) Ident() string {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	return m.ident
}

func (m *MMDVM) setIdent(description []byte) {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	m.ident = strings.TrimRight(string(description), " \r\n")
}

func (m *MMDVM) setPort(p io.ReadWriteCloser) {
	m.mutex.Lock()
	m.port = p
	m.mutex.Unlock()
}

func (m *MMDVM) isGone() bool {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	return m.gone
}

func (m *MMDVM) setGone(gone bool) {
	m.mutex.Lock()
	m.gone = gone
	m.mutex.Unlock()
}

// Reopening the port after it failed: the first try after a second, then
// twice as long each time, up to half a minute between tries.
const (
	reconnectMinDelay = time.Second
	reconnectMaxDelay = 30 * time.Second
)

// reconnectDelay is how long to wait before the given try, the first being 1.
func reconnectDelay(try int) time.Duration {
	d := reconnectMinDelay
	for i := 1; i < try && d < reconnectMaxDelay; i++ {
		d *= 2
	}
	return min(d, reconnectMaxDelay)
}

// reconnect reopens the port and sets the modem up again, trying for as long
// as it takes, with the delay between tries growing as in reconnectDelay.
// It returns false if Close() was called meanwhile.
func (m *MMDVM) reconnect() bool {
	m.setGone(true)
	defer m.setGone(false)
	for try := 1; ; try++ {
		delay := reconnectDelay(try)
		log.Printf("[INFO] Trying the modem again in %v", delay)
		// In steps, so that Close() is not kept waiting for the whole delay.
		for waited := time.Duration(0); waited < delay; waited += time.Second {
			if m.isExit() {
				return false
			}
			m.sleep(min(time.Second, delay-waited))
		}
		if m.isExit() {
			return false
		}
		err := m.open()
		if err == nil {
			if m.isExit() {
				// Close() ran while the port was being opened and
				// closed the old one; close the new one too.
				m.getPort().Close()
				return false
			}
			break
		}
		if p := m.getPort(); p != nil {
			p.Close()
		}
		log.Printf("[WARN] Modem not back yet: %v", err)
	}
	// Whatever queued up meanwhile is stale.
	for len(m.sendCmds) > 0 {
		<-m.sendCmds
	}
	log.Printf("[INFO] Modem back on %s", m.portName)
	return true
}

func (m *MMDVM) isExit() bool {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	return m.exit
}
func (m *MMDVM) setExit(exit bool) {
	m.mutex.Lock()
	m.exit = exit
	m.mutex.Unlock()
}

// minPayload is the shortest payload that modemReceive can use in a frame of
// the given type. A shorter one means that the serial line corrupted it.
func (m *MMDVM) minPayload(responseType byte) int {
	switch responseType {
	case mmdvmM17LinkSetup, mmdvmM17Stream, mmdvmM17Packet:
		return 1 + m17.BytesPerFrame // a control byte, then the frame
	case mmdvmGetStatus:
		if m.protocolVersion == 2 {
			return 10
		}
		return 3
	case mmdvmNAK, mmdvmDebug2:
		return 2
	case mmdvmDebug3:
		return 4
	case mmdvmDebug4:
		return 6
	case mmdvmDebug5:
		return 8
	}
	// Including mmdvmM17EOT, which the firmware sends with no payload
	return 0
}

func (m *MMDVM) modemReceive() {
	log.Printf("[DEBUG] modemReceive starting")
	for !m.isExit() {
		m.checkStatus()
		responseType, buf, err := m.getResponse()
		if err == ErrMMDVMReadTimeout {
			// nothing to do
		} else if err != nil {
			if m.isExit() {
				// Close() closed the port under us.
				break
			}
			// Any other read error means the port stopped working, as
			// when the modem is unplugged. Retrying the read would only
			// fail again as fast as it can; reopen the port instead.
			log.Printf("[ERROR] Lost the modem: %v", err)
			m.getPort().Close()
			m.setSpace(0) // nothing goes out until it is back
			if !m.reconnect() {
				break
			}
		} else if len(buf) < m.minPayload(responseType) {
			log.Printf("[DEBUG] Dropped a modem frame too short for its type, type: %2x, buf: [% 2x]", responseType, buf)
		} else {
			switch responseType {
			case mmdvmM17LinkSetup:
				sb := bytesToSoftBits(buf[3 : 46+3])
				m.frameSink(m17.LSFSync, sb)
			case mmdvmM17Stream:
				sb := bytesToSoftBits(buf[3 : 46+3])
				m.frameSink(m17.StreamSync, sb)
			case mmdvmM17Packet:
				sb := bytesToSoftBits(buf[3 : 46+3])
				m.frameSink(m17.PacketSync, sb)
			case mmdvmM17EOT:
				sb := bytesToSoftBits(buf[3 : 46+3])
				m.frameSink(m17.EOTMarker, sb)
			case mmdvmM17Lost:
				// The board lost the signal without an EOT. Without this
				// a stream whose frames stop (a false LSF from noise, a
				// station that fades) never ends: the decoder's timeout
				// counts frames, and none come.
				m.frameSink(m17.SyncLost, nil)
			case mmdvmGetStatus:
				switch m.protocolVersion {
				case 1:
					adcOverflow := (buf[2] & 0x02) == 0x02
					if adcOverflow {
						log.Print("[WARN] MMDVM ADC levels have overflowed")
					}
					rxOverflow := (buf[2] & 0x04) == 0x04
					if rxOverflow {
						log.Print("[WARN] MMDVM RX buffer has overflowed")
					}
					txOverflow := (buf[2] & 0x08) == 0x08
					if txOverflow {
						log.Print("[WARN] MMDVM TX buffer has overflowed")
					}
					dacOverflow := (buf[2] & 0x20) == 0x20
					if dacOverflow {
						log.Print("[WARN] MMDVM DAC levels have overflowed")
					}
					if len(buf) > 10 {
						m.setSpace(buf[10])
					} else {
						m.setSpace(0)
					}
				case 2:
					adcOverflow := (buf[1] & 0x02) == 0x02
					if adcOverflow {
						log.Print("[WARN] MMDVM ADC levels have overflowed")
					}
					rxOverflow := (buf[1] & 0x04) == 0x04
					if rxOverflow {
						log.Print("[WARN] MMDVM RX buffer has overflowed")
					}
					txOverflow := (buf[1] & 0x08) == 0x08
					if txOverflow {
						log.Print("[WARN] MMDVM TX buffer has overflowed")
					}
					dacOverflow := (buf[1] & 0x20) == 0x20
					if dacOverflow {
						log.Print("[WARN] MMDVM DAC levels have overflowed")
					}
					m.setSpace(buf[9])
				}
			case mmdvmTransparent:
				log.Printf("[DEBUG] Received Transparent: [% 02x]", buf)
			case mmdvmGetVersion:
				// ignore
			case mmdvmSerialData:
				log.Printf("[DEBUG] Received Serial Data: [% 02x]", buf)
			case mmdvmACK:
				// ignore
			case mmdvmNAK:
				log.Printf("[WARN] Modem run getReponse() received a NAK, command: %02x, reason: %d", buf[0], buf[1])
			case mmdvmDebug1, mmdvmDebug2, mmdvmDebug3, mmdvmDebug4, mmdvmDebug5, mmdvmDebugDump:
				switch responseType {
				case mmdvmDebug1:
					log.Printf("[DEBUG] MMDVM debug: %s", buf)
				case mmdvmDebug2:
					val1 := decodeValue(buf[len(buf)-2:])
					log.Printf("[DEBUG] MMDVM debug: %s %d", buf[:len(buf)-2], val1)
				case mmdvmDebug3:
					val1 := decodeValue(buf[len(buf)-4 : len(buf)-2])
					val2 := decodeValue(buf[len(buf)-2:])
					log.Printf("[DEBUG] MMDVM debug: %s %d %d", buf[:len(buf)-4], val1, val2)
				case mmdvmDebug4:
					val1 := decodeValue(buf[len(buf)-6 : len(buf)-4])
					val2 := decodeValue(buf[len(buf)-4 : len(buf)-2])
					val3 := decodeValue(buf[len(buf)-2:])
					log.Printf("[DEBUG] MMDVM debug: %s %d %d %d", buf[:len(buf)-6], val1, val2, val3)
				case mmdvmDebug5:
					val1 := decodeValue(buf[len(buf)-8 : len(buf)-6])
					val2 := decodeValue(buf[len(buf)-6 : len(buf)-4])
					val3 := decodeValue(buf[len(buf)-4 : len(buf)-2])
					val4 := decodeValue(buf[len(buf)-2:])
					log.Printf("[DEBUG] MMDVM debug: %s %d %d %d %d", buf[:len(buf)-8], val1, val2, val3, val4)
				case mmdvmDebugDump:
					log.Printf("[DEBUG] MMDVM debug data: [% 2x]", buf)
				}
			default:
				log.Printf("[DEBUG] Unexpected modem response, type: %2x, buf: [% 2x]", responseType, buf)
			}
		}

	}
	log.Printf("[DEBUG] modemReceive stopping")
}

func (m *MMDVM) modemSend() {
	log.Printf("[DEBUG] modemSend starting")
	// Close() leaves sendCmds open, since a transmit call can still be
	// queuing a frame when it runs; the loop wakes now and then to see
	// whether it has.
	idle := time.NewTimer(mmdvmSendIdle)
	defer idle.Stop()
	for !m.isExit() {
		if m.getSpace() > 1 {
			idle.Reset(mmdvmSendIdle)
			select {
			case cmd := <-m.sendCmds:
				if m.isExit() {
					// The port is closing: drop the frame.
					continue
				}
				_, err := m.getPort().Write(cmd)
				if err != nil && !m.isExit() {
					log.Printf("[WARN] modemSend: Error writing to modem: %v", err)
				}
				m.decrementSpace()
			case <-idle.C:
			}
		} else {
			// Wait for a status reply to report space; spinning here
			// used a whole core whenever the modem's buffer was full.
			time.Sleep(mmdvmSpacePoll)
		}
	}
	log.Printf("[DEBUG] modemSend stopping")
}

func decodeValue(buf []byte) int16 {
	var val int16
	_, err := binary.Decode(buf, binary.BigEndian, &val)
	if err != nil {
		// should never happen
		log.Printf("[ERROR] Error decoding value: %v", err)
	}
	return val
}

func bytesToSoftBits(buf []byte) []m17.SoftBit {
	var ret []m17.SoftBit
	for _, b := range buf {
		for range 8 {
			if b&0x80 == 0x80 {
				ret = append(ret, m17.SoftTrue)
			} else {
				ret = append(ret, m17.SoftFalse)
			}
			b <<= 1
		}
	}
	return ret
}

func (m *MMDVM) checkStatus() error {
	m.mutex.Lock()
	checkStatus := time.Since(m.lastStatusCheck) > 250*time.Millisecond
	m.mutex.Unlock()
	if !checkStatus {
		return nil
	}
	cmd := []byte{mmdvmFrameStart, 3, mmdvmGetStatus}
	_, err := m.getPort().Write(cmd)
	if err != nil {
		return fmt.Errorf("error writing GetStatus cmd: %w", err)
	}
	m.mutex.Lock()
	m.lastStatusCheck = time.Now()
	m.mutex.Unlock()
	return nil
}

func (m *MMDVM) readVersion() error {
	time.Sleep(2 * time.Second)
	// Read replies continuously, resending the request each second, until
	// the version arrives. Frames the modem received from the air arrive in
	// the same stream: while the receiver hears M17 traffic they queue ahead
	// of the reply, and are skipped.
	cmd := []byte{mmdvmFrameStart, 3, mmdvmGetVersion}
	deadline := time.Now().Add(10 * time.Second)
	var sent time.Time
retry:
	for {
		if time.Now().After(deadline) {
			log.Printf("[ERROR] Modem did not answer GetVersion")
			return errors.New("modem not responding")
		}
		if time.Since(sent) > time.Second {
			log.Printf("[DEBUG] Trying GetVersion")
			if _, err := m.getPort().Write(cmd); err != nil {
				return fmt.Errorf("error writing GetVersion cmd: %w", err)
			}
			sent = time.Now()
		}
		responseType, buf, err := m.getResponse()
		if err == ErrMMDVMReadTimeout {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		if err == nil && responseType == mmdvmGetVersion {
			log.Printf("[DEBUG] GetVersion response: [% x]", buf)
			// Protocol 2 puts capabilities, CPU type and UDID ahead of the
			// description.
			var description []byte
			switch {
			case len(buf) == 0 || buf[0] == 2 && len(buf) < 20:
				log.Printf("[WARN] GetVersion response too short: %d bytes", len(buf))
				continue
			case buf[0] == 2:
				description = buf[20:]
			default:
				description = buf[1:]
			}
			// The description is NUL-terminated. MMDVM_HS firmware follows
			// it with the board's UDID in hex.
			if i := bytes.IndexByte(description, 0); i >= 0 {
				description = description[:i]
			}
			m.hwType = mmdvmHWTypeFromDescription(description)
			m.protocolVersion = buf[0]
			switch m.protocolVersion {
			case 1:
				log.Printf("[INFO] MMDVM protocol version: 1, description: %s", description)
				m.setIdent(description)
				m.capabilities[0] =
					mmdvmCapabilities1DSTAR | mmdvmCapabilities1DMR | mmdvmCapabilities1YSF |
						mmdvmCapabilities1P25 | mmdvmCapabilities1NXDN | mmdvmCapabilities1M17
				m.capabilities[1] = mmdvmCapabilities2POCSAG
				break retry
			case 2:
				log.Printf("[INFO] MMDVM protocol version: 2, description: %s", description)
				m.setIdent(description)
				switch buf[3] {
				case 0:
					log.Printf("[INFO] CPU: Atmel ARM, UDID: %02X%02X%02X%02X%02X%02X%02X%02X%02X%02X%02X%02X%02X%02X%02X%02X", buf[4], buf[5], buf[6], buf[7], buf[8], buf[9], buf[10], buf[11], buf[12], buf[13], buf[14], buf[15], buf[16], buf[17], buf[18], buf[19])
				case 1:
					log.Printf("[INFO] CPU: NXP ARM, UDID: %02X%02X%02X%02X%02X%02X%02X%02X%02X%02X%02X%02X%02X%02X%02X%02X", buf[4], buf[5], buf[6], buf[7], buf[8], buf[9], buf[10], buf[11], buf[12], buf[13], buf[14], buf[15], buf[16], buf[17], buf[18], buf[19])
				case 2:
					log.Printf("[INFO] CPU: ST-Micro ARM, UDID: %02X%02X%02X%02X%02X%02X%02X%02X%02X%02X%02X%02X", buf[4], buf[5], buf[6], buf[7], buf[8], buf[9], buf[10], buf[11], buf[12], buf[13], buf[14], buf[15])
				default:
					log.Printf("[INFO] CPU: Unknown type: %d", buf[3])
				}
				m.capabilities[0] = buf[1]
				m.capabilities[1] = buf[2]
				break retry
			default:
				log.Printf("[ERROR] Unsupported MMDVM protocol version: %d", m.protocolVersion)
				return ErrUnsupportedModemProtocol
			}
		}
	}
	modeText := "Modes:"
	if (m.capabilities[0] & mmdvmCapabilities1DSTAR) == mmdvmCapabilities1DSTAR {
		modeText += " D-Star"
	}
	if (m.capabilities[0] & mmdvmCapabilities1DMR) == mmdvmCapabilities1DMR {
		modeText += " DMR"
	}
	if (m.capabilities[0] & mmdvmCapabilities1YSF) == mmdvmCapabilities1YSF {
		modeText += " YSF"
	}
	if (m.capabilities[0] & mmdvmCapabilities1P25) == mmdvmCapabilities1P25 {
		modeText += " P25"
	}
	if (m.capabilities[0] & mmdvmCapabilities1NXDN) == mmdvmCapabilities1NXDN {
		modeText += " NXDN"
	}
	if (m.capabilities[0] & mmdvmCapabilities1M17) == mmdvmCapabilities1M17 {
		modeText += " M17"
	}
	if (m.capabilities[0] & mmdvmCapabilities1FM) == mmdvmCapabilities1FM {
		modeText += " FM"
	}
	if (m.capabilities[0] & mmdvmCapabilities2POCSAG) == mmdvmCapabilities2POCSAG {
		modeText += " POCSAG"
	}
	if (m.capabilities[0] & mmdvmCapabilities2AX25) == mmdvmCapabilities2AX25 {
		modeText += " AX.25"
	}
	log.Printf("[INFO] %s", modeText)
	return nil
}

// mmdvmHWTypeFromDescription identifies the board from the description in its
// GetVersion reply, defaulting to MMDVM.
func mmdvmHWTypeFromDescription(description []byte) byte {
	for _, t := range []struct {
		prefix string
		hwType byte
	}{
		{"MMDVM ", mmdvmHWTypeMMDVM},
		{"DVMEGA", mmdvmHWTypeDVMEGA},
		{"ZUMspot", mmdvmHWTypeMMDVM_ZUMSPOT},
		{"MMDVM_HS_Hat", mmdvmHWTypeMMDVM_HS_HAT},
		{"MMDVM_HS_Dual_Hat", mmdvmHWTypeMMDVM_HS_DUAL_HAT},
		{"Nano_hotSPOT", mmdvmHWTypeNANO_HOTSPOT},
		{"Nano_DV", mmdvmHWTypeNANO_DV},
		{"D2RG_MMDVM_HS", mmdvmHWTypeD2RG_MMDVM_HS},
		{"MMDVM_HS-", mmdvmHWTypeMMDVM_HS},
		{"OpenGD77_HS", mmdvmHWTypeOPENGD77_HS},
		{"SkyBridge", mmdvmHWTypeSKYBRIDGE},
	} {
		if bytes.HasPrefix(description, []byte(t.prefix)) {
			return t.hwType
		}
	}
	return mmdvmHWTypeMMDVM
}

func (m *MMDVM) setFrequency(rxFreq, txFreq uint32, rfLevel byte) error {
	log.Printf("[DEBUG] setFrequency(%d, %d, RF level %d)", rxFreq, txFreq, rfLevel)

	cmd := make([]byte, 13)
	cmd[0] = mmdvmFrameStart
	cmd[1] = byte(len(cmd))
	cmd[2] = mmdvmSetFrequency
	cmd[3] = 0x00

	cmd[4] = byte((rxFreq >> 0) & 0xFF)
	cmd[5] = byte((rxFreq >> 8) & 0xFF)
	cmd[6] = byte((rxFreq >> 16) & 0xFF)
	cmd[7] = byte((rxFreq >> 24) & 0xFF)

	cmd[8] = byte((txFreq >> 0) & 0xFF)
	cmd[9] = byte((txFreq >> 8) & 0xFF)
	cmd[10] = byte((txFreq >> 16) & 0xFF)
	cmd[11] = byte((txFreq >> 24) & 0xFF)

	// MMDVM_HS firmware takes the RF power from this byte, and uses full
	// power when it's missing. Repeater firmware ignores it.
	cmd[12] = rfLevel

	_, err := m.getPort().Write(cmd)
	if err != nil {
		return fmt.Errorf("error writing setFrequency cmd: %w", err)
	}

	err = m.getEmptyResponse()
	return err
}

func (m *MMDVM) writeConfig() error {
	switch m.protocolVersion {
	case 1:
		return m.setProtocol1Config()
	case 2:
		return m.setProtocol2Config()
	default:
		return ErrUnsupportedModemProtocol
	}
}

func (m *MMDVM) setProtocol1Config() error {
	cmd := make([]byte, 30)

	cmd[0] = mmdvmFrameStart

	cmd[1] = 26

	cmd[2] = mmdvmSetConfig

	if m.config.rxInvert {
		cmd[3] |= 0x01
	}
	if m.config.txInvert {
		cmd[3] |= 0x02
	}
	if m.config.pttInvert {
		cmd[3] |= 0x04
	}
	// if (m.config.ysfLoDev) {
	// 	cmd[3] |= 0x08
	// }
	if m.config.debug {
		cmd[3] |= 0x10
	}
	// if (m.config.useCOSAsLockout) {
	// 	cmd[3] |= 0x20
	// }
	if !m.config.duplex {
		cmd[3] |= 0x80
	}
	// if (m.config.dstarEnabled)
	// 	cmd[4] |= 0x01
	// if (m.config.dmrEnabled)
	// 	cmd[4] |= 0x02
	// if (m.config.ysfEnabled)
	// 	cmd[4] |= 0x04
	// if (m.config.p25Enabled)
	// 	cmd[4] |= 0x08
	// if (m.config.nxdnEnabled)
	// 	cmd[4] |= 0x10
	// if (m.config.pocsagEnabled)
	// 	cmd[4] |= 0x20
	if m.config.m17Enabled {
		cmd[4] |= 0x40
	}

	cmd[5] = byte(m.config.txDelay / 10) // In 10ms units

	cmd[6] = mmdvmModeIdle

	cmd[7] = byte(m.config.rxLevel*2.55 + 0.5)

	// cmd[8] = byte(m.config.cwIdTXLevel*2.55 + 0.5)
	cmd[8] = 25

	// cmd[9] = m.config.dmrColorCode

	// cmd[10] = m.config.dmrDelay

	cmd[11] = 128 // Was OscOffset

	// cmd[12] = byte(m.config.dstarTXLevel*2.55 + 0.5)
	cmd[12] = 128
	// cmd[13] = byte(m.config.dmrTXLevel*2.55 + 0.5)
	cmd[13] = 128
	// cmd[14] = byte(m.config.ysfTXLevel*2.55 + 0.5)
	cmd[14] = 128
	// cmd[15] = byte(m.config.p25TXLevel*2.55 + 0.5)
	cmd[15] = 128

	cmd[16] = dcOffsetByte(m.config.txDCOffset)
	cmd[17] = dcOffsetByte(m.config.rxDCOffset)

	// cmd[18] = byte(m.config.nxdnTXLevel*2.55 + 0.5)
	cmd[18] = 128

	// cmd[19] = byte(m.config.ysfTXHang)
	cmd[19] = 0xE6

	// cmd[20] = byte(m.config.pocsagTXLevel*2.55 + 0.5)
	cmd[20] = 128

	// cmd[21] = byte(m.config.fmTXLevel*2.55 + 0.5)
	cmd[21] = 128

	// cmd[22] = byte(m.config.p25TXHang)

	// cmd[23] = byte(m.config.nxdnTXHang)
	cmd[23] = 4

	cmd[24] = byte(m.config.m17TXLevel*2.55 + 0.5)

	cmd[25] = byte(m.config.m17TXHang)

	_, err := m.getPort().Write(cmd)
	if err != nil {
		return fmt.Errorf("error writing SetConfig cmd: %w", err)
	}

	err = m.getEmptyResponse()
	return err
}

func (m *MMDVM) setProtocol2Config() error {
	cmd := make([]byte, 40)

	cmd[0] = mmdvmFrameStart

	cmd[1] = 40

	cmd[2] = mmdvmSetConfig

	if m.config.rxInvert {
		cmd[3] |= 0x01
	}
	if m.config.txInvert {
		cmd[3] |= 0x02
	}
	if m.config.pttInvert {
		cmd[3] |= 0x04
	}
	// if (m.config.ysfLoDev) {
	// 	cmd[3] |= 0x08
	// }
	if m.config.debug {
		cmd[3] |= 0x10
	}
	// if (m.config.useCOSAsLockout) {
	// 	cmd[3] |= 0x20
	// }
	if !m.config.duplex {
		cmd[3] |= 0x80
	}

	// if (m.config.dstarEnabled)
	// 	cmd[4] |= 0x01
	// if (m.config.dmrEnabled)
	// 	cmd[4] |= 0x02
	// if (m.config.ysfEnabled)
	// 	cmd[4] |= 0x04
	// if (m.config.p25Enabled)
	// 	cmd[4] |= 0x08
	// if (m.config.nxdnEnabled)
	// 	cmd[4] |= 0x10
	// if (m.config.fmEnabled)
	// 	cmd[4] |= 0x20
	if m.config.m17Enabled {
		cmd[4] |= 0x40
	}

	// if pocsagEnabled
	// 	cmd[5] |= 0x01
	// if ax25Enabled
	// 	cmd[5] |= 0x02

	cmd[6] = byte(m.config.txDelay / 10) // In 10ms units
	cmd[7] = mmdvmModeIdle
	cmd[8] = dcOffsetByte(m.config.txDCOffset)
	cmd[9] = dcOffsetByte(m.config.rxDCOffset)
	cmd[10] = byte(m.config.rxLevel*2.55 + 0.5)

	// cmd[11] = byte(m.config.cwIdTXLevel*2.55 + 0.5)
	cmd[11] = 25
	// cmd[12] = byte(m.config.dstarTXLevel*2.55 + 0.5)
	cmd[12] = 128
	// cmd[13] = byte(m.config.dmrTXLevel*2.55 + 0.5)
	cmd[13] = 128
	// cmd[14] = byte(m.config.ysfTXLevel*2.55 + 0.5)
	cmd[14] = 128
	// cmd[15] = byte(m.config.p25TXLevel*2.55 + 0.5)
	cmd[15] = 128

	// nxdnTXLevel
	cmd[16] = 128
	cmd[17] = byte(m.config.m17TXLevel*2.55 + 0.5)

	// pocsagTXLevel
	cmd[18] = 128
	// cmd[19] = byte(m.config.fmTXLevel*2.55 + 0.5)
	cmd[19] = 128
	// m_ax25TXLevel
	cmd[20] = 128

	// ysfTXHang
	cmd[23] = 0x04

	// p25TXHang
	cmd[24] = 0x05
	// nxdnTXHang
	cmd[25] = 0x05
	cmd[26] = byte(m.config.m17TXHang)

	// dmrColorCode
	cmd[29] = 0x01

	// cmd[30] = dmrDelay

	// ax25RXTwist
	cmd[31] = 0x86
	// ax25TXDelay
	cmd[32] = 0x1E
	// ax25SlotTime
	cmd[33] = 0x03
	// ax25PPersist
	cmd[34] = 0x80

	_, err := m.getPort().Write(cmd)
	if err != nil {
		return fmt.Errorf("error writing SetConfig cmd: %w", err)
	}

	err = m.getEmptyResponse()
	return err
}

func (m *MMDVM) setMode(mode byte) error {
	log.Printf("[DEBUG] setMode(%02x)", mode)
	cmd := []byte{mmdvmFrameStart, 4, mmdvmSetMode, mode}
	_, err := m.getPort().Write(cmd)
	return err
}

// getEmptyResponse waits for the modem to ACK or NAK a command. Frames the
// modem received from the air arrive in the same stream and are skipped: a
// hotspot started while its receiver hears M17 traffic gets them ahead of
// the ACK.
func (m *MMDVM) getEmptyResponse() error {
	deadline := time.Now().Add(modemReplyTimeoutMMDVM)
	for time.Now().Before(deadline) {
		responseType, buf, err := m.getResponse()
		switch {
		case err == ErrMMDVMReadTimeout:
			time.Sleep(10 * time.Millisecond)
		case err != nil:
			return err
		case responseType == mmdvmACK:
			return nil
		case responseType == mmdvmNAK:
			log.Printf("[ERROR] Received a NAK from the modem: % x", buf)
			return ErrModemNAK
		}
	}
	log.Printf("[ERROR] Modem not responding to command")
	return errors.New("modem not responding")
}

// modemReplyTimeoutMMDVM bounds the wait for the modem's reply to a command.
const modemReplyTimeoutMMDVM = 3 * time.Second

// mmdvmReadTimeout is how long a serial read waits for data. Within a frame
// the next byte is microseconds away, so only an idle port waits the full
// time; it must stay well under the 250 ms status interval, which
// modemReceive's loop drives.
const mmdvmReadTimeout = 20 * time.Millisecond

// mmdvmSpacePoll is how often modemSend rechecks the modem's buffer space
// while it is full: a fraction of the 40 ms M17 frame time.
const mmdvmSpacePoll = 5 * time.Millisecond

// mmdvmSendIdle is how long modemSend waits for a frame to send before it
// checks whether Close() has been called.
const mmdvmSendIdle = 100 * time.Millisecond

// logReadError logs a failed read from the port, unless Close() closed the
// port: then the error is expected.
func (m *MMDVM) logReadError(state string, err error) {
	if m.isExit() {
		return
	}
	log.Printf("[ERROR] %s read error: %v", state, err)
}

func (m *MMDVM) getResponse() (byte, []byte, error) {
	var n int
	var err error
	var state byte
	var buffer []byte
	var offset int
	var length int
	var responseType byte

	state = mmdvmSerialStateStart
	buffer = make([]byte, mmdvmReadBufferLen)

	if state == mmdvmSerialStateStart {
		offset = 0
		n, err = m.getPort().Read(buffer[offset : offset+1])
		if err != nil {
			m.logReadError("mmdvmSerialStateStart", err)
			return responseType, nil, fmt.Errorf("mmdvmSerialStateStart read: %w", err)
		} else if n == 0 {
			return responseType, nil, ErrMMDVMReadTimeout
		}
		if buffer[0] != mmdvmFrameStart {
			log.Printf("[DEBUG] getResponse expected mmdvmFrameStart, got 0x%x", buffer[offset])
			return responseType, nil, ErrMMDVMReadTimeout
		}
		state = mmdvmSerialStateLength1
		offset++
		length = 1
	}

	if state == mmdvmSerialStateLength1 {
		n, err = m.getPort().Read(buffer[offset : offset+1])
		if err != nil {
			m.logReadError("mmdvmSerialStateLength1", err)
			state = mmdvmSerialStateStart
			return responseType, nil, fmt.Errorf("mmdvmSerialStateLength1 read: %w", err)
		} else if n == 0 {
			log.Printf("[DEBUG] mmdvmSerialStateLength1 read timeout")
			return responseType, nil, ErrMMDVMReadTimeout
		}
		length = int(buffer[offset])
		offset++
		if length == 1 || length == 2 {
			// The length counts the start, length and type bytes, so the
			// line was corrupted, or we started reading partway through a
			// frame. Drop it and look for the next frame start.
			log.Printf("[DEBUG] getResponse dropped a frame with impossible length %d", length)
			return responseType, nil, ErrMMDVMReadTimeout
		}
		if length == 0 {
			state = mmdvmSerialStateLength2
		} else {
			state = mmdvmSerialStateType
		}
	}

	if state == mmdvmSerialStateLength2 {
		n, err = m.getPort().Read(buffer[offset : offset+1])
		if err != nil {
			m.logReadError("mmdvmSerialStateLength2", err)
			state = mmdvmSerialStateStart
			return responseType, nil, fmt.Errorf("mmdvmSerialStateLength2 read: %w", err)
		} else if n == 0 {
			log.Printf("[DEBUG] mmdvmSerialStateLength2 read timeout")
			return responseType, nil, ErrMMDVMReadTimeout
		}
		length = int(buffer[offset]) + 255
		offset++
		state = mmdvmSerialStateType
	}

	if state == mmdvmSerialStateType {
		n, err = m.getPort().Read(buffer[offset : offset+1])
		if err != nil {
			m.logReadError("mmdvmSerialStateType", err)
			state = mmdvmSerialStateStart
			return responseType, nil, fmt.Errorf("mmdvmSerialStateType read: %w", err)
		} else if n == 0 {
			log.Printf("[DEBUG] mmdvmSerialStateType read timeout")
			return responseType, nil, ErrMMDVMReadTimeout
		}
		responseType = buffer[offset]
		offset++
		state = mmdvmSerialStateData
	}

	if state == mmdvmSerialStateData {
		time.Sleep(10 * time.Millisecond)
		for start := offset; start < length; start += n {
			n, err = m.getPort().Read(buffer[start:length])
			if err != nil {
				m.logReadError("mmdvmSerialStateData", err)
				state = mmdvmSerialStateStart
				return responseType, nil, fmt.Errorf("mmdvmSerialStateData read: %w", err)
			} else if n == 0 {
				log.Printf("[DEBUG] mmdvmSerialStateData read timeout")
				return responseType, nil, ErrMMDVMReadTimeout
			}
		}
	}
	buffer = buffer[offset:length]
	return responseType, buffer, err
}

func (m *MMDVM) StartDecoding(sink func(typ uint16, softBits []m17.SoftBit)) {
	m.frameSink = sink
}

// Reset the modem
func (m *MMDVM) Reset() error {
	return nil
}

// Close the modem
func (m *MMDVM) Close() error {
	m.setExit(true)
	// sendCmds stays open: a reflector frame can still be on its way
	// through the transmit path, and a send on a closed channel panics.
	// modemSend stops on the exit flag.
	return m.getPort().Close()
}

func (m *MMDVM) TransmitPacket(p m17.Packet) error {
	var bits []m17.Bit

	err := m.transmitLSF(*p.LSF)
	if err != nil {
		return fmt.Errorf("failed to send packet LSF: %w", err)
	}

	if _, err := m17.AppendPacketType(nil, p.Type); err != nil {
		return err
	}
	chunkCnt := 0
	packetData := p.PayloadBytes()
	for bytesLeft := len(packetData); bytesLeft > 0; bytesLeft -= 25 {
		bits = unpackBits(m17.PacketSyncBytes)
		chunk := make([]byte, 25+1) // 25 bytes from the packet plus 6 bits of metadata
		if bytesLeft > 25 {
			// not the last chunk
			copy(chunk, packetData[chunkCnt*25:chunkCnt*25+25])
			chunk[25] = byte(chunkCnt << 2)
		} else {
			// last chunk
			copy(chunk, packetData[chunkCnt*25:chunkCnt*25+bytesLeft])
			//EOT bit set to 1, set counter to the amount of bytes in this (the last) chunk
			if bytesLeft%25 == 0 {
				chunk[25] = (1 << 7) | ((25) << 2)
			} else {
				chunk[25] = uint8((1 << 7) | ((bytesLeft % 25) << 2))
			}
		}
		//encode the packet chunk
		b, err := m17.ConvolutionalEncode(chunk, m17.PacketPuncturePattern, m17.PacketModeFinalBit)
		if err != nil {
			return fmt.Errorf("unable to encode packet: %w", err)
		}
		encodedBits := m17.NewPayloadBits(b)
		rfBits := m17.InterleaveBits(encodedBits)
		rfBits = m17.RandomizeBits(rfBits)
		// Append chunk to the output
		bits = append(bits, rfBits[:]...)
		m.writeBits(mmdvmM17Packet, bits)
		chunkCnt++
	}
	m.writeEOT()
	// Return when the packet has gone out, not when it is queued, so that
	// the gateway's PacketGap spaces transmissions rather than writes. The
	// modem first sends 500 ms plus TXDelay of preamble if it was idle.
	preamble := 500*time.Millisecond + time.Duration(m.config.txDelay)*time.Millisecond
	m.waitTXDone(preamble + time.Duration(chunkCnt+2)*m17.FrameTime + 2*time.Second)
	return nil
}

// packetEndMarginMMDVM is how long after the modem's M17 buffer empties a
// packet is taken to be on the air: the last frame taken from the buffer
// (the EOT) is still being modulated, and status arrives every 250 ms.
const packetEndMarginMMDVM = 2 * m17.FrameTime

// streamHandoverWindowMMDVM is how recently the last frame of an open stream
// must have been sent for a new stream to count as taking over from it, so
// the old one gets an EOT. Longer than reflector jitter; a stream that has
// been silent longer than this is not on the air any more.
const streamHandoverWindowMMDVM = 500 * time.Millisecond

// maxTXCatchUpMMDVM is how late a frame may be and still be made up for by
// sending the next ones sooner. Enough for late wake-ups and ordinary
// network jitter; after a longer gap, or between streams, the schedule
// starts again from now.
const maxTXCatchUpMMDVM = 4 * m17.FrameTime

// waitTXDone waits until everything queued has been sent to the modem and
// the modem reports its M17 buffer empty again, then a margin for the last
// frame. It gives up after limit. The modem's TX-on flag is no use here: in
// duplex mode it stays set through the hang time.
func (m *MMDVM) waitTXDone(limit time.Duration) {
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if m.txQueueEmpty() {
			time.Sleep(packetEndMarginMMDVM)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	log.Printf("[WARN] MMDVM: packet not confirmed sent after %v", limit)
}

// txQueueEmpty reports whether nothing is waiting to be written to the
// modem and its M17 buffer is back to the most free space it has reported.
func (m *MMDVM) txQueueEmpty() bool {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	if m.maxSpace == 0 {
		// The modem does not report its buffer space: all we can know is
		// that everything has been written, as before.
		return len(m.sendCmds) == 0
	}
	return len(m.sendCmds) == 0 && m.space >= m.maxSpace
}

func (m *MMDVM) transmitLSF(lsf m17.LSF) error {
	bits, err := generateLSFBits(lsf)
	if err != nil {
		return fmt.Errorf("failed to generate LSF bits: %w", err)
	}
	m.writeBits(mmdvmM17LinkSetup, bits)
	return nil
}

// waitTXTurn waits until the next frame of a voice stream is due, one frame
// time after the one before it was due. Counting from when that one was sent
// instead would add up every late wake-up: at 0.66 ms a frame on a Pi 3, a
// reflector stream falls a second behind for each minute of voice, and the
// modem gets its frames slower than it sends them.
func (m *MMDVM) waitTXTurn() {
	now := time.Now()
	if now.Sub(m.txDue) > maxTXCatchUpMMDVM {
		m.txDue = now
	}
	m.sleep(m.txDue.Sub(now))
	m.txDue = m.txDue.Add(m17.FrameTime)
}

func (m *MMDVM) TransmitVoiceStream(sd m17.StreamDatagram) error {
	var bits []m17.Bit
	var err error
	// A stream starts with its LSF, whatever its first frame number: the
	// gateway joins a reflector stream late after local RF. Another stream
	// can also take over while one is on the air (a duplex gateway repeating
	// local RF over reflector audio); end the old one so receivers start the
	// new one from its LSF, not from the LICH, and don't see its frame
	// numbers jump backwards.
	if sd.LSF != nil && (!m.txStreamOpen || sd.StreamID != m.txStreamID) {
		log.Printf("[DEBUG] MMDVM transmitting stream %04x %s from frame %04x",
			sd.StreamID, streamSource(sd.LSF), sd.FrameNumber&0x7fff)
		if m.txStreamOpen && time.Since(m.lastTXData) < streamHandoverWindowMMDVM {
			log.Printf("[DEBUG] Stream %04x takes over from %04x, sending EOT", sd.StreamID, m.txStreamID)
			m.waitTXTurn()
			m.writeEOT()
		}
		// The firmware's own preamble only comes at the start of a
		// transmission: not after a takeover, nor while a duplex modem is in
		// its hang time.
		m.waitTXTurn()
		m.writePreamble()
		m.waitTXTurn()
		err = m.transmitLSF(*sd.LSF)
		if err != nil {
			return fmt.Errorf("failed to send stream LSF: %w", err)
		}
		m.txLICH = 0
	}
	m.txStreamID = sd.StreamID
	m.txStreamOpen = !sd.LastFrame
	bits, err = generateStreamBits(sd, m.txLICH.next())
	if err != nil {
		return fmt.Errorf("failed to generate stream bits: %w", err)
	}
	m.waitTXTurn()

	m.writeBits(mmdvmM17Stream, bits)
	if sd.LastFrame {
		// send EOT
		m.waitTXTurn()
		m.writeEOT()
	}
	return nil
}

func (m *MMDVM) writeBits(typ byte, bits []m17.Bit) {
	buf := packBits(bits)
	cmd := []byte{mmdvmFrameStart, byte(4 + len(buf)), typ, 0}
	cmd = append(cmd, buf...)
	m.sendToModem(cmd)
}

// writePreamble sends one frame of LSF preamble (+3, -3, ...: 0x77 bytes).
// The firmware sends frames as given, so this goes out like any other.
func (m *MMDVM) writePreamble() {
	buf := bytes.Repeat([]byte{0x77}, m17.BytesPerFrame)
	cmd := []byte{mmdvmFrameStart, byte(4 + len(buf)), mmdvmM17LinkSetup, 0}
	cmd = append(cmd, buf...)
	m.sendToModem(cmd)
}

func (m *MMDVM) writeEOT() {
	var buf []byte
	for i := 0; i < m17.BytesPerFrame/len(m17.EOTMarkerBytes); i++ {
		buf = append(buf, m17.EOTMarkerBytes...)
	}
	cmd := []byte{mmdvmFrameStart, byte(4 + len(buf)), mmdvmM17EOT, 0}
	cmd = append(cmd, buf...)
	m.sendToModem(cmd)
}

func (m *MMDVM) sendToModem(cmd []byte) {
	if m.isGone() {
		// Dropped: by the time the modem is back this is old news.
		return
	}
	if m.isExit() {
		// Dropped: the modem is closing.
		return
	}
	select {
	case m.sendCmds <- cmd:
		// okay
		since := time.Since(m.lastTXData)
		if since > 100*time.Millisecond {
			log.Printf("[DEBUG] Last TX data sent %v ago", since.Round(time.Millisecond))
		}
	default:
		log.Println("[DEBUG] sendToModem message send failed")
	}
	m.lastTXData = time.Now()
}

// mmdvmSettings reads and checks the [Modem] settings of an MMDVM modem.
func mmdvmSettings(modemCfg *ini.Section, duplex bool) (port string, speed int, rfLevel byte, config MMDVMConfig, err error) {
	var protocolErr, portErr error
	protocol := modemCfg.Key("Protocol").In("BAD", []string{"uart"})
	if protocol == "BAD" {
		protocolErr = fmt.Errorf("modem Protocol value is '%s', must be 'uart'", modemCfg.Key("Protocol").String())
	}
	port = modemCfg.Key("Port").String()
	if port == "" {
		portErr = errors.New("modem Port must have a value")
	}
	speed, speedErr := modemCfg.Key("Speed").Int()
	if speedErr == nil && !slices.Contains(mmdvmValidSpeeds, speed) {
		speedErr = fmt.Errorf("modem Speed value is %d, must be one of %d", speed, mmdvmValidSpeeds)
	}
	// Defaults here are values that typically work
	rxInvert := modemCfg.Key("RXInvert").MustBool(false)
	txInvert := modemCfg.Key("TXInvert").MustBool(true)
	pttInvert := modemCfg.Key("PTTInvert").MustBool(false)
	debug := modemCfg.Key("Debug").MustBool(false)
	txDCOffset, txDCErr := dcOffset(modemCfg, "TXDCOffset")
	// The firmware (MMDVM and MMDVM_HS) NAKs SetConfig above 50 (500 ms)
	txDelay, txDelayErr := uintSetting(modemCfg, "TXDelay", 100, 500, "ms")
	rxLevel, rxLevelErr := uintSetting(modemCfg, "RXLevel", 50, 100, "%")
	rxDCOffset, rxDCErr := dcOffset(modemCfg, "RXDCOffset")
	txLevel, txLevelErr := uintSetting(modemCfg, "TXLevel", 50, 100, "%")
	txHang, txHangErr := uintSetting(modemCfg, "TXHang", 5, 255, "s")
	rfLevel, rfLevelErr := mmdvmRFLevel(modemCfg)

	err = errors.Join(
		protocolErr,
		portErr,
		speedErr,
		txDCErr,
		rxDCErr,
		rfLevelErr,
		txDelayErr,
		rxLevelErr,
		txLevelErr,
		txHangErr,
	)
	if err != nil {
		return "", 0, 0, MMDVMConfig{}, err
	}
	return port, speed, rfLevel, MMDVMConfig{
		duplex:     duplex,
		rxInvert:   rxInvert,
		txInvert:   txInvert,
		pttInvert:  pttInvert,
		debug:      debug,
		txDCOffset: txDCOffset,
		txDelay:    uint16(txDelay),
		rxLevel:    float32(rxLevel),
		rxDCOffset: rxDCOffset,
		m17Enabled: true,
		m17TXLevel: float32(txLevel),
		m17TXHang:  byte(txHang),
	}, nil
}

// uintSetting reads an unsigned setting, def if unset (or not a number,
// as for the other settings), and refuses one above max: the modem takes
// these in a byte, so a larger value would wrap around.
func uintSetting(sec *ini.Section, key string, def, max uint, unit string) (uint, error) {
	v := sec.Key(key).MustUint(def)
	if v > max {
		return 0, fmt.Errorf("modem %s is %d, must be between 0 and %d%s", key, v, max, unit)
	}
	return v, nil
}

// mmdvmRFLevel reads RFLevel, the RF power in percent (0-100, default
// 100, as in MMDVMHost), and encodes it for SetFrequency as 0-255.
func mmdvmRFLevel(sec *ini.Section) (byte, error) {
	v := sec.Key("RFLevel").MustFloat64(100)
	if v < 0 || v > 100 {
		return 0, fmt.Errorf("modem RFLevel is %g, must be between 0 and 100", v)
	}
	return byte(math.Round(v * 255 / 100)), nil
}

// dcOffset reads a TX or RX DC offset setting: a signed value, -128 to 127,
// 0 if unset.
func dcOffset(sec *ini.Section, key string) (int8, error) {
	v := sec.Key(key).MustInt(0)
	if v < -128 || v > 127 {
		return 0, fmt.Errorf("modem %s is %d, must be between -128 and 127", key, v)
	}
	return int8(v), nil
}

// dcOffsetByte encodes a DC offset for the modem's config command, which
// takes it offset by 128 (128 means none).
func dcOffsetByte(v int8) byte {
	return byte(int(v) + 128)
}

func (m *MMDVM) getSpace() int {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	return m.space
}

func (m *MMDVM) setSpace(space byte) {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	m.space = int(space)
	m.maxSpace = max(m.maxSpace, m.space)
}

func (m *MMDVM) decrementSpace() int {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	m.space--
	return m.space
}

func (m *MMDVM) Start() error {
	return nil
}
