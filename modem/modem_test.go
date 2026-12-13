package modem

import (
	"math/rand"
	"testing"
)

// Every frame of a clean stream must be received. The end of a payload can
// pass for a sync: taken for one, it used to cost the frame after it, about
// one frame in a hundred.
func TestSymbolSearchFindsEveryFrame(t *testing.T) {
	const frames = 3000
	r := rand.New(rand.NewSource(1))
	stream := testStream(t, frames)
	for i := range stream {
		r.Read(stream[i].Payload[:])
	}
	baseband, err := StreamBaseband(stream)
	if err != nil {
		t.Fatal(err)
	}
	var rx rxResult
	if err := DecodeBaseband(baseband, BasebandSampleRate, rx.decoder().DecodeFrame); err != nil {
		t.Fatal(err)
	}
	next, missed := 0, 0
	for _, fn := range rx.fns {
		got := int(fn & 0x7fff)
		missed += got - next
		next = got + 1
	}
	missed += frames - next
	if missed != 0 {
		t.Errorf("missed %d of %d frames", missed, frames)
	}
}
