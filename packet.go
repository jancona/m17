package m17

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"strings"
)

type PacketType rune

const (
	PacketTypeRAW     PacketType = 0x00
	PacketTypeAX25    PacketType = 0x01
	PacketTypeAPRS    PacketType = 0x02
	PacketType6LoWPAN PacketType = 0x03
	PacketTypeIPv4    PacketType = 0x04
	PacketTypeSMS     PacketType = 0x05
	PacketTypeWinlink PacketType = 0x06
)

// MaxPacketType is the largest data type specifier, 2^21-1 (spec 3.3.2).
const MaxPacketType PacketType = 1<<21 - 1

// AppendPacketType appends the data type specifier t to b. Spec 3.3.2: the
// specifier is "a variable-length encoding using the same format as UTF-8",
// with values from 0 to 2^21-1. That is the UTF-8 bit layout, one to four
// bytes, applied to every value in the range: the surrogates
// 0xD800..0xDFFF and 0x110000..0x1FFFFF, which are not Unicode scalar
// values, are written like any other value. A value outside the range is an
// error.
func AppendPacketType(b []byte, t PacketType) ([]byte, error) {
	switch {
	case t < 0 || t > MaxPacketType:
		return b, fmt.Errorf("packet data type specifier %#x out of range 0..%#x", int32(t), int32(MaxPacketType))
	case t < 0x80:
		return append(b, byte(t)), nil
	case t < 0x800:
		return append(b, 0xC0|byte(t>>6), 0x80|byte(t)&0x3F), nil
	case t < 0x10000:
		return append(b, 0xE0|byte(t>>12), 0x80|byte(t>>6)&0x3F, 0x80|byte(t)&0x3F), nil
	default:
		return append(b, 0xF0|byte(t>>18), 0x80|byte(t>>12)&0x3F, 0x80|byte(t>>6)&0x3F, 0x80|byte(t)&0x3F), nil
	}
}

// DecodePacketType decodes the data type specifier at the start of b,
// returning it and its length in bytes. It accepts every encoding
// AppendPacketType writes. It returns an error, and a size of 0, for a
// specifier that is not one of them: an empty b, a first byte that cannot
// start one (0x80..0xBF, 0xF8..0xFF), a missing or wrong continuation byte
// (a truncated specifier), or an overlong encoding (a value written in more
// bytes than it needs, such as c0 80 for 0).
func DecodePacketType(b []byte) (PacketType, int, error) {
	if len(b) == 0 {
		return 0, 0, errors.New("empty packet data type specifier")
	}
	b0 := b[0]
	var n int
	var v PacketType
	var min PacketType
	switch {
	case b0 < 0x80:
		return PacketType(b0), 1, nil
	case b0 < 0xC0:
		return 0, 0, fmt.Errorf("packet data type specifier starts with continuation byte %#02x", b0)
	case b0 < 0xE0:
		n, v, min = 2, PacketType(b0&0x1F), 0x80
	case b0 < 0xF0:
		n, v, min = 3, PacketType(b0&0x0F), 0x800
	case b0 < 0xF8:
		n, v, min = 4, PacketType(b0&0x07), 0x10000
	default:
		return 0, 0, fmt.Errorf("packet data type specifier starts with invalid byte %#02x", b0)
	}
	if len(b) < n {
		return 0, 0, fmt.Errorf("packet data type specifier truncated: %d of %d bytes", len(b), n)
	}
	for _, c := range b[1:n] {
		if c&0xC0 != 0x80 {
			return 0, 0, fmt.Errorf("packet data type specifier: %#02x is not a continuation byte", c)
		}
		v = v<<6 | PacketType(c&0x3F)
	}
	if v < min {
		return 0, 0, fmt.Errorf("packet data type specifier %#x has an overlong %d byte encoding", int32(v), n)
	}
	return v, n, nil
}

// M17 packet
type Packet struct {
	LSF     *LSF
	Type    PacketType
	Payload []byte
	CRC     uint16
}

// NewPacketFromBytes parses an LSF followed by a packet type, payload and CRC.
// The input comes from RF or the network, so its length is checked before
// slicing: a short buffer would otherwise panic and take the process down.
// A data type specifier DecodePacketType rejects (malformed, truncated before
// the CRC, or overlong) is an error: no value stands in for it, since a
// stand-in would be re-encoded differently if the packet were passed on.
func NewPacketFromBytes(buf []byte) (Packet, error) {
	var p Packet
	if len(buf) < LSFLen+1+CRCLen {
		return p, fmt.Errorf("packet too short: %d bytes", len(buf))
	}
	t, size, err := DecodePacketType(buf[LSFLen : len(buf)-CRCLen])
	if err != nil {
		return p, err
	}
	p.LSF = NewLSFFromBytes(buf[:LSFLen])
	p.Type = t
	p.Payload = buf[LSFLen+size : len(buf)-CRCLen]
	_, err = binary.Decode(buf[len(buf)-2:], binary.BigEndian, &p.CRC)
	if err != nil {
		// should never happen
		log.Printf("[ERROR] Error decoding CRC: %v", err)
	}
	return p, nil
}

// SMSText returns the text of an SMS packet, which ends at the first NUL. Some
// senders put more bytes after it, such as a second CRC; those aren't text.
func (p Packet) SMSText() string {
	text, _, _ := strings.Cut(string(p.Payload), "\x00")
	return text
}

// NewPacket returns a packet of type t, with its LSF and CRC set. t must be
// in 0..MaxPacketType.
func NewPacket(dst, src string, t PacketType, data []byte) (*Packet, error) {
	if _, err := AppendPacketType(nil, t); err != nil {
		return nil, err
	}
	lsf, err := NewLSF(dst, src, LSFTypePacket, LSFDataTypeReserved, 0)
	if err != nil {
		return nil, fmt.Errorf("failed to create LSF for Packet: %w", err)
	}
	lsf.CalcCRC()
	p := Packet{
		LSF:  &lsf,
		Type: t,
	}
	p.Payload = append(p.Payload, data...)
	p.CalcCRC()
	return &p, nil
}

// Convert this Packet to a byte slice suitable for transmission
func (p *Packet) ToBytes() []byte {
	pb := p.PayloadBytes()
	b := make([]byte, LSFLen+len(pb))
	copy(b[:LSFLen], p.LSF.ToBytes())
	copy(b[LSFLen:], pb)
	return b
}

// PayloadBytes converts the payload (type, message and CRC) to a byte slice
// suitable for transmission. It panics if p.Type is outside 0..MaxPacketType:
// NewPacket and NewPacketFromBytes never make such a packet, and Encode
// checks first and returns an error.
func (p *Packet) PayloadBytes() []byte {
	b, err := AppendPacketType(nil, p.Type)
	if err != nil {
		panic(err)
	}
	b = append(b, p.Payload...)
	b, err = binary.Append(b, binary.BigEndian, p.CRC)
	if err != nil {
		// should never happen
		log.Printf("[ERROR] Error encoding CRC: %v", err)
	}
	return b
}

// Calculate CRC
func (p *Packet) CalcCRC() uint16 {
	pb := p.PayloadBytes()
	p.CRC = CRC(pb[:len(pb)-2])
	return p.CRC
}

// Check if the CRC is correct
func (p *Packet) CheckCRC() bool {
	a := p.PayloadBytes()
	return CRC(a) == 0
}

func (p *Packet) Encode() ([]Symbol, error) {
	if _, err := AppendPacketType(nil, p.Type); err != nil {
		return nil, err
	}
	outPacket := make([]Symbol, 0, 36*192*10) //full packet, symbols as floats - 36 "frames" max (incl. preamble, LSF, EoT), 192 symbols each, sps=10:
	b, err := ConvolutionalEncode(p.LSF.ToBytes(), LSFPuncturePattern, LSFFinalBit)
	if err != nil {
		return nil, fmt.Errorf("unable to encode LSF: %w", err)
	}
	encodedBits := NewPayloadBits(b)
	// encodedBits[0:len(b)] = b[:]
	//fill preamble
	outPacket = AppendPreamble(outPacket, LSFPreamble)

	//send LSF syncword
	outPacket = AppendSyncwordSymbols(outPacket, LSFSync)

	rfBits := InterleaveBits(encodedBits)
	rfBits = RandomizeBits(rfBits)
	// Append LSF to the oputput
	outPacket = AppendBits(outPacket, rfBits)

	chunkCnt := 0
	packetData := p.PayloadBytes()
	for bytesLeft := len(packetData); bytesLeft > 0; bytesLeft -= 25 {
		outPacket = AppendSyncwordSymbols(outPacket, PacketSync)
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
		b, err := ConvolutionalEncode(chunk, PacketPuncturePattern, PacketModeFinalBit)
		if err != nil {
			return nil, fmt.Errorf("unable to encode packet: %w", err)
		}
		encodedBits := NewPayloadBits(b)
		rfBits := InterleaveBits(encodedBits)
		rfBits = RandomizeBits(rfBits)
		// Append chunk to the output
		outPacket = AppendBits(outPacket, rfBits)
		chunkCnt++
	}
	outPacket = AppendEOT(outPacket)
	return outPacket, nil
}

func (p Packet) String() string {
	var pl string
	if p.Type == PacketTypeSMS {
		pl = p.SMSText()
	} else {
		pl = fmt.Sprintf("%#v", p.Payload)
	}

	return fmt.Sprintf(`{
	LSF: %s,
	Type: %#v,
	Payload: %s,
	CRC: %#v
}`, p.LSF, p.Type, pl, p.CRC)
}
