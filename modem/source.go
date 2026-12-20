package modem

import (
	"fmt"

	"github.com/jancona/m17"
)

// streamSource says, for the log, who a voice stream being transmitted is
// from: the callsign the gateway's dashboard shows for it, and where it came
// from, the reflector and module or "local". For example "from N0CALL
// (M17-KCW A)".
//
// The gateway puts its own callsign in the source of a stream it relays,
// from the reflector or repeated from local RF, and moves the sender's to
// the first Extended Callsign Data callsign. A reflector stream also has the
// reflector and module as the second. A stream without ECD is the
// gateway's own, an announcement or an echo, and the dashboard shows the
// gateway's callsign for those.
func streamSource(lsf *m17.LSF) string {
	callsign := lsf.Src.Callsign()
	if e := lsf.ECD(); e != nil && *e.Callsign1 != (m17.EncodedCallsign{}) {
		callsign = e.Callsign1.Callsign()
	}
	return fmt.Sprintf("from %s (%s)", callsign, lsfOrigin(lsf))
}

// packetSource is streamSource for a packet. The gateway leaves a packet's
// source as it is.
func packetSource(lsf *m17.LSF) string {
	return fmt.Sprintf("from %s (%s)", lsf.Src.Callsign(), lsfOrigin(lsf))
}

// lsfOrigin is the reflector and module that the gateway put in the second
// ECD callsign of what it relays from the reflector, or "local".
func lsfOrigin(lsf *m17.LSF) string {
	if e := lsf.ECD(); e != nil && *e.Callsign2 != (m17.EncodedCallsign{}) {
		return e.Callsign2.Callsign()
	}
	return "local"
}

// times is n as a count of times, for the log: "once", "2 times".
func times[N ~int | ~int32](n N) string {
	if n == 1 {
		return "once"
	}
	return fmt.Sprintf("%d times", n)
}
