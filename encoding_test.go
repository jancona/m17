package m17

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
)

func TestEncodeCallsign(t *testing.T) {
	type args struct {
		callsign string
	}
	tests := []struct {
		name    string
		args    args
		want    *EncodedCallsign
		wantErr bool
	}{
		{name: "N1ADJ",
			args:    args{callsign: "N1ADJ"},
			want:    &EncodedCallsign{0, 0, 1, 138, 146, 174},
			wantErr: false,
		},
		{name: "N1ADJ R",
			args:    args{callsign: "N1ADJ R"},
			want:    &EncodedCallsign{0, 17, 44, 18, 146, 174},
			wantErr: false,
		},
		{name: "SP/N1ADJ",
			args:    args{callsign: "SP/N1ADJ"},
			want:    &EncodedCallsign{1, 129, 83, 62, 220, 19},
			wantErr: false,
		},
		{name: "SP5/N1ADJ",
			args:    args{callsign: "SP5/N1ADJ"},
			want:    &EncodedCallsign{60, 53, 1, 210, 198, 147},
			wantErr: false,
		},
		{name: "N1ADJ/SP",
			args:    args{callsign: "N1ADJ/SP"},
			want:    &EncodedCallsign{2, 117, 98, 37, 146, 174},
			wantErr: false,
		},
		{name: "N1ADJ/SP5",
			args:    args{callsign: "N1ADJ/SP5"},
			want:    &EncodedCallsign{193, 49, 130, 37, 146, 174},
			wantErr: false,
		},
		{name: "n1adj",
			args:    args{callsign: "N1ADJ"},
			want:    &EncodedCallsign{0, 0, 1, 138, 146, 174},
			wantErr: false,
		},
		{name: "too long",
			args:    args{callsign: "very long call"},
			wantErr: true,
		},
		{name: "Bad Char",
			args:    args{callsign: "N1ADJ*"},
			wantErr: true,
		},
		{name: "@all",
			args:    args{callsign: "@all"},
			want:    &EncodedCallsign{0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
			wantErr: false,
		},
		{name: "#all",
			args:    args{callsign: "#ALL"},
			want:    &EncodedCallsign{238, 107, 40, 0, 76, 225},
			wantErr: false,
		},
		{name: "#OTHER",
			args:    args{callsign: "#OTHER"},
			want:    &EncodedCallsign{238, 107, 42, 196, 55, 47},
			wantErr: false,
		},
		{name: "N1ADJ   R",
			args:    args{callsign: "N1ADJ   R"},
			want:    &EncodedCallsign{107, 73, 211, 138, 146, 174},
			wantErr: false,
		},
		{name: "M17-M17 C",
			args:    args{callsign: "M17-M17 C"},
			want:    &EncodedCallsign{18, 2, 188, 206, 202, 237},
			wantErr: false,
		},
		{name: "URF987  A",
			args:    args{callsign: "URF987  A"},
			want:    &EncodedCallsign{5, 246, 181, 255, 128, 101},
			wantErr: false,
		},
		{name: "M17-M17",
			args:    args{callsign: "M17-M17"},
			want:    &EncodedCallsign{0, 33, 25, 206, 202, 237},
			wantErr: false,
		},
		{name: "RLY001",
			args:    args{callsign: "RLY001"},
			want:    &EncodedCallsign{0, 0, 175, 31, 172, 50},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := EncodeCallsign(tt.args.callsign)
			if (err != nil) != tt.wantErr {
				t.Errorf("EncodeCallsign() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("EncodeCallsign() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDecodeCallsign(t *testing.T) {
	type args struct {
		encoded []byte
	}
	tests := []struct {
		name    string
		args    args
		want    string
		wantErr bool
	}{
		{name: "too long",
			args: args{
				encoded: []byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF},
			},
			wantErr: true,
		},
		{name: "N1ADJ",
			args: args{
				encoded: []byte{0, 0, 1, 138, 146, 174},
			},
			want:    "N1ADJ",
			wantErr: false,
		},
		{name: "@ALL",
			args: args{
				encoded: []byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF},
			},
			want:    "@ALL",
			wantErr: false,
		},
		{name: "#all",
			args: args{
				encoded: []byte{238, 107, 40, 0, 76, 225},
			},
			want:    "#ALL",
			wantErr: false,
		},
		{name: "#OTHER",
			args: args{
				encoded: []byte{238, 107, 42, 196, 55, 47},
			},
			want: "#OTHER",
		},
		{name: "M17-TAE B",
			args: args{
				encoded: []byte{0xb, 0xf0, 0x90, 0x0, 0xba, 0xed},
			},
			want: "M17-TAE B",
		},
		{name: "N7TAE",
			args: args{
				encoded: []byte{0x47, 0x86, 0x8c, 0xc4, 0xcc, 0x5e},
			},
			want: "N7TAE   L",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := DecodeCallsign(tt.args.encoded)
			if (err != nil) != tt.wantErr {
				t.Errorf("DecodeCallsign() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got != tt.want {
				t.Errorf("DecodeCallsign() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNormalizeCallsignModule(t *testing.T) {
	type args struct {
		callsign string
	}
	tests := []struct {
		name string
		args args
		want string
	}{
		{"N1ADJ",
			args{"N1ADJ"},
			"N1ADJ"},
		{"N1ADJ A",
			args{"N1ADJ A"},
			"N1ADJ   A"},
		{"#ALL A",
			args{"#ALL A"},
			"#ALL A"},
		{"N1ADJABCD A",
			args{"N1ADJABCD A"},
			"N1ADJABCD A"},
		{"empty", args{""}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NormalizeCallsignModule(tt.args.callsign); got != tt.want {
				t.Errorf("NormalizeCallsignModule() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCSRegex(t *testing.T) {
	type args struct {
		callsign string
	}
	tests := []struct {
		name string
		args args
		want []int
	}{
		{name: "N1ADJ",
			args: args{callsign: "N1ADJ"},
			want: []int{0, 5},
		},
		{name: "N1ADJ B",
			args: args{callsign: "N1ADJ B"},
			want: []int{0, 5},
		},
		{name: "N1ADJ - Jim",
			args: args{callsign: "N1ADJ - Jim"},
			want: []int{0, 5},
		},
		{name: "Jim - N1ADJ",
			args: args{callsign: "Jim - N1ADJ"},
			want: []int{6, 11},
		},
		{name: "SP5/N1ADJ",
			args: args{callsign: "SP5/N1ADJ"},
			want: []int{0, 9},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CallsignRegex.FindStringIndex(tt.args.callsign)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("callsignRegex.FindStringIndex() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestIsBroadcast(t *testing.T) {
	all, err := EncodeCallsign("#ALL")
	if err != nil {
		t.Fatal(err)
	}
	w1aw, err := EncodeCallsign("W1AW")
	if err != nil {
		t.Fatal(err)
	}
	// ALL: 1 + 12*40 + 12*40*40
	plainAll := EncodedCallsign{0, 0, 0, 0, 0x4c, 0xe1}
	if e, err := EncodeCallsign("ALL"); err != nil || *e != plainAll {
		t.Fatalf("EncodeCallsign(ALL) = %v, %v; want %x", e, err, plainAll[:])
	}
	for _, tt := range []struct {
		dst  EncodedCallsign
		want bool
	}{{EncodedDestinationAllBytes, true}, {*all, true}, {plainAll, true}, {*w1aw, false}} {
		if got := IsBroadcast(tt.dst); got != tt.want {
			t.Errorf("IsBroadcast(%s) = %v, want %v", tt.dst.Callsign(), got, tt.want)
		}
	}
}

// TestEncodeEmptyCallsign: the empty string encodes to the reserved address
// 0, like a string of only spaces (A.2), and ValidateCallsign rejects it.
func TestEncodeEmptyCallsign(t *testing.T) {
	for _, cs := range []string{"", " ", "         "} {
		e, err := EncodeCallsign(cs)
		if err != nil {
			t.Errorf("EncodeCallsign(%q): %v", cs, err)
		} else if *e != (EncodedCallsign{}) {
			t.Errorf("EncodeCallsign(%q) = %x, want 0", cs, e[:])
		}
		if ValidateCallsign(cs) == nil {
			t.Errorf("ValidateCallsign(%q) passed", cs)
		}
	}
}

// TestEncodeCallsignVectors checks strings the spec encodes that don't look
// like callsigns. The expected addresses are from the M17 conformance
// vectors callsign/encode/<name> (spec 2.1.1 Appendix A.1-A.3).
func TestEncodeCallsignVectors(t *testing.T) {
	for _, tt := range []struct{ name, callsign, hex string }{
		{"shortest-a", "A", "000000000001"},
		{"longest-dots", ".........", "ee6b27ffffff"},
		{"alphabet-a-i", "ABCDEFGHI", "36dce8624b11"},
		{"alphabet-j-r", "JKLMNOPQR", "6de1f19d5ec2"},
		{"alphabet-s-z-0", "STUVWXYZ0", "a4e6fad87273"},
		{"alphabet-1-9", "123456789", "dbec04138624"},
		{"alphabet-punct", "A-/.", "000000270949"},
		{"echo", "ECHO", "0000000ed87d"},
		{"embedded-space", "A B", "000000000c81"},
		{"trailing-spaces", "ABC      ", "000000001311"},
		{"only-space", " ", "000000000000"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := EncodeCallsign(tt.callsign)
			if err != nil {
				t.Fatalf("EncodeCallsign(%q): %v", tt.callsign, err)
			}
			if h := hex.EncodeToString(got[:]); h != tt.hex {
				t.Errorf("EncodeCallsign(%q) = %s, want %s", tt.callsign, h, tt.hex)
			}
		})
	}
}

func TestEncodeCallsignErrors(t *testing.T) {
	for _, cs := range []string{"#", "ABCDEFGHIJ", "#ABCDEFGHI", "N1ADJ*", "A_B", "@FOO", "A#B", "ÀB"} {
		if e, err := EncodeCallsign(cs); err == nil {
			t.Errorf("EncodeCallsign(%q) = %x, want an error", cs, e[:])
		}
	}
	// Lowercase is uppercased
	lower, err := EncodeCallsign("echo")
	if err != nil {
		t.Fatal(err)
	}
	if upper, _ := EncodeCallsign("ECHO"); *lower != *upper {
		t.Errorf("echo = %x, ECHO = %x", lower[:], upper[:])
	}
}

// TestEncodeDecodeRoundTrip: any string of the alphabet without trailing
// spaces decodes to itself.
func TestEncodeDecodeRoundTrip(t *testing.T) {
	r := rand.New(rand.NewPCG(17, 17))
	for range 20000 {
		b := make([]byte, 1+r.IntN(MaxCallsignLen))
		for i := range b {
			b[i] = m17Chars[r.IntN(len(m17Chars))]
		}
		cs := strings.TrimRight(string(b), " ")
		if cs == "" {
			continue // decodes to "", the reserved address 0
		}
		e, err := EncodeCallsign(cs)
		if err != nil {
			t.Fatalf("EncodeCallsign(%q): %v", cs, err)
		}
		got, err := DecodeCallsign(e[:])
		if err != nil {
			t.Fatalf("DecodeCallsign(%x) from %q: %v", e[:], cs, err)
		}
		if got != cs {
			t.Fatalf("%q encoded to %x and decoded to %q", cs, e[:], got)
		}
	}
}

// oldEncodeCallsign is EncodeCallsign as it was before it took every string
// of the M17 alphabet. ValidateCallsign must accept and reject what it did.
func oldEncodeCallsign(callsign string) (*EncodedCallsign, error) {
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
		if !roomRegex.MatchString(callsign) {
			return nil, fmt.Errorf("room name '%s' is not valid", callsign)
		}
	} else {
		if !exactCallsignRegex.MatchString(callsign) && !reflectorRegex.MatchString(callsign) {
			return nil, fmt.Errorf("callsign '%s' is not valid", callsign)
		}
	}
	var address uint64 = 0
	var ret EncodedCallsign
	for i := min(len(callsign), 9) - 1; i >= start; i-- {
		var val byte = 0
		switch {
		case callsign[i] == ' ':
			val = 0
		case 'A' <= callsign[i] && callsign[i] <= 'Z':
			val = callsign[i] - 'A' + 1
		case '0' <= callsign[i] && callsign[i] <= '9':
			val = callsign[i] - '0' + 27
		case callsign[i] == '-':
			val = 37
		case callsign[i] == '/':
			val = 38
		case callsign[i] == '.':
			val = 39
		case 'a' <= callsign[i] && callsign[i] <= 'z':
			val = callsign[i] - 'a' + 1
		default:
			return nil, fmt.Errorf("callsign '%s' contains invalid character '%s' (%d)", callsign, string(callsign[i]), callsign[i])
		}
		address = 40*address + uint64(val)
	}
	if start == 1 {
		address += MaxEncodedCallsign + 1
	}
	for i := 5; i >= 0; i-- {
		ret[i] = byte(address & 0xff)
		address /= 0x100
	}
	return &ret, nil
}

// validatorInputs are the inputs of the tests here and in the apps, and
// what people typically type into the apps.
var validatorInputs = []string{
	// callsigns
	"N1ADJ", "n1adj", "N1ADJ R", "N1ADJ   R", "N1ADJ G", "N1ADJ B", "N1ADJ A", "n1adj a", "SP/N1ADJ", "SP5/N1ADJ",
	"N1ADJ/SP", "N1ADJ/SP5", "N1ADJ/P", "N1ADJ/M", "N1ADJ-9", "N1ADJ 9", "K0RET-2", "K0RET 2", "W1AW", "AB1CD",
	"N0CALL", "N7TAE", "N7TAE   L", "2E0ABC", "9A1AA", "VE3XYZ", "HB9ABC", "4U1UN", "N1ADJ.", "N1ADJ*",
	"N1ADJ+", "N1ADJ !", "N1ADJ#", "N1ADJ,1", "N1ADJ(", "N1ADJ_", "X123A", "AB1", "1A1A",
	// reflectors and commands
	"M17-M17", "M17-M17 C", "m17-m17 c", "M17-TAE B", "URF987  A", "URF987", "RLY001", "PARROT", "PARROT A",
	"M17-M17 ", "M17-M17  ", "M17-M17 1", "M17-ABCD", "M17-AB", "M17-AB C", "ECHO", "UNLINK", "ALL", "INFO",
	"LOCALHOST P", "127.0.0.1 P", "1.2.3.4 P", "REF.ORG P", "M17.ORG",
	// rooms and broadcast
	"@ALL", "@all", "@FOO", "#", "#ALL", "#all", "#OTHER", "# ", "#A B", "#A*B", "#A#B", "#ABCDEFGH", "#ABCDEFGHI", "#AB@",
	// the vectors and other edge cases
	"", " ", "  ", "A", ".........", "ABCDEFGHI", "A-/.", "A B", "ABC      ", "very long call", "ÀB", "ſ1ADJ",
	"N1ADJ\x00", "N1\tADJ",
}

func TestValidateCallsignMatchesOldEncoder(t *testing.T) {
	check := func(cs string) {
		t.Helper()
		old, oldErr := oldEncodeCallsign(cs)
		err := ValidateCallsign(cs)
		if (err == nil) != (oldErr == nil) || (err != nil && err.Error() != oldErr.Error()) {
			t.Errorf("ValidateCallsign(%q) = %v, old EncodeCallsign: %v", cs, err, oldErr)
			return
		}
		if err != nil {
			return
		}
		e, err := EncodeCallsign(cs)
		if err != nil {
			t.Errorf("ValidateCallsign(%q) passed, EncodeCallsign: %v", cs, err)
		} else if *e != *old {
			t.Errorf("EncodeCallsign(%q) = %x, old EncodeCallsign %x", cs, e[:], old[:])
		}
	}
	for _, cs := range validatorInputs {
		check(cs)
	}
	// Random strings near the shapes the regexes look for
	const chars = " ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-/.abcxyz#@*!+,_"
	r := rand.New(rand.NewPCG(1, 7))
	for range 200000 {
		b := make([]byte, r.IntN(11))
		for i := range b {
			switch r.IntN(3) {
			case 0:
				b[i] = 'A' + byte(r.IntN(26))
			case 1:
				b[i] = '0' + byte(r.IntN(10))
			default:
				b[i] = chars[r.IntN(len(chars))]
			}
		}
		check(string(b))
	}
}

func TestShapeValidators(t *testing.T) {
	for _, tt := range []struct {
		s                         string
		callsign, reflector, room bool
	}{
		{"N1ADJ", true, false, false},
		{"n1adj b", true, false, false},
		{"SP5/N1ADJ", true, false, false},
		{"K0RET-2", true, true, false}, // fits both shapes
		{"N1ADJ*", false, false, false},
		{"N1ADJ/SP5/P", false, false, false},
		{"M17-M17", false, true, false},
		{"M17-M17 C", false, true, false},
		{"URF987  A", false, true, false},
		{"RLY001", false, true, false},
		{"PARROT", false, true, false},
		{"M17-M17 ", false, false, false},
		{"#ALL", false, false, true},
		{"#A*B", false, false, false},
		{"#", false, false, false},
		{"#ABCDEFGHI", false, false, false},
		{"ECHO", false, false, false},
		{"ALL", false, false, false},
		{"@ALL", false, false, false},
		{" ", false, false, false},
		{"", false, false, false},
	} {
		if got := IsAmateurCallsign(tt.s); got != tt.callsign {
			t.Errorf("IsAmateurCallsign(%q) = %v", tt.s, got)
		}
		if got := IsReflectorName(tt.s); got != tt.reflector {
			t.Errorf("IsReflectorName(%q) = %v", tt.s, got)
		}
		if got := IsRoomName(tt.s); got != tt.room {
			t.Errorf("IsRoomName(%q) = %v", tt.s, got)
		}
	}
	// ValidateCallsign is @ALL or one of the shapes
	for _, cs := range validatorInputs {
		any := strings.EqualFold(cs, DestinationAll) || IsAmateurCallsign(cs) || IsReflectorName(cs) || IsRoomName(cs)
		if err := ValidateCallsign(cs); (err == nil) != any {
			t.Errorf("ValidateCallsign(%q) = %v, but the Is functions say %v", cs, err, any)
		}
	}
}
