package server

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	fap "github.com/hessu/go-aprs-fap"

	"github.com/jancona/m17"
)

func TestValidAPRSCallsign(t *testing.T) {
	for cs, want := range map[string]bool{
		"N1ADJ":      true,
		"W2JJT-7":    true,
		"VK2ABC-15":  true,
		"N0/":        false, // would make a g/N0/* filter, which matches everything
		"N0":         true,
		"W1AW/P":     false,
		"W1AW.":      false,
		"":           false,
		"W1AW-":      false,
		"W1AW-123":   false,
		"ABCDEFGH-1": false, // too long for APRS-IS
	} {
		if got := validAPRSCallsign(cs); got != want {
			t.Errorf("validAPRSCallsign(%q) = %v, want %v", cs, got, want)
		}
	}
}

// A callsign from M17 that is not a valid APRS callsign must not reach the
// APRS-IS filter.
func TestGetOrAddUserRejectsFilterSyntax(t *testing.T) {
	m := &APRSModule{users: map[string]*aprsUser{}}
	if u := m.getOrAddUser("N0/"); u != nil {
		t.Errorf("getOrAddUser(%q) = %+v, want nil", "N0/", u)
	}
	if u := m.getOrAddUser("N1ADJ 7"); u == nil || u.aprsCallsign != "N1ADJ-7" {
		t.Errorf("getOrAddUser(%q) = %+v, want N1ADJ-7", "N1ADJ 7", u)
	}
	f := m.buildFilter()
	if f != "g/N1ADJ-7" {
		t.Errorf("filter = %q, want %q", f, "g/N1ADJ-7")
	}
	if strings.Count(f, "/") != 1 {
		t.Errorf("filter %q has more than one entry", f)
	}
}

// Bytes after the text's NUL terminator must not be sent to APRS-IS.
func TestAPRSHandlePacketEndsTextAtNUL(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	lines := make(chan string, 10)
	go func() {
		defer close(lines)
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		for sc := bufio.NewScanner(c); sc.Scan(); {
			if strings.HasPrefix(sc.Text(), "user ") {
				fmt.Fprint(c, "# logresp N0CALL verified, server TEST\r\n")
			}
			lines <- sc.Text()
		}
	}()
	conn, err := fap.Dial(ln.Addr().String(), "N0CALL", "0", "test", "0")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	m := &APRSModule{conn: conn, users: map[string]*aprsUser{}}
	p, err := m17.NewPacket("W1AW", "N1ADJ", m17.PacketTypeSMS, []byte("hi there\x00%m"))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.HandlePacket(*p); err != nil {
		t.Fatal(err)
	}
	timeout := time.After(5 * time.Second)
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatal("connection closed before the message was sent")
			}
			if !strings.HasPrefix(l, "N1ADJ>") {
				continue // login or filter
			}
			if want := "N1ADJ>" + deviceID + "::W1AW     :hi there"; l != want {
				t.Errorf("sent %q, want %q", l, want)
			}
			return
		case <-timeout:
			t.Fatal("no message sent")
		}
	}
}
