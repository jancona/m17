package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jancona/m17/inet"
	"github.com/jancona/m17/mqttstatus"

	"github.com/hashicorp/logutils"
	"github.com/jancona/m17"
	"github.com/jancona/m17/modem"
	"gopkg.in/ini.v1"
	// _ "net/http/pprof"
)

// var callsignAll, _ = m17.EncodeCallsign("@ALL")

type config struct {
	callsign         string
	dashboardLogger  *slog.Logger
	duplex           bool
	rxHoldoff        time.Duration
	packetGap        time.Duration
	rxFrequency      uint32
	txFrequency      uint32
	power            float32
	afc              bool
	frequencyCorr    int16
	defaultReflector string
	defaultModule    string
	logLevel         string
	logPath          string
	logRoot          string
	modemType        string
	modemCfg         *ini.Section
	// modemPort        string
	// modemSpeed       int
	// nRSTPin          int
	// boot0Pin         int
	symbolsIn        *os.File
	symbolsOut       *os.File
	hostfile         *inet.Hostfile
	overrideHostfile *inet.Hostfile
	audioDir         string
	announceLinks    bool
	mqtt             *mqttstatus.Publisher // nil when [MQTT] Enable is off
}

// keyErr names a [Radio] key in its parse error; nil stays nil.
// loadMQTT reads the [MQTT] section: a Publisher (not started yet) when
// Enable is on, nil when it's off.
func loadMQTT(cfg *ini.File) (*mqttstatus.Publisher, error) {
	sec := cfg.Section("MQTT")
	if !sec.Key("Enable").MustBool(false) {
		return nil, nil
	}
	return mqttstatus.New(mqttstatus.Config{
		Host:      sec.Key("Host").MustString("127.0.0.1"),
		Port:      sec.Key("Port").MustInt(1883),
		Auth:      sec.Key("Auth").MustBool(false),
		Username:  sec.Key("Username").String(),
		Password:  sec.Key("Password").String(),
		Keepalive: time.Duration(sec.Key("Keepalive").MustInt(60)) * time.Second,
		Name:      sec.Key("Name").MustString("m17-gateway"),
		LogLevel:  sec.Key("LogLevel").MustString("INFO"),
	})
}

func keyErr(key string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("configured %s is missing or not valid: %w", key, err)
}

func loadConfig(iniFile string, inFile string, outFile string) (config, error) {
	log.Printf("[INFO] Loading settings from '%s'", iniFile)
	cfg, err := ini.Load(iniFile)
	if err != nil {
		log.Fatalf("Fail to read config from %s: %v", iniFile, err)
	}
	return parseConfig(cfg, inFile, outFile, false)
}

// parseConfig reads and checks the settings. check: only check them,
// opening nothing (-check-config), and check the modem's settings too.
func parseConfig(cfg *ini.File, inFile string, outFile string, check bool) (config, error) {
	var err error
	callsign := cfg.Section("General").Key("Callsign").String()
	dashboardLog := cfg.Section("General").Key("DashboardLog").String()
	audioDir := cfg.Section("General").Key("AudioDir").MustString("audio/")
	if !filepath.IsAbs(audioDir) {
		exe, err := os.Executable()
		if err != nil {
			log.Fatalf("Unable to find executable location: %v", err)
		}
		audioDir = filepath.Join(filepath.Dir(exe), audioDir)
	}

	rxFrequency, rxFrequencyErr := cfg.Section("Radio").Key("RXFrequency").Uint()
	txFrequency, txFrequencyErr := cfg.Section("Radio").Key("TXFrequency").Uint()
	power, powerErr := cfg.Section("Radio").Key("Power").Float64()
	afc, afcErr := cfg.Section("Radio").Key("AFC").Bool()
	frequencyCorr, frequencyCorrErr := cfg.Section("Radio").Key("FrequencyCorr").Int()
	duplex, duplexErr := cfg.Section("Radio").Key("Duplex").Bool()
	// Name the key in a parse error ("parsing \"\": invalid syntax" alone
	// doesn't say which)
	rxFrequencyErr = keyErr("RXFrequency", rxFrequencyErr)
	txFrequencyErr = keyErr("TXFrequency", txFrequencyErr)
	powerErr = keyErr("Power", powerErr)
	afcErr = keyErr("AFC", afcErr)
	frequencyCorrErr = keyErr("FrequencyCorr", frequencyCorrErr)
	duplexErr = keyErr("Duplex", duplexErr)
	rxHoldoff := cfg.Section("Radio").Key("RXHoldoff").MustDuration(500 * time.Millisecond)
	packetGap := cfg.Section("Radio").Key("PacketGap").MustDuration(250 * time.Millisecond)

	hostFile := cfg.Section("Reflector").Key("HostFile").String()
	overrideHostFile := cfg.Section("Reflector").Key("OverrideHostFile").String()
	reflectorName := cfg.Section("Reflector").Key("Name").String()
	reflectorModule := cfg.Section("Reflector").Key("Module").String()
	announceLinks := true
	var announceLinksErr error
	if k := cfg.Section("Reflector").Key("AnnounceLinks"); k.String() != "" {
		announceLinks, announceLinksErr = k.Bool()
		announceLinksErr = keyErr("AnnounceLinks", announceLinksErr)
	}
	logLevel := cfg.Section("Log").Key("Level").String()
	logPath := cfg.Section("Log").Key("Path").String()
	logRoot := cfg.Section("Log").Key("Root").String()
	var modemType string
	var modemTypeErr error
	if !cfg.Section("Modem").HasKey("Type") {
		cfg.Section("Modem").Key("Type").SetValue("cc1200")
	}
	modemType = cfg.Section("Modem").Key("Type").In("BAD", []string{"cc1200", "cc1200v2", "mmdvm", "dummy", "sx1255"})
	if modemType == "BAD" {
		modemTypeErr = fmt.Errorf("bad Modem Type: %s", cfg.Section("Modem").Key("Type").String())
	}
	modemCfg := cfg.Section("Modem")

	callsign = m17.NormalizeCallsignModule(callsign)
	callsignErr := m17.ValidateCallsign(callsign)
	if callsign == "" {
		callsignErr = errors.New("configured Callsign must be set")
	}
	// Power and AFC are the CC1200 HAT's: other modems don't need them set
	limits := limitsFor(modemType)
	if !limits.usesPower {
		if !cfg.Section("Radio").HasKey("Power") || cfg.Section("Radio").Key("Power").String() == "" {
			power, powerErr = 0, nil
		}
		if !cfg.Section("Radio").HasKey("AFC") || cfg.Section("Radio").Key("AFC").String() == "" {
			afc, afcErr = false, nil
		}
	}
	// Frequency and power limits depend on the modem (radiocheck.go)
	if rxFrequencyErr == nil && txFrequencyErr == nil && powerErr == nil {
		rxFrequencyErr, txFrequencyErr, powerErr = checkRadio(modemType, uint64(rxFrequency), uint64(txFrequency), power)
	}
	if frequencyCorrErr == nil && (frequencyCorr < math.MinInt16 || frequencyCorr > math.MaxInt16) {
		frequencyCorrErr = fmt.Errorf("configured FrequencyCorr %d out of range (%d to %d)", frequencyCorr, math.MinInt16, math.MaxInt16)
	}
	if duplexErr == nil && duplex && !limits.duplex {
		duplexErr = fmt.Errorf("configured Duplex is true, but modem type %s is half-duplex", modemType)
	}

	var reflectorHostfile, reflectorOverrideHostfile *inet.Hostfile
	var reflectorHostfileErr, reflectorOverrideHostfileErr error
	if hostFile != "" {
		reflectorHostfile, reflectorHostfileErr = inet.NewHostfile(hostFile)
	}
	if overrideHostFile != "" {
		reflectorOverrideHostfile, reflectorOverrideHostfileErr = inet.NewHostfile(overrideHostFile)
	}
	var reflectorModuleErr error
	if len(reflectorModule) > 1 {
		reflectorModuleErr = fmt.Errorf("configured Reflector Module must be zero or one character")
	}
	if reflectorModule == " " {
		reflectorModule = ""
	}
	var logLevelErr error
	if logLevel != "ERROR" && logLevel != "INFO" && logLevel != "DEBUG" {
		logLevelErr = fmt.Errorf("configured Log Level must be one of ERROR, INFO or DEBUG")
	}

	var symbolsInErr, symbolsOutErr error
	symbolsIn := os.Stdin
	if inFile != "" {
		symbolsIn, symbolsInErr = os.Open(inFile)
	}
	symbolsOut := os.Stdout
	if outFile != "" {
		symbolsOut, symbolsOutErr = os.Create(outFile)
	}

	mqttPub, mqttErr := loadMQTT(cfg)

	// The modem's own settings, which it otherwise checks when it opens
	var modemErr error
	if check && modemTypeErr == nil {
		modemErr = modem.CheckConfig(modemType, modemCfg)
	}

	var dashboardLogFile *os.File
	var dashboardLogErr error
	var dashboardLogger *slog.Logger
	if check && dashboardLog != "" {
		if fi, err := os.Stat(filepath.Dir(dashboardLog)); err != nil || !fi.IsDir() {
			dashboardLogErr = fmt.Errorf("configured DashboardLog %s is in a directory that doesn't exist", dashboardLog)
		}
	} else if dashboardLog != "" {
		dashboardLogFile, dashboardLogErr = os.OpenFile(dashboardLog, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
		if dashboardLogFile != nil {
			opts := &slog.HandlerOptions{
				ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
					if a.Key == slog.LevelKey || a.Key == slog.MessageKey {
						return slog.Attr{} // Remove the attribute
					}
					return a
				},
			}
			dashboardLogger = slog.New(slog.NewJSONHandler(dashboardLogFile, opts))
		}
	}

	err = errors.Join(
		rxFrequencyErr,
		txFrequencyErr,
		powerErr,
		afcErr,
		frequencyCorrErr,
		duplexErr,
		modemTypeErr,
		// modemSpeedErr,
		// nRSTPinErr,
		// boot0PinErr,
		callsignErr,
		reflectorModuleErr,
		announceLinksErr,
		logLevelErr,
		symbolsInErr,
		symbolsOutErr,
		dashboardLogErr,
		reflectorHostfileErr,
		reflectorOverrideHostfileErr,
		mqttErr,
		modemErr,
	)

	return config{
		callsign:         callsign,
		duplex:           duplex,
		rxHoldoff:        rxHoldoff,
		packetGap:        packetGap,
		rxFrequency:      uint32(rxFrequency),
		txFrequency:      uint32(txFrequency),
		power:            float32(power),
		afc:              afc,
		frequencyCorr:    int16(frequencyCorr),
		defaultReflector: reflectorName,
		defaultModule:    reflectorModule,
		logLevel:         logLevel,
		logPath:          logPath,
		logRoot:          logRoot,
		modemType:        modemType,
		modemCfg:         modemCfg,
		// modemPort:        modemPort,
		// modemSpeed:       modemSpeed,
		// nRSTPin:          nRSTPin,
		// boot0Pin:         boot0Pin,
		symbolsIn:        symbolsIn,
		symbolsOut:       symbolsOut,
		dashboardLogger:  dashboardLogger,
		hostfile:         reflectorHostfile,
		overrideHostfile: reflectorOverrideHostfile,
		audioDir:         audioDir,
		announceLinks:    announceLinks,
		mqtt:             mqttPub,
	}, err
}

var (
	inArg      *string = flag.String("in", "", "M17 symbol input (default stdin)")
	outArg     *string = flag.String("out", "", "M17 symbol output (default stdout)")
	configFile *string = flag.String("config", "./gateway.ini", "Configuration file")
	reset      *bool   = flag.Bool("reset", false, "Reset modem and exit")
	checkArg   *bool   = flag.Bool("check-config", false, "Check the configuration file and exit: one problem per line, exit status 1 if it has errors")
	helpArg    *bool   = flag.Bool("h", false, "Print arguments")
)

func main() {
	var err error

	flag.Parse()

	if *helpArg {
		flag.Usage()
		return
	}
	if *checkArg {
		os.Exit(checkConfig(*configFile, os.Stdout))
	}
	cfg, err := loadConfig(*configFile, *inArg, *outArg)
	if err != nil {
		log.Fatalf("Bad configuration: %v", err)
	}

	if cfg.mqtt != nil {
		cfg.mqtt.Start()
		defer cfg.mqtt.Close() // after g.Close (deferred later), so its messages go out
	}
	setupLogging(cfg)
	allowBlockingCalls()

	// // Server for pprof
	// go func() {
	// 	fmt.Println(http.ListenAndServe(":6060", nil))
	// }()

	var g *Gateway
	var mdm modem.Modem
	switch cfg.modemType {
	case "cc1200":
		fallthrough
	case "cc1200v2":
		mdm, err = modem.NewCC1200(cfg.rxFrequency, cfg.txFrequency, int8(cfg.power), cfg.frequencyCorr, cfg.afc, cfg.modemCfg)
		if err != nil {
			log.Fatalf("Error creating CC1200 modem: %v", err)
		}
		log.Printf("[INFO] Connected to CC1200 modem on %s", cfg.modemCfg.Key("Port").String())
	case "mmdvm":
		mdm, err = modem.NewMMDVM(cfg.rxFrequency, cfg.txFrequency, cfg.frequencyCorr, cfg.afc, cfg.modemCfg, cfg.duplex)
		if err != nil {
			log.Fatalf("Error creating MMDVM modem: %v", err)
		}
		log.Printf("[INFO] Connected to MMDVM modem on %s", cfg.modemCfg.Key("Port").String())
	case "sx1255":
		mdm, err = modem.NewSX1255(cfg.rxFrequency, cfg.txFrequency, cfg.frequencyCorr, cfg.modemCfg, cfg.duplex)
		if err != nil {
			log.Fatalf("Error creating SX1255 modem: %v", err)
		}
		log.Printf("[INFO] Connected to SX1255 modem on %s", cfg.modemCfg.Key("SPIDevice").MustString("/dev/spidev0.0"))
	case "dummy":
		mdm = &modem.Dummy{
			In:  cfg.symbolsIn,
			Out: cfg.symbolsOut,
		}
	}

	if *reset {
		log.Print("[INFO] Resetting modem")
		err = mdm.Reset()
		if err != nil {
			log.Printf("[ERROR] Error resetting modem: %v", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	log.Printf("[DEBUG] Creating gateway cfg: %#v, modem %#v", cfg, mdm)
	g, err = NewGateway(cfg, mdm)
	if err != nil {
		log.Fatalf("Error creating Gateway: %v", err)
	}
	defer g.Close()
	g.Run()
}

func setupLogging(c config) {
	var err error
	minLogLevel := c.logLevel
	logWriter := os.Stderr

	if c.logRoot != "" {
		logWriter, err = os.OpenFile(c.logPath+"/"+c.logRoot+".log", os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0644)
		if err != nil {
			log.Fatalf("Error opening server output, exiting: %v", err)
		}
	}

	filter := &logutils.LevelFilter{
		Levels:   []logutils.LogLevel{"DEBUG", "INFO", "ERROR"},
		MinLevel: logutils.LogLevel(minLogLevel),
		Writer:   logWriter,
	}
	if c.mqtt != nil {
		// The MQTT log writer has its own level ([MQTT] LogLevel)
		log.SetOutput(io.MultiWriter(filter, c.mqtt.LogWriter()))
	} else {
		log.SetOutput(filter)
	}
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	// log.SetFlags(0)
	log.Print("[DEBUG] Debug is on")
}

// gatewayState is what the gateway is receiving. It says nothing about
// what it is transmitting: an echo or announcement plays after the over
// that asked for it has ended and the state is Idle again (see speak).
type gatewayState int

const (
	Idle gatewayState = iota
	RFStreamRX
	RFPacketRX
	NetStreamRX
	NetPacketRX
	Echo         // an over to be played back, being recorded
	LocalCommand // an over that asks for an announcement
)

// Gateway connects to a reflector, converts traffic to/from audio format on stdout,
// so it can be used in a pipeline with other tools
type Gateway struct {
	Name   string
	Server string
	Port   uint
	Module string

	modem            modem.Modem
	in               *os.File
	out              *os.File
	inetClient       *inet.Client
	duplex           bool
	done             bool
	rep              reporter // dashboard.log and MQTT
	hostfile         *inet.Hostfile
	overrideHostfile *inet.Hostfile
	encodedCallsign  m17.EncodedCallsign
	callsign         string
	stateMutex       sync.Mutex
	state            gatewayState
	lastRX           time.Time // last RF frame received; guarded by stateMutex
	rxEnded          bool      // that frame ended a stream; guarded by stateMutex
	lastTX           time.Time // last packet finished or voice frame sent; guarded by stateMutex
	rxHoldoff        time.Duration
	packetGap        time.Duration
	packetQueue      chan func() error

	// The current reflector voice stream; guarded by netStreamMutex, since
	// lastFrameTimer fires on its own goroutine. Any stream ID is valid, so
	// netStreamActive, not a sentinel ID, says whether there is one.
	netStreamMutex  sync.Mutex
	netStreamActive bool
	lastFrameTimer  *time.Timer
	lastLSF         *m17.LSF     // Workaround for reflectors that change the SRC during the stream
	netLength       streamLength // of the current Internet stream
	lastStreamID    uint16
	netStreamHeld   bool         // reflector voice is being held back
	ownReport       *ownReport   // the gateway's own transmission being reported as network voice
	ownTX           atomic.Int32 // the gateway's own transmissions under way: announcements and echoes
	rfToLegacy      bool         // the current RF stream is going to a legacy reflector
	rfDirectLogged  bool         // and a warning that it will probably be dropped was logged
	rfHeld          bool         // the current RF stream's repeat is being held back
	// The echo being recorded; only the decoder's goroutine uses it
	echoStream []m17.StreamDatagram
	// Of the current RF stream; only the decoder's goroutine uses it
	rfLength streamLength
	// Once running, only used through speak
	audioClips map[string][]byte

	// Echoes and announcements go out one at a time (see speak)
	ownVoiceMutex sync.Mutex
	speaking      bool           // one is going out
	ownVoiceQueue []func() error // and these are waiting for it

	// The link to the reflector and its announcements (linkstatus.go)
	announceLinks      bool       // [Reflector] AnnounceLinks; set once
	linkMutex          sync.Mutex // guards the rest
	link               linkStatus
	lastLinkEvent      string
	announcing         bool     // announcements are on, and the modem is running
	announcement       []string // the next one's clips; nil for none
	announcementQueued bool     // it is in packetQueue
}

func NewGateway(cfg config, modem modem.Modem) (*Gateway, error) {
	var err error
	cs, err := m17.EncodeCallsign(cfg.callsign)
	if err != nil {
		return nil, fmt.Errorf("bad callsign %s: %w", cfg.callsign, err)
	}

	g := Gateway{
		Name:             cfg.defaultReflector,
		Module:           cfg.defaultModule,
		modem:            modem,
		duplex:           cfg.duplex,
		rep:              cfg.reporter(),
		hostfile:         cfg.hostfile,
		overrideHostfile: cfg.overrideHostfile,
		encodedCallsign:  *cs,
		callsign:         cfg.callsign,
		state:            Idle,
		rxHoldoff:        cfg.rxHoldoff,
		packetGap:        cfg.packetGap,
		packetQueue:      make(chan func() error, packetQueueLen),
		announceLinks:    cfg.announceLinks,
	}
	g.report().starting(cfg.modemType, cfg.modemInfo(modem))
	go g.sendPackets()
	err = g.loadAudioClips(cfg.audioDir, cfg.callsign)
	if err != nil {
		return nil, err
	}
	if g.Name == "" {
		// No reflector: RF only. Nothing is sent to or received from the
		// network; local RF works as usual, and a duplex hotspot repeats.
		log.Printf("[INFO] No reflector configured: RF only")
		g.report().link(linkUnlinked, reasonStartup, "", 0)
	} else {
		var h inet.Host
		var ok bool
		if g.overrideHostfile != nil {
			h, ok = g.overrideHostfile.Hosts[g.Name]
		}
		if !ok && g.hostfile != nil {
			h, ok = g.hostfile.Hosts[g.Name]
		}
		if !ok {
			return nil, fmt.Errorf("reflector %s not found", g.Name)
		}
		g.Server = h.Server
		g.Port = h.Port
		log.Printf("[DEBUG] Connecting to %s, %s:%d, module %s", g.Name, g.Server, g.Port, g.Module)
		g.report().link(linkLinking, reasonStartup, g.Name, moduleByte(g.Module))
		if err := inet.ValidateReflector(g.Name, g.Module); err != nil {
			return nil, fmt.Errorf("error creating client: bad name/module: %v", err)
		}
		g.inetClient, err = inet.NewClient(g.Name, g.Server, g.Port, g.Module, cfg.callsign, g.linkEvent,
			g.queuePacket, g.TransmitVoiceStream)
		if err != nil {
			return nil, fmt.Errorf("error creating client: %v", err)
		}
		g.inetClient.ProbeReflector = true
		err = g.inetClient.Connect()
		if err != nil {
			return nil, fmt.Errorf("error connecting to %s %s:%d %s: %v", g.Name, g.Server, g.Port, g.Module, err)
		}
	}

	modem.Start()

	return &g, nil
}

// transmitNetPacket transmits a packet from the reflector. It runs on the
// packet sender (packets.go), never directly from the reflector client.
func (g *Gateway) transmitNetPacket(p m17.Packet) error {
	lsf := *p.LSF
	// Replace META with Extended Callsign Data
	// Don't swap Src for Packet
	p.LSF.SetECD(&g.encodedCallsign, g.inetClient.EncodedName)
	//	p.LSF.Src = g.encodedCallsign
	err := g.modem.TransmitPacket(p)
	if err != nil {
		log.Printf("[ERROR] Error transmitting packet: %v", err)
		return err
	}
	// log.Printf("[DEBUG] received packet from server: %#v", p)
	g.report().packet("network", &lsf, &p, 0)
	g.report().gnss("network", &lsf)

	return nil
}

func (g *Gateway) TransmitVoiceStream(sd m17.StreamDatagram) error {
	// Make a copy
	lsf := *sd.LSF
	// log.Printf("[DEBUG] Handle StreamDatagram id: %04x, lastStreamID: %04x, fn: %04x, last: %v", sd.StreamID, g.lastStreamID, sd.FrameNumber, sd.LastFrame)
	// Shouldn't need the next line with modern reflectors
	// sd.LSF.Dst = *callsignAll
	// Replace META with Extended Callsign Data
	sd.LSF.SetECD(&sd.LSF.Src, g.inetClient.EncodedName)
	sd.LSF.Src = g.encodedCallsign
	sd.LSF.CalcCRC()
	// Local RF takes precedence, and so does the gateway's own voice. While
	// a radio is transmitting to us, or the gateway is speaking, hold the
	// reflector stream back, then join it once the channel is clear: the
	// modem starts a fresh transmission, preamble and LSF, with the next
	// frame. Two streams sent at once would take the transmitter from each
	// other frame by frame, each with an EOT and a new LSF.
	own := g.ownTX.Load() > 0
	held := own || g.localRFActive()
	if held != g.netStreamHeld {
		if held {
			reason := "local RF"
			if own {
				reason = "the gateway's own voice"
			}
			log.Printf("[DEBUG] Holding Internet voice stream %04x for %s", sd.StreamID, reason)
		} else {
			log.Printf("[DEBUG] Joining Internet voice stream %04x at frame %04x", sd.StreamID, sd.FrameNumber&0x7fff)
		}
		g.netStreamHeld = held
	}
	var err error
	if !held {
		err = g.modem.TransmitVoiceStream(sd)
		if err != nil {
			log.Printf("[ERROR] Error transmitting voice stream: %v", err)
			return err
		}
		g.voiceSent()
	}
	// log.Printf("[DEBUG] received voice stream data from server: %#v", sd)
	g.netStreamMutex.Lock()
	defer g.netStreamMutex.Unlock()
	if !g.netStreamActive || g.lastStreamID != sd.StreamID {
		if g.lastFrameTimer != nil {
			g.lastFrameTimer.Stop()
		}
		log.Printf("[DEBUG] Start Internet voice stream: %s", sd)
		// Reported network voice never overlaps: end the report of the
		// gateway's own transmission, which the stream is waiting for
		g.endOwnReport(g.ownReport, -1)
		// A first frame other than 0: joined a stream already under way
		g.report().voiceStart("network", &lsf, sd.FrameNumber&0x7fff != 0, 0)
		g.netStreamActive = true
		g.lastStreamID = sd.StreamID
		g.netLength = streamLength{}
		g.lastLSF = &lsf
		// Provide a backstop if we don't receive a last frame packet
		var t *time.Timer
		t = time.AfterFunc(time.Second, func() {
			g.netStreamMutex.Lock() // held while t is set
			fired := t
			g.netStreamMutex.Unlock()
			g.netStreamTimedOut(fired)
		})
		g.lastFrameTimer = t
	} else {
		g.lastFrameTimer.Reset(time.Second)
	}
	g.netLength.add(sd.FrameNumber)
	g.report().gnss("network", &lsf)
	if sd.LastFrame {
		log.Printf("[DEBUG] End Internet voice stream: %s", sd)
		g.report().voiceEnd("network", g.lastLSF, g.netLength.frames, 0, false)
		g.lastFrameTimer.Stop()
		g.clearNetStream()
	}
	return err
}

// netStreamTimedOut ends the reflector voice stream whose last frame never
// came. t is the timer that fired: if the stream has since ended or been
// replaced, it is no longer lastFrameTimer and there is nothing to do.
func (g *Gateway) netStreamTimedOut(t *time.Timer) {
	g.netStreamMutex.Lock()
	if g.lastFrameTimer != t {
		g.netStreamMutex.Unlock()
		return
	}
	log.Printf("[DEBUG] Timed out Internet voice stream %04x", g.lastStreamID)
	g.report().voiceEnd("network", g.lastLSF, g.netLength.frames, 0, true)
	g.clearNetStream()
	g.netStreamMutex.Unlock()
}

// maxMissedFrames is how far a frame number may run ahead of the one before
// it and still mean that the frames between were missed: a second's worth,
// as in the decoder. A reflector stream silent for longer has timed out.
const maxMissedFrames = 25

// streamLength measures a voice stream as heard, in frames: from the first
// frame heard, so one joined partway through (late entry) does not count the
// frames before it was joined. Frames missed along the way count.
//
// It adds up the steps between frame numbers, instead of subtracting the
// first from the last, because not every sender numbers a stream straight
// through. Some number the last frame 0, and some count modulo 2048 instead
// of 0x8000. A step that can't be a few missed frames counts as one frame.
// Reflector frames also arrive out of order: one that turns up late was
// already counted, as missed.
type streamLength struct {
	frames int
	last   uint16 // the latest frame number, without the last-frame flag
}

// add takes in the next frame's number, with its last-frame flag. A repeat
// of the latest one adds nothing.
func (l *streamLength) add(fn uint16) {
	ended := fn&0x8000 != 0
	fn &= 0x7fff
	// Frame numbers wrap at 15 bits
	ahead, behind := (fn-l.last)&0x7fff, (l.last-fn)&0x7fff
	switch {
	case l.frames == 0:
		l.frames = 1
	case ahead <= maxMissedFrames:
		l.frames += int(ahead)
	case behind <= maxMissedFrames && !ended:
		return // late
	default:
		l.frames++
	}
	l.last = fn
}

// clearNetStream forgets the reflector voice stream. Must be called with
// netStreamMutex held.
func (g *Gateway) clearNetStream() {
	g.netStreamActive = false
	g.lastFrameTimer = nil
	g.lastLSF = nil
}

// holdVoice holds reflector voice and repeated local RF back while the
// gateway transmits something of its own, until the returned function is
// called. Holds nest.
func (g *Gateway) holdVoice() func() {
	g.ownTX.Add(1)
	return func() { g.ownTX.Add(-1) }
}

func (g *Gateway) getState() gatewayState {
	g.stateMutex.Lock()
	defer g.stateMutex.Unlock()
	return g.state
}

func (g *Gateway) setState(state gatewayState) {
	// log.Printf("[DEBUG] setState(%v)", state)
	g.stateMutex.Lock()
	defer g.stateMutex.Unlock()
	g.state = state
}

func (g *Gateway) receivedRFLSF(lsf m17.LSF, ber float64) error {
	g.rxHeard()
	if g.getState() == Idle &&
		lsf.Type[1]&byte(m17.LSFTypeStream) == byte(m17.LSFTypeStream) {
		g.report().voiceStart("rf", &lsf, false, ber)
		g.rfLength = streamLength{}
		g.report().gnss("rf", &lsf)
		switch lsf.Dst.Callsign() {
		case "/ECHO", "#ECHO":
			log.Printf("[DEBUG] receivedRFLSF() Echo")
			g.setState(Echo)
			g.echoStreamStart()
		case "/INFO", "#INFO":
			log.Printf("[DEBUG] receivedRFLSF() Info")
			g.setState(LocalCommand)
		default:
			log.Printf("[DEBUG] receivedRFLSF() RFStream: %s", lsf.Dst.Callsign())
			// Decided once per stream, so that the probe finishing
			// mid-stream cannot readdress it partway through.
			g.rfToLegacy = g.inetClient != nil && g.inetClient.Legacy()
			g.rfDirectLogged = false
			g.rfHeld = false
			g.setState(RFStreamRX)
		}
		// TODO: Should we be sending the RF LSF here?
	}
	return nil
}
func (g *Gateway) receivedRFStreamFrame(lsf m17.LSF, payload []byte, sid, fn uint16, ber float64) error {
	// Note a last frame as the end of the stream now. In duplex, repeating
	// it below blocks until the modem has sent it (about 300 ms on an
	// SX1255), and only then does the decoder report the end; until it does,
	// held reflector voice would wait the full rxHoldoff.
	if fn&0x8000 != 0 {
		g.rxStreamEnded()
	} else {
		g.rxHeard()
	}
	g.rfLength.add(fn)
	var err error
	sd := m17.NewStreamDatagram(sid, fn, &lsf, payload)
	switch g.getState() {
	case Echo:
		g.echoStreamRecord(sd)
	case RFStreamRX:
		if g.inetClient != nil {
			err = g.inetClient.SendStream(g.streamForReflector(sd))
		}
		// The gateway's own voice, once started, isn't interrupted: as with
		// reflector voice, hold the repeat back and join it once the
		// gateway has finished.
		held := g.duplex && g.ownTX.Load() > 0
		if held != g.rfHeld {
			if held {
				log.Printf("[DEBUG] Not repeating RF voice stream %04x during the gateway's own voice", sid)
			} else {
				log.Printf("[DEBUG] Repeating RF voice stream %04x from frame %04x", sid, fn&0x7fff)
			}
			g.rfHeld = held
		}
		if g.duplex && !held {
			// Replace META with Extended Callsign Data
			sd.LSF.SetECD(&sd.LSF.Src, nil)
			sd.LSF.Src = g.encodedCallsign
			err2 := g.modem.TransmitVoiceStream(sd)
			err = errors.Join(err, err2)
		}
	}
	// TODO: Handle error?
	return err
}
func (g *Gateway) receivedRFStreamLICH(lsf m17.LSF, ber float64) error {
	g.rxHeard()
	if g.getState() == Idle {
		// A LICH-reconstructed LSF is the same LSF arriving by a different
		// route, and the decoder has already verified its CRC before calling
		// here. Treating it exactly like an LSF frame lets an over that was cut
		// short — by a corrupted last-frame bit, say — resume within one LICH
		// cycle, instead of staying deaf until the operator re-keys.
		//
		// This cannot resume after a genuine end of transmission: the decoder
		// resets on EOT, clearing the LICH state, so no further calls arrive
		// unless frames really are still being received.
		return g.receivedRFLSF(lsf, ber)
	}
	if g.getState() == RFStreamRX {
		g.report().gnss("rf", &lsf)
	}
	return nil
}
func (g *Gateway) receivedRFStreamEOT(lsf m17.LSF, sid, fn uint16, ber float64) error {
	g.rxStreamEnded()
	state := g.getState()
	// The over has ended, so the next one is received whether or not the
	// gateway is still transmitting its answer to this one.
	log.Printf("[DEBUG] receivedRFStreamEOT() setState(Idle)")
	g.setState(Idle)
	switch state {
	case Echo:
		g.echoStreamEnd()
	case LocalCommand:
		switch lsf.Dst.Callsign() {
		case "/INFO", "#INFO":
			msg := g.infoMessage()
			g.speak(func() error { return g.playMessage(msg...) })
		}
	}
	// Aggregate decode quality over the whole stream. Logged here as well as to
	// the dashboard because it is the one number to compare when tuning receive
	// gain: lower is better, and it is objective in a way that "sounds better"
	// is not.
	//
	// ber is the channel bit error rate before error correction: the share of
	// received bits whose hard decision differed from the re-encoded decoded
	// stream. It means the same for every modem, soft bits or hard.
	log.Printf("[DEBUG] RF voice stream %04x ended at frame %04x, bit error rate %.2f%% before FEC",
		sid, fn&0x7fff, ber)
	// fn is the last frame's number, already counted, or the next one if the
	// stream ended at an EOT marker without a frame flagged last
	g.rfLength.add(fn)
	// A stream that timed out has no last-frame flag
	g.report().voiceEnd("rf", &lsf, g.rfLength.frames, ber, fn&0x8000 == 0)
	return nil
}
func (g *Gateway) receivedRFPacket(lsf m17.LSF, payload []byte, ber float64) error {
	g.rxHeard()
	var err error
	p, err := m17.NewPacketFromBytes(append(lsf.ToBytes(), payload...))
	if err != nil {
		log.Printf("[INFO] Dropping bad RF packet: %v", err)
		return nil
	}
	g.report().gnss("rf", &lsf)
	g.report().packet("rf", &lsf, &p, ber)
	switch lsf.Dst.Callsign() {
	case "/ECHO", "#ECHO":
		log.Printf("[DEBUG] receivedRFPacket() Echo")
		go g.echoPacket(p)
	case "/INFO", "#INFO":
		log.Printf("[DEBUG] receivedRFPacket() Info")
		go g.infoPacket(p)
	default:
		log.Printf("[DEBUG] receivedRFPacket() packet dst: %s", lsf.Dst.Callsign())
		if g.inetClient != nil && g.inetClient.Legacy() {
			log.Printf("[INFO] Not sending packet to %s: legacy reflectors don't support packet mode", g.inetClient.Name)
		} else if g.inetClient != nil {
			err = g.inetClient.SendPacket(p)
		}
		if g.duplex {
			// Repeat whether or not the reflector send worked, as for voice.
			// Replace META with Extended Callsign Data
			// Don't swap Src for packet
			p.LSF.SetECD(&g.encodedCallsign, nil)
			// p.LSF.Src = g.encodedCallsign
			err = errors.Join(err, g.queueLocalPacket(p))
		}
	}
	return err
}

// streamForReflector returns sd as it is to be sent to the reflector.
// Current reflectors forward a stream to its real destination, so it is
// sent unchanged. Legacy ones forward only streams addressed to their
// reflector and module, so a broadcast is readdressed to those; a directed
// stream (to PARROT, or a callsign) is sent unchanged, though the
// reflector will probably drop it. The LSF is copied, not changed in
// place: in duplex, sd is repeated on RF as received.
func (g *Gateway) streamForReflector(sd m17.StreamDatagram) m17.StreamDatagram {
	if !g.rfToLegacy {
		return sd
	}
	if !m17.IsBroadcast(sd.LSF.Dst) {
		if !g.rfDirectLogged {
			log.Printf("[INFO] Legacy reflector %s will probably drop stream %04x to %s: it forwards only broadcasts",
				g.inetClient.Name, sd.StreamID, sd.LSF.Dst.Callsign())
			g.rfDirectLogged = true
		}
		return sd
	}
	lsf := *sd.LSF
	lsf.Dst = *g.inetClient.EncodedName
	lsf.CalcCRC()
	sd.LSF = &lsf
	return sd
}

func (g *Gateway) Run() {
	signalChan := make(chan os.Signal, 1)
	d := m17.NewDecoder(
		g.receivedRFLSF,
		g.receivedRFStreamFrame,
		g.receivedRFStreamLICH,
		g.receivedRFStreamEOT,
		g.receivedRFPacket,
	)
	g.modem.StartDecoding(d.DecodeFrame)
	g.startAnnouncing()
	// Run until we're terminated then clean up
	log.Print("[DEBUG] client: Waiting for close signal")
	// wait for a close signal then clean up
	cleanupDone := make(chan struct{})
	signal.Notify(signalChan, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-signalChan
		log.Print("[DEBUG] client: Received an interrupt, stopping...")
		// Cleanup goes here
		close(cleanupDone)
	}()
	<-cleanupDone
}

func (g *Gateway) Close() {
	log.Print("[DEBUG] Gateway.Close()")
	g.done = true
	g.report().stopping()
	if g.inetClient != nil {
		g.inetClient.Close()
	}
	if g.modem != nil {
		g.modem.Close()
	}
	g.report().stopped()
	if g.in != os.Stdin {
		g.in.Close()
	}
	if g.out != os.Stdout {
		g.out.Close()
	}
}

func (g *Gateway) echoPacket(p m17.Packet) error {
	var err error
	log.Printf("[DEBUG] echoPacket(%v)", p)
	p.LSF.Dst = p.LSF.Src
	p.LSF.Src = g.encodedCallsign
	p.LSF.CalcCRC()
	err = g.queueOwnPacket(p)
	return err
}

func (g *Gateway) infoPacket(p m17.Packet) error {
	var err error
	log.Printf("[DEBUG] infoPacket(%v)", p)
	p.LSF.Dst = p.LSF.Src
	p.LSF.Src = g.encodedCallsign
	p.LSF.CalcCRC()
	p.Payload = append([]byte(g.infoText()), 0) // NULL terminate the string
	p.CalcCRC()
	err = g.queueOwnPacket(p)
	return err
}
