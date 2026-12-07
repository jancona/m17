package m17

import (
	"bytes"
	"encoding/hex"
	"testing"
)

// The packet/specifier/* conformance vectors (spec 3.3.2).
var packetTypeVectors = []struct {
	t    PacketType
	want string
}{
	{0x000000, "00"},
	{0x000005, "05"},
	{0x00007f, "7f"},
	{0x000080, "c280"},
	{0x0007ff, "dfbf"},
	{0x000800, "e0a080"},
	{0x00ffff, "efbfbf"},
	{0x010000, "f0908080"},
	{0x1fffff, "f7bfbfbf"},
}

func TestAppendPacketTypeVectors(t *testing.T) {
	for _, v := range packetTypeVectors {
		got, err := AppendPacketType(nil, v.t)
		if err != nil {
			t.Errorf("AppendPacketType(%#x): %v", v.t, err)
			continue
		}
		if h := hex.EncodeToString(got); h != v.want {
			t.Errorf("AppendPacketType(%#x) = %s, want %s", v.t, h, v.want)
		}
		want, _ := hex.DecodeString(v.want)
		dt, n, err := DecodePacketType(append(want, 0xAA, 0xBB))
		if err != nil || dt != v.t || n != len(want) {
			t.Errorf("DecodePacketType(%s) = %#x, %d, %v, want %#x, %d", v.want, dt, n, err, v.t, len(want))
		}
	}
}

func TestPacketTypeRoundTrip(t *testing.T) {
	var vals []PacketType
	for v := PacketType(0); v <= MaxPacketType; v += 997 {
		vals = append(vals, v)
	}
	// Surrogates, the values just past Unicode, and every length boundary.
	for v := PacketType(0xD7FE); v <= 0xE001; v++ {
		vals = append(vals, v)
	}
	for v := PacketType(0x10FFF0); v <= 0x110010; v++ {
		vals = append(vals, v)
	}
	vals = append(vals, 0x7f, 0x80, 0x7ff, 0x800, 0xfffd, 0xffff, 0x10000, 0x1ffffe, MaxPacketType)
	for _, v := range vals {
		b, err := AppendPacketType([]byte{0x99}, v)
		if err != nil {
			t.Fatalf("AppendPacketType(%#x): %v", v, err)
		}
		wantLen := 4
		switch {
		case v < 0x80:
			wantLen = 1
		case v < 0x800:
			wantLen = 2
		case v < 0x10000:
			wantLen = 3
		}
		if len(b) != 1+wantLen || b[0] != 0x99 {
			t.Fatalf("AppendPacketType(%#x) = % x, want 0x99 then %d bytes", v, b, wantLen)
		}
		got, n, err := DecodePacketType(b[1:])
		if err != nil || got != v || n != wantLen {
			t.Fatalf("DecodePacketType(% x) = %#x, %d, %v, want %#x, %d", b[1:], got, n, err, v, wantLen)
		}
	}
}

func TestAppendPacketTypeOutOfRange(t *testing.T) {
	for _, v := range []PacketType{MaxPacketType + 1, 0x7fffffff, -1, -0x80000000} {
		b, err := AppendPacketType([]byte{1}, v)
		if err == nil {
			t.Errorf("AppendPacketType(%#x) = % x, want an error", int32(v), b)
		}
		if !bytes.Equal(b, []byte{1}) {
			t.Errorf("AppendPacketType(%#x) changed b to % x", int32(v), b)
		}
	}
}

func TestDecodePacketTypeMalformed(t *testing.T) {
	for _, h := range []string{
		"",         // empty
		"80",       // continuation byte first
		"bf41",     // continuation byte first
		"f8808080", // no 5-byte form
		"ff",       //
		"c2",       // truncated
		"e0a0",     // truncated
		"f09080",   // truncated
		"c241",     // bad continuation
		"e0a041",   // bad continuation
		"f09080c0", // bad continuation
		"c080",     // overlong 0
		"c1bf",     // overlong 0x7f
		"e09fbf",   // overlong 0x7ff
		"f08fbfbf", // overlong 0xffff
	} {
		b, _ := hex.DecodeString(h)
		if v, n, err := DecodePacketType(b); err == nil || n != 0 {
			t.Errorf("DecodePacketType(%s) = %#x, %d, %v, want an error and size 0", h, v, n, err)
		}
	}
}

// NewPacketFromBytes rejects a packet whose specifier does not decode,
// including one cut short by the end of the data before the CRC.
func TestNewPacketFromBytesMalformedType(t *testing.T) {
	for _, h := range []string{
		"80", "c080", "f8", "e0a041",
		"c2",     // truncated: the CRC bytes are not continuation bytes
		"f09080", // even when the first CRC byte looks like one
	} {
		spec, _ := hex.DecodeString(h)
		buf := append(make([]byte, LSFLen), spec...)
		buf = append(buf, 0x80, 0x80) // CRC
		if p, err := NewPacketFromBytes(buf); err == nil {
			t.Errorf("%s: got type %#x payload % x, want an error", h, p.Type, p.Payload)
		}
	}
}

func TestPacketTypeOutsideUnicode(t *testing.T) {
	for _, v := range []PacketType{0xD800, 0xDFFF, 0x110000, MaxPacketType} {
		p, err := NewPacket("@ALL", "W1AW", v, []byte("data"))
		if err != nil {
			t.Fatalf("NewPacket(%#x): %v", v, err)
		}
		q, err := NewPacketFromBytes(p.ToBytes())
		if err != nil {
			t.Fatalf("NewPacketFromBytes: %v", err)
		}
		if q.Type != v || string(q.Payload) != "data" || !q.CheckCRC() {
			t.Errorf("%#x: read back type %#x payload %q CRC ok %v", v, q.Type, q.Payload, q.CheckCRC())
		}
	}
}

func TestPacketTypeOutOfRangeErrors(t *testing.T) {
	if _, err := NewPacket("@ALL", "W1AW", MaxPacketType+1, nil); err == nil {
		t.Error("NewPacket accepted type 2^21")
	}
	p, err := NewPacket("@ALL", "W1AW", PacketTypeRAW, nil)
	if err != nil {
		t.Fatal(err)
	}
	p.Type = MaxPacketType + 1
	if _, err := p.Encode(); err == nil {
		t.Error("Encode accepted type 2^21")
	}
	defer func() {
		if recover() == nil {
			t.Error("PayloadBytes did not panic on type 2^21")
		}
	}()
	p.PayloadBytes()
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// symbolsToBytes turns error-free symbols back into the bits they carry.
func symbolsToBytes(t *testing.T, syms []Symbol) []byte {
	t.Helper()
	out := make([]byte, len(syms)/4)
	for i, s := range syms {
		d := -1
		for j, m := range SymbolMap {
			if s == m {
				d = j
			}
		}
		if d < 0 {
			t.Fatalf("symbol %d is %v, not a constellation point", i, s)
		}
		out[i/4] |= byte(d) << (6 - 2*(i%4))
	}
	return out
}

// Conformance vector packet/encode/specifier-4byte: a packet whose data type
// specifier is 2^21-1, written in four bytes and covered by the CRC.
func TestPacketEncodeSpecifier4Byte(t *testing.T) {
	data := mustHex(t, "f7bfbfbf4142434445464748494a")
	wantFrame := mustHex(t, "75ff0f445219f2a7ad1baa2ce4b688d69d1d469854db9f05f6ebe4bba7cb92ecc852b80971037293a756de71eca8314a")

	typ, n, err := DecodePacketType(data)
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewPacket("@ALL", "W1AW", typ, data[n:])
	if err != nil {
		t.Fatal(err)
	}
	if p.CRC != 0x356e {
		t.Errorf("CRC %#04x, want 0x356e", p.CRC)
	}
	syms, err := p.Encode()
	if err != nil {
		t.Fatal(err)
	}
	// Preamble and LSF frame, then the packet's one frame, then EoT.
	if len(syms) != 4*SymbolsPerFrame {
		t.Fatalf("%d symbols, want %d", len(syms), 4*SymbolsPerFrame)
	}
	got := symbolsToBytes(t, syms[2*SymbolsPerFrame:3*SymbolsPerFrame])
	if !bytes.Equal(got, wantFrame) {
		t.Errorf("frame\n got %x\nwant %x", got, wantFrame)
	}
}

// Conformance vector packet/decode/specifier-4byte.
func TestPacketDecodeSpecifier4Byte(t *testing.T) {
	frame := mustHex(t, "75ff0f445219f2a7ad1baa2ce4b688d69d1d469854db9f05f6ebe4bba7cb92ecc852b80971037293a756de71eca8314a")
	wantData := mustHex(t, "f7bfbfbf4142434445464748494a")

	lsf, err := NewLSF("@ALL", "W1AW", LSFTypePacket, LSFDataTypeReserved, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got [][]byte
	d := NewDecoder(
		func(LSF, float64) error { return nil },
		nil, nil, nil,
		func(_ LSF, payload []byte, _ float64) error {
			got = append(got, bytes.Clone(payload))
			return nil
		},
	)
	d.DecodeFrame(LSFSync, encodeSoftBits(t, lsf.ToBytes(), LSFPuncturePattern, LSFFinalBit))
	soft := make([]SoftBit, 0, BitsPerPayload)
	for _, b := range frame[2:] {
		for j := 7; j >= 0; j-- {
			if b>>j&1 == 1 {
				soft = append(soft, SoftTrue)
			} else {
				soft = append(soft, SoftFalse)
			}
		}
	}
	d.DecodeFrame(PacketSync, soft)
	if len(got) != 1 {
		t.Fatalf("decoded %d packets, want 1", len(got))
	}
	p, err := NewPacketFromBytes(append(lsf.ToBytes(), got[0]...))
	if err != nil {
		t.Fatal(err)
	}
	if !p.CheckCRC() {
		t.Error("CRC check failed")
	}
	if p.Type != MaxPacketType {
		t.Errorf("type %#x, want %#x", p.Type, MaxPacketType)
	}
	if data := got[0][:len(got[0])-CRCLen]; !bytes.Equal(data, wantData) {
		t.Errorf("data %x, want %x", data, wantData)
	}
}

// Spec 3.3.1, Packet LSF TYPE: Packet/Stream 0, Data Type reserved,
// Encryption Type none, Encryption Subtype the META type (none here),
// Signed Stream reserved, then the CAN. Reserved bits are zero (3.1.2).
func TestNewPacketLSFType(t *testing.T) {
	p, err := NewPacket("@ALL", "W1AW", PacketTypeSMS, []byte("hi\x00"))
	if err != nil {
		t.Fatal(err)
	}
	if p.LSF.Type != [2]byte{0, 0} {
		t.Errorf("NewPacket LSF TYPE % x, want 00 00", p.LSF.Type)
	}
	if !p.LSF.CheckCRC() {
		t.Error("NewPacket LSF CRC is wrong")
	}
	pr := NewProbe().Packet(EncodedCallsign{})
	if pr.LSF.Type != [2]byte{0, 0} {
		t.Errorf("Probe LSF TYPE % x, want 00 00", pr.LSF.Type)
	}
	// NewLSF zeroes the Data Type of a packet LSF whatever it is given.
	for dt := LSFDataTypeReserved; dt <= LSFDataTypeVoiceData; dt++ {
		l, err := NewLSF("@ALL", "W1AW", LSFTypePacket, dt, 0)
		if err != nil {
			t.Fatal(err)
		}
		if l.DataType() != LSFDataTypeReserved || l.Type != [2]byte{0, 0} {
			t.Errorf("NewLSF(packet, data type %d) TYPE % x, want 00 00", dt, l.Type)
		}
	}
}
