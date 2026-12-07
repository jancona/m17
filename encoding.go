package m17

import (
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
)

const (
	EncodedCallsignLen    = 6
	MaxCallsignLen        = 9
	DestinationAll        = "@ALL"
	EncodedDestinationAll = 0xFFFFFFFFFFFF
	MaxEncodedCallsign    = 0xEE6B27FFFFFF
	SpecialEncodedRange   = 268697600000000 //40^9+40^8
)

var EncodedDestinationAllBytes = EncodedCallsign{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}

// IsBroadcast reports whether dst is a broadcast: the broadcast address
// (@ALL), or the callsigns ALL or #ALL.
func IsBroadcast(dst EncodedCallsign) bool {
	if dst == EncodedDestinationAllBytes {
		return true
	}
	switch dst.Callsign() {
	case "ALL", "#ALL":
		return true
	}
	return false
}

const m17Chars = " ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-/."

// The shape checks behind IsAmateurCallsign, IsReflectorName and IsRoomName.
// In the classes [ -/\.] and [A-Z0-9 -/\.], " -/" is the range from space to
// '/', so they also allow !"#$%&'()*+, which those functions and ValidateCallsign
// reject after.
var exactCallsignRegex = regexp.MustCompile(`^([0-9]?[A-Z]{1,2}[0-9]{0,2}/)?[0-9]?[A-Z]{1,2}[0-9]{1,2}[A-Z]{1,4}([ -/\.][A-Z0-9 -/\.]*)?$`)
var reflectorRegex = regexp.MustCompile(`^[A-Z][-A-Z0-9]{5,6}( +[ A-Z])?$`)
var roomRegex = regexp.MustCompile(`^#[A-Z0-9 -/\.]+$`)

var CallsignRegex = regexp.MustCompile(`([a-zA-Z0-9]{1,3}/)?[a-zA-Z0-9]{1,3}[0-9][a-zA-Z0-9]{0,3}[a-zA-Z](/[a-zA-Z0-9]{1,3})?`)

// EncodeCallsign encodes callsign as an M17 address (spec Appendix A.2): the
// base-40 value of up to 9 characters of the M17 alphabet (space, A-Z, 0-9,
// '-', '/', '.'), first character least significant. Lowercase letters are
// uppercased. Trailing spaces don't change the address, and a string of only
// spaces encodes to 0, which A.3 reserves.
//
// The string need not look like a callsign: A.2 lets applications use other
// strings, such as ECHO or UNLINK. To check that a person typed a callsign,
// a reflector name or a room, use [ValidateCallsign] or the Is functions it
// is built on.
//
// Two strings are handled apart from the spec encoding: @ALL encodes to the
// broadcast address, 0xFFFFFFFFFFFF (A.3), and a string starting with '#'
// encodes the rest of it above the standard range, at 40^9 plus its value.
// The # room range is a convention of this library, not part of spec 2.1.1.
//
// The empty string, a string over 9 bytes, a '#' alone and any character
// outside the alphabet are errors.
func EncodeCallsign(callsign string) (*EncodedCallsign, error) {
	if callsign == "" {
		return nil, errors.New("callsign is empty")
	}
	if len(callsign) > MaxCallsignLen {
		return nil, fmt.Errorf("callsign '%s' too long, max %d", callsign, MaxCallsignLen)
	}
	callsign = strings.ToUpper(callsign)
	if callsign == DestinationAll {
		return &EncodedDestinationAllBytes, nil
	}
	start := 0
	if callsign[0] == '#' {
		start = 1
		if len(callsign) == 1 {
			return nil, fmt.Errorf("room name '%s' is not valid", callsign)
		}
	}

	var address uint64 = 0 // the calculated address in host byte order
	// process each char from the end to the beginning
	for i := len(callsign) - 1; i >= start; i-- {
		val := strings.IndexByte(m17Chars, callsign[i])
		if val < 0 {
			return nil, fmt.Errorf("callsign '%s' contains invalid character '%s' (%d)", callsign, string(callsign[i]), callsign[i])
		}
		address = 40*address + uint64(val)
	}

	if start == 1 { // starts with a hash?
		address += MaxEncodedCallsign + 1 //40^9
	}

	var ret EncodedCallsign
	for i := 5; i >= 0; i-- { // put it in network byte order
		ret[i] = byte(address & 0xff)
		address /= 0x100
	}
	return &ret, nil
}

// inAlphabet reports whether every byte of s is in the M17 alphabet.
func inAlphabet(s string) bool {
	for i := 0; i < len(s); i++ {
		if strings.IndexByte(m17Chars, s[i]) < 0 {
			return false
		}
	}
	return true
}

// IsAmateurCallsign reports whether s, uppercased, has the shape of an
// amateur radio callsign that fits in an M17 address: at most 9 characters
// of the M17 alphabet, such as N1ADJ, SP5/N1ADJ or N1ADJ/P, optionally
// followed by a space, '-', '/' or '.' and more, such as N1ADJ B (a module)
// or K0RET-2. It checks only the shape, not that the callsign was issued.
func IsAmateurCallsign(s string) bool {
	s = strings.ToUpper(s)
	return len(s) <= MaxCallsignLen && inAlphabet(s) && exactCallsignRegex.MatchString(s)
}

// IsReflectorName reports whether s, uppercased, has the shape of an M17
// reflector name, optionally with a module: a letter and then 5 or 6
// letters, digits or '-', such as M17-M17, then optionally spaces and a
// module letter, such as M17-M17 C or URF987  A.
func IsReflectorName(s string) bool {
	s = strings.ToUpper(s)
	return len(s) <= MaxCallsignLen && inAlphabet(s) && reflectorRegex.MatchString(s)
}

// IsRoomName reports whether s, uppercased, is a room name: '#' followed by
// 1 to 8 characters of the M17 alphabet, such as #ALL. Rooms are this
// library's convention (see [EncodeCallsign]), not part of the M17 spec.
func IsRoomName(s string) bool {
	s = strings.ToUpper(s)
	return len(s) <= MaxCallsignLen && roomRegex.MatchString(s) && inAlphabet(s[1:])
}

// ValidateCallsign checks an address a person typed or configured: it
// returns nil if s, uppercased, is @ALL, a room name ([IsRoomName]), an
// amateur callsign ([IsAmateurCallsign]) or a reflector name with an optional
// module ([IsReflectorName]), and an error saying why not otherwise. It
// accepts what EncodeCallsign accepted before EncodeCallsign took every
// string of the M17 alphabet, and returns the same errors.
//
// Use it on input from people and configuration files, not on addresses
// received over the air or the network, which may be any M17 address.
func ValidateCallsign(s string) error {
	if s == "" {
		return errors.New("callsign is empty")
	}
	if len(s) > MaxCallsignLen {
		return fmt.Errorf("callsign '%s' too long, max %d", s, MaxCallsignLen)
	}
	s = strings.ToUpper(s)
	if s == DestinationAll {
		return nil
	}
	start := 0
	if s[0] == '#' {
		start = 1
		if !roomRegex.MatchString(s) {
			return fmt.Errorf("room name '%s' is not valid", s)
		}
	} else if !exactCallsignRegex.MatchString(s) && !reflectorRegex.MatchString(s) {
		return fmt.Errorf("callsign '%s' is not valid", s)
	}
	// The regexes allow some characters outside the alphabet: EncodeCallsign
	// rejected those, last character first
	for i := min(len(s), MaxCallsignLen) - 1; i >= start; i-- {
		if strings.IndexByte(m17Chars, s[i]) < 0 {
			return fmt.Errorf("callsign '%s' contains invalid character '%s' (%d)", s, string(s[i]), s[i])
		}
	}
	return nil
}

func DecodeCallsign(encoded []byte) (string, error) {
	if len(encoded) != EncodedCallsignLen {
		return "", fmt.Errorf("encoded callsign length (%d) != %d", len(encoded), EncodedCallsignLen)
	}
	var callsign string
	if encoded == nil { // nothing in , nothing out
		return callsign, nil
	}
	// calculate the address in host byte order
	var address uint64 = 0

	for i := 0; i < 6; i++ {
		address = address*0x100 + uint64(encoded[i])
	}

	if address == EncodedDestinationAll {
		return DestinationAll, nil
	} else if address > MaxEncodedCallsign {
		if address >= SpecialEncodedRange {
			return "", fmt.Errorf("encoded callsign value (%x) is not valid", address)
		}
		callsign = "#"
		address -= MaxEncodedCallsign + 1
	}

	for i := 0; address != 0; i++ {
		// the current character is the address modulus 40
		callsign += string(m17Chars[address%40])
		address /= 40 // keep dividing the address until there ’s nothing left
	}
	return callsign, nil
}

// For regular callsigns, if the callsign ends with a space followed by a module letter,
// put the module letter in position 9 (the convention) with spaces preceding it
func NormalizeCallsignModule(callsign string) string {
	if callsign == "" {
		return ""
	}
	old := callsign
	callsign = strings.ToUpper(callsign)
	l := len(callsign)
	if callsign[0] != '#' || l > 9 {
		if l >= 3 && l < 9 && callsign[l-2] == ' ' && callsign[l-1] >= 'A' && callsign[l-1] <= 'Z' {
			callsign = callsign[:l-1] + "         "[:9-l] + callsign[l-1:]
		}
	}
	log.Printf("[DEBUG] normalized callsign %s to %s", old, callsign)
	return callsign
}
