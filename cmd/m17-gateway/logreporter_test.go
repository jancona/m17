package main

import (
	"bytes"
	"log"
	"os"
	"strings"
	"testing"

	"github.com/jancona/m17"
)

// The log gets one INFO line for each transmission and packet, saying who,
// from where and what went wrong.
func TestLogReporter(t *testing.T) {
	var b bytes.Buffer
	log.SetOutput(&b)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(os.Stderr)
		log.SetFlags(log.LstdFlags)
	})
	gw, err := m17.EncodeCallsign("N1GW")
	if err != nil {
		t.Fatal(err)
	}
	lsf := func(src, dst string, typ m17.LSFType) *m17.LSF {
		l, err := m17.NewLSF(dst, src, typ, m17.LSFDataTypeVoice, 0)
		if err != nil {
			t.Fatal(err)
		}
		return &l
	}
	r := newLogReporter(*gw)
	r.link(linkLinking, reasonEstablished, "M17-KCW", 'A')

	rf := lsf("N0CALL", "#ALL", m17.LSFTypeStream)
	r.voiceStart("rf", rf, false, 0)
	r.voiceEnd("rf", rf, 105, 0.834, false)

	net := lsf("K0EHT", "@ALL", m17.LSFTypeStream)
	r.voiceStart("network", net, true, 0)
	r.voiceEnd("network", net, 50, 0, true)

	own := lsf("N1GW", "N0CALL", m17.LSFTypeStream)
	r.voiceStart("network", own, false, 0)
	r.voiceEnd("network", own, 25, 0, false)

	sms, err := m17.NewPacket("N1ADJ", "N0CALL", m17.PacketTypeSMS, []byte("hello\x00"))
	if err != nil {
		t.Fatal(err)
	}
	r.packet("rf", sms.LSF, sms, 0.5)

	r.link(linkRelinking, "", "M17-KCW", 'A')
	r.voiceStart("network", net, false, 0)
	r.voiceEnd("network", net, 25, 0, false)

	want := []string{
		"[INFO] RF voice from N0CALL to #ALL: 4.2 s, bit error rate 0.83% before FEC",
		"[INFO] Reflector voice from K0EHT to @ALL (M17-KCW A): 2.0 s, joined late, no last frame",
		"[INFO] Gateway voice from N1GW to N0CALL: 1.0 s",
		`[INFO] RF packet from N0CALL to N1ADJ: SMS "hello", bit error rate 0.50% before FEC`,
		"[INFO] Reflector voice from K0EHT to @ALL: 1.0 s",
	}
	got := strings.Split(strings.TrimSpace(b.String()), "\n")
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
