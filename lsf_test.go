package m17

import (
	"encoding/binary"
	"reflect"
	"testing"

	"github.com/icza/gog"
)

func TestNewLSFFromBytes(t *testing.T) {
	type args struct {
		buf []byte
	}
	tests := []struct {
		name string
		args args
		want *LSF
	}{
		{"empty",
			args{[]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}},
			&LSF{
				[6]byte{0, 0, 0, 0, 0, 0},
				[6]byte{0, 0, 0, 0, 0, 0},
				[2]byte{0, 0},
				[14]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},
				[2]byte{0, 0},
			},
		},
		{"happy",
			args{[]byte{0, 0, 1, 138, 146, 174, 0, 0, 75, 19, 209, 6, 0x0f, 0x7f, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}},
			&LSF{
				Dst:  *gog.Must(EncodeCallsign("N1ADJ")),
				Src:  *gog.Must(EncodeCallsign("N0CALL")),
				Type: [2]byte{0x0f, 0x7f},
				Meta: [14]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
				CRC:  [2]byte{0xff, 0xff},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NewLSFFromBytes(tt.args.buf); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("NewLSFFromBytes() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNewLSFCRCFromBytes(t *testing.T) {
	type args struct {
		buf []byte
	}
	tests := []struct {
		name string
		args args
	}{
		{"Packet #PARROT",
			args{[]byte{0x0, 0x0, 0x7c, 0x6d, 0xf4, 0xb8, 0x0, 0x0, 0x1, 0x8a, 0x92, 0xae, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x5b, 0x47}},
		},
		{"Stream PARROT",
			args{[]byte{0x0, 0x0, 0x7c, 0x6d, 0xf4, 0xb8, 0x0, 0x0, 0x1, 0x8a, 0x92, 0xae, 0x0, 0x5, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x6c, 0xba}},
		},
		{"Stream #ALL",
			args{[]byte{0x0, 0x0, 0x0, 0x0, 0x4c, 0xe1, 0x0, 0x0, 0x1, 0x8a, 0x92, 0xae, 0x0, 0x5, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0xb5, 0xbc}},
		},
		{"Packet #ALL 2",
			args{[]byte{0x0, 0x0, 0x0, 0x0, 0x4c, 0xe1, 0x0, 0x0, 0x1, 0x8a, 0x92, 0xae, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x82, 0x41}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NewLSFFromBytes(tt.args.buf); !got.CheckCRC() {
				a := got.ToBytes()
				crc := CRC(a[:LSFLen-CRCLen])
				crcb, _ := binary.Append(nil, binary.BigEndian, crc)
				t.Errorf("NewLSFFromBytes().CRC = %v, want %v", got.CRC, crcb)
			}
		})
	}
}

func TestLSF_ToBytes(t *testing.T) {
	type fields struct {
		Dst  [6]byte
		Src  [6]byte
		Type [2]byte
		Meta [14]byte
		CRC  [2]byte
	}
	tests := []struct {
		name   string
		fields fields
		want   []byte
	}{
		{"empty",
			fields{},
			[]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},
		},
		{"happy",
			fields{
				Dst:  *gog.Must(EncodeCallsign("N1ADJ")),
				Src:  *gog.Must(EncodeCallsign("N0CALL")),
				Type: [2]byte{0x0f, 0x7f},
				Meta: [14]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
				CRC:  [2]byte{0xff, 0xff},
			},
			[]byte{0, 0, 1, 138, 146, 174, 0, 0, 75, 19, 209, 6, 0x0f, 0x7f, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := &LSF{
				Dst:  tt.fields.Dst,
				Src:  tt.fields.Src,
				Type: tt.fields.Type,
				Meta: tt.fields.Meta,
				CRC:  tt.fields.CRC,
			}
			if got := l.ToBytes(); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("LSF.ToBytes() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestLSF_CalcCRC(t *testing.T) {
	type fields struct {
		Dst  [6]byte
		Src  [6]byte
		Type [2]byte
		Meta [14]byte
		CRC  [2]byte
	}
	tests := []struct {
		name   string
		fields fields
		want   uint16
	}{
		{"empty",
			fields{},
			0x95e0,
		},
		{"happy",
			fields{
				Dst:  *gog.Must(EncodeCallsign("N1ADJ")),
				Src:  *gog.Must(EncodeCallsign("N0CALL")),
				Type: [2]byte{0x0f, 0x7f},
				Meta: [14]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
				CRC:  [2]byte{0xff, 0xff},
			},
			0xcb4d,
		},
		{"happy2",
			fields{
				Dst:  *gog.Must(EncodeCallsign("N1ADJ")),
				Src:  *gog.Must(EncodeCallsign("N0CALL")),
				Type: [2]byte{0x0f, 0x7f},
				Meta: [14]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
				CRC:  [2]byte{0xcb, 0x4d},
			},
			CRC([]byte{0, 0, 1, 138, 146, 174, 0, 0, 75, 19, 209, 6, 0x0f, 0x7f, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}),
		},
		{"bad1",
			fields{
				Dst:  [6]uint8{0x0, 0x0, 0x1, 0x8a, 0x92, 0xae},
				Src:  [6]uint8{0x0, 0x0, 0x4b, 0x13, 0xd1, 0x6},
				Type: [2]uint8{0x0, 0x0},
				Meta: [14]uint8{0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0},
				CRC:  [2]uint8{0x59, 0x4c},
			},
			0x594c,
		},
		{"n7tae LSF",
			fields{
				// Dst:  []byte{0x47, 0x86, 0x8c, 0xc4, 0xcc, 0x5e},
				// Src:  []byte{0x00, 0x00, 0x01, 0x8a, 0x92, 0xae},
				// Type: []byte{0x00, 0x00},
				// Meta: []byte{0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00},
				// CRC:  []byte{0x00, 0x00},

				Dst:  [6]uint8{0xb, 0xf0, 0x90, 0x0, 0xba, 0xed},
				Src:  [6]uint8{0x0, 0x0, 0x1, 0x8a, 0x92, 0xae},
				Type: [2]uint8{0x0, 0x0},
				Meta: [14]uint8{},
				CRC:  [2]uint8{},
			},
			0x2630},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := &LSF{
				Dst:  tt.fields.Dst,
				Src:  tt.fields.Src,
				Type: tt.fields.Type,
				Meta: tt.fields.Meta,
				CRC:  tt.fields.CRC,
			}
			if got := l.CalcCRC(); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("LSF.CalcCRC() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNewPacketFromBytes(t *testing.T) {
	type args struct {
		buf []byte
	}
	tests := []struct {
		name string
		args args
		want Packet
	}{
		{"empty",
			args{[]byte{
				0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
				0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
				0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
				0,
				0, 0,
			}},
			Packet{
				LSF:     NewLSFFromBytes([]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}),
				Type:    PacketType(0),
				Payload: []byte{},
				CRC:     0,
			},
		},
		{"happy",
			args{[]byte{
				0x0, 0x0, 0x1, 0x8a, 0x92, 0xae,
				0x0, 0x0, 0x4b, 0x13, 0xd1, 0x6,
				0x0, 0x0,
				0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0,
				0x59, 0x4c,
				0x5,
				0x48, 0x65, 0x6c, 0x6c, 0x6f, 0x20, 0x66, 0x72, 0x6f, 0x6d, 0x20, 0x6d,
				0x65, 0x21,
			}},
			Packet{
				LSF: &LSF{
					Dst:  [6]uint8{0x0, 0x0, 0x1, 0x8a, 0x92, 0xae},
					Src:  [6]uint8{0x0, 0x0, 0x4b, 0x13, 0xd1, 0x6},
					Type: [2]uint8{0x0, 0x0},
					Meta: [14]uint8{0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0},
					CRC:  [2]uint8{0x59, 0x4c}},
				Type:    5,
				Payload: []uint8{0x48, 0x65, 0x6c, 0x6c, 0x6f, 0x20, 0x66, 0x72, 0x6f, 0x6d, 0x20, 0x6d},
				CRC:     0x6521,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NewPacketFromBytes(tt.args.buf)
			if err != nil {
				t.Fatalf("NewPacketFromBytes() error = %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("NewPacketFromBytes() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNewPacketFromBytesShort(t *testing.T) {
	// Anything shorter than LSF + type + CRC must be rejected, not panic
	for n := 0; n < LSFLen+1+CRCLen; n++ {
		if _, err := NewPacketFromBytes(make([]byte, n)); err == nil {
			t.Errorf("NewPacketFromBytes(%d bytes) returned no error", n)
		}
	}
	// A two-byte UTF-8 packet type needs one more byte
	buf := make([]byte, LSFLen+3)
	copy(buf[LSFLen:], []byte{0xc2, 0x80, 0})
	if _, err := NewPacketFromBytes(buf); err == nil {
		t.Errorf("NewPacketFromBytes() accepted a packet with a truncated CRC")
	}
}

func TestEmptySMSString(t *testing.T) {
	// The server logs every packet it receives, so String() must not panic
	// on an SMS with no payload
	buf := make([]byte, LSFLen+1+CRCLen)
	buf[LSFLen] = byte(PacketTypeSMS)
	p, err := NewPacketFromBytes(buf)
	if err != nil {
		t.Fatal(err)
	}
	_ = p.String()
}

func TestSMSText(t *testing.T) {
	tests := []struct {
		payload []byte
		want    string
	}{
		{[]byte("Hello\x00"), "Hello"},
		{[]byte("Hello"), "Hello"},
		{[]byte("\x00"), ""},
		{[]byte{}, ""},
		// Received with a byte-swapped CRC between the NUL and the real CRC
		{[]byte("We have working text messaging!\x00\x25\x6d"), "We have working text messaging!"},
		{[]byte("Yes it works\x00\xe0\x9a"), "Yes it works"},
	}
	for _, tt := range tests {
		if got := (Packet{Payload: tt.payload}).SMSText(); got != tt.want {
			t.Errorf("SMSText(%q) = %q, want %q", tt.payload, got, tt.want)
		}
	}
}

// TestLSFCAN reads the CAN where spec 2.0's Stream and Packet LSF TYPE Layout
// tables put it.
func TestLSFCAN(t *testing.T) {
	tests := []struct {
		name string
		typ  [2]byte
		want byte
	}{
		{"OpenRTX packet, CAN 0", [2]byte{0x00, 0x02}, 0},
		{"packet, CAN 3", [2]byte{0x01, 0x80}, 3},
		{"stream voice, CAN 1", [2]byte{0x00, 0x85}, 1},
		{"stream voice, CAN 3", [2]byte{0x01, 0x85}, 3},
		{"stream voice, CAN 8", [2]byte{0x04, 0x05}, 8},
		{"CAN 15", [2]byte{0x07, 0x80}, 15},
		{"CAN 0, other bits set", [2]byte{0xf8, 0x7f}, 0},
		{"CAN 15, other bits set", [2]byte{0xff, 0xff}, 15},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := LSF{Type: tt.typ}
			if got := l.CAN(); got != tt.want {
				t.Errorf("CAN() of TYPE %#02x = %d, want %d", tt.typ, got, tt.want)
			}
		})
	}
}

// TestLSFCANCaptured decodes an LSF an MD-UV390 on OpenRTX sent on CAN 3.
func TestLSFCANCaptured(t *testing.T) {
	l := LSF{
		Dst:  *gog.Must(EncodeCallsign("@ALL")),
		Src:  *gog.Must(EncodeCallsign("K0RET-2")),
		Type: [2]byte{0x01, 0x85},
		Meta: [14]byte{0x11, 'O', 'p', 'e', 'n', 'R', 'T', 'X', ' ', ' ', ' ', ' ', ' ', ' '},
		CRC:  [2]byte{0x37, 0x1e},
	}
	if !l.CheckCRC() {
		t.Fatalf("captured LSF fails its CRC: %v", l.ToBytes())
	}
	if got := l.CAN(); got != 3 {
		t.Errorf("CAN() = %d, want 3", got)
	}
}

// TestNewLSFCAN checks that every CAN is written where CAN() reads it, which
// as a big-endian TYPE word is bits 7–10.
func TestNewLSFCAN(t *testing.T) {
	modes := []struct {
		name string
		t    LSFType
		dt   LSFDataType
		base uint16 // TYPE with CAN 0
	}{
		{"packet", LSFTypePacket, LSFDataTypeData, 0x0000},
		{"stream voice", LSFTypeStream, LSFDataTypeVoice, 0x0005},
	}
	for _, m := range modes {
		for can := byte(0); can < 16; can++ {
			l, err := NewLSF("@ALL", "N0CALL", m.t, m.dt, can)
			if err != nil {
				t.Fatal(err)
			}
			var want [2]byte
			binary.BigEndian.PutUint16(want[:], m.base|uint16(can)<<7)
			if l.Type != want || l.CAN() != can || !l.CheckCRC() {
				t.Errorf("%s CAN %d: TYPE %#02x, CAN() %d, CRC ok %v; want TYPE %#02x",
					m.name, can, l.Type, l.CAN(), l.CheckCRC(), want)
			}
		}
	}
}

// TestSetCAN checks that SetCAN changes only the CAN bits and keeps the CRC valid.
func TestSetCAN(t *testing.T) {
	tests := []struct {
		name string
		from [2]byte
		can  byte
		want [2]byte
	}{
		{"packet, CAN 3", [2]byte{0x00, 0x00}, 3, [2]byte{0x01, 0x80}},
		{"stream voice, CAN 3", [2]byte{0x00, 0x05}, 3, [2]byte{0x01, 0x85}},
		{"other bits set, CAN 5", [2]byte{0xf8, 0x7f}, 5, [2]byte{0xfa, 0xff}},
		{"other bits set, CAN 0", [2]byte{0xff, 0xff}, 0, [2]byte{0xf8, 0x7f}},
		{"only four bits", [2]byte{0x00, 0x00}, 0x13, [2]byte{0x01, 0x80}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := LSF{Type: tt.from}
			l.SetCAN(tt.can)
			if l.Type != tt.want || !l.CheckCRC() {
				t.Errorf("SetCAN(%d) on TYPE %#02x = %#02x, CRC ok %v; want %#02x",
					tt.can, tt.from, l.Type, l.CheckCRC(), tt.want)
			}
		})
	}
}
