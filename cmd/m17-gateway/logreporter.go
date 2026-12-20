package main

import (
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/jancona/m17"
)

// logReporter writes one INFO line for each voice transmission, when it
// ends, and for each packet: who, to whom, from where, how long, and its
// recoverable problems. See docs/logging.md.
type logReporter struct {
	callsign m17.EncodedCallsign // the gateway's own, for what it sends itself

	mu        sync.Mutex
	reflector string          // linked reflector and module, "" if none
	late      map[string]bool // by source: the voice stream was joined late
}

func newLogReporter(callsign m17.EncodedCallsign) *logReporter {
	return &logReporter{callsign: callsign, late: map[string]bool{}}
}

func (r *logReporter) starting(string, modemInfo) {}
func (r *logReporter) stopping()                  {}
func (r *logReporter) stopped()                   {}
func (r *logReporter) gnss(string, *m17.LSF)      {}

func (r *logReporter) link(action, reason, reflector string, module byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if action == linkLinking && reason == reasonEstablished {
		r.reflector = reflector
		if module != 0 {
			r.reflector += " " + string(module)
		}
	} else {
		r.reflector = ""
	}
}

func (r *logReporter) voiceStart(source string, _ *m17.LSF, lateEntry bool, _ float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.late[source] = lateEntry
}

func (r *logReporter) voiceEnd(source string, lsf *m17.LSF, frames int, ber float64, lost bool) {
	r.mu.Lock()
	late := r.late[source]
	delete(r.late, source)
	r.mu.Unlock()
	var notes []string
	notes = append(notes, fmt.Sprintf("%.1f s", (time.Duration(frames)*m17.FrameTime).Seconds()))
	if source == "rf" {
		// Decode quality over the whole stream: the one number to compare
		// when tuning receive gain. Lower is better, and it is objective in
		// a way that "sounds better" is not. It is the channel bit error
		// rate before error correction, the share of received bits whose
		// hard decision differed from the re-encoded decoded stream, and
		// means the same for every modem, soft bits or hard.
		notes = append(notes, fmt.Sprintf("bit error rate %.2f%% before FEC", ber))
	}
	if late {
		notes = append(notes, "joined late")
	}
	if lost {
		notes = append(notes, "no last frame")
	}
	log.Printf("[INFO] %s voice %s: %s", r.origin(source, lsf), r.addresses(source, lsf), strings.Join(notes, ", "))
}

func (r *logReporter) packet(source string, lsf *m17.LSF, p *m17.Packet, ber float64) {
	var notes []string
	if p.Type == m17.PacketTypeSMS {
		text := []rune(p.SMSText())
		if len(text) > 60 {
			text = append(text[:57], []rune("...")...)
		}
		notes = append(notes, fmt.Sprintf("SMS %q", string(text)))
	} else {
		notes = append(notes, fmt.Sprintf("type %d, %d bytes", p.Type, len(p.Payload)))
	}
	if source == "rf" {
		notes = append(notes, fmt.Sprintf("bit error rate %.2f%% before FEC", ber))
	}
	log.Printf("[INFO] %s packet %s: %s", r.origin(source, lsf), r.addresses(source, lsf), strings.Join(notes, ", "))
}

// origin is where a transmission came from: RF, the reflector, or the
// gateway itself, whose own are reported as network traffic.
func (r *logReporter) origin(source string, lsf *m17.LSF) string {
	switch {
	case source == "rf":
		return "RF"
	case lsf.Src == r.callsign:
		return "Gateway"
	default:
		return "Reflector"
	}
}

// addresses is "from SRC to DST", and the reflector for its traffic.
func (r *logReporter) addresses(source string, lsf *m17.LSF) string {
	s := fmt.Sprintf("from %s to %s", lsf.Src.Callsign(), lsf.Dst.Callsign())
	if r.origin(source, lsf) == "Reflector" {
		r.mu.Lock()
		if r.reflector != "" {
			s += " (" + r.reflector + ")"
		}
		r.mu.Unlock()
	}
	return s
}
