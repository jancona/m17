package modem

import (
	"testing"
	"testing/synctest"
	"time"
)

// resetLine is the reset line of a fake chip.
type resetLine struct{ regs *resettableRegs }

func (l resetLine) SetValue(v int) error {
	if v == 1 {
		l.regs.reset()
	}
	return nil
}
func (l resetLine) Close() error { return nil }

// The whole recovery with the real startup code, which is Linux only: every
// register ends up as after startup, but for the gain, which is the one the
// AGC had set, and TX, which stays on if it was.
func TestSX1255RecoveryRestoresRegisters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := startWatched(t, func(w *watched) error {
			m := w.m
			m.resetPin = resetLine{w.regs}
			m.rxFreq, m.txFreq = 433475000, 438475000
			m.lnaGain, m.pgaGain, m.dacGain, m.mixerGain = 48, 24, -3, -12
			return m.bringUp()
		})
		defer w.finish()
		m := w.m
		// The first recovery stands for startup
		w.regs.reset()
		time.Sleep(20 * time.Second)
		if got := w.regs.get(regRXFreqMSBSX1255); got != 0xD8 {
			t.Fatalf("RX frequency register 0x%02X, want 0xD8", got)
		}
		if err := m.setAGCGain(agcGain{12, 24}); err != nil {
			t.Fatal(err)
		}
		for _, tx := range []bool{false, true} {
			if err := m.setTX(tx); err != nil {
				t.Fatal(err)
			}
			w.regs.mu.Lock()
			want := w.regs.regs
			w.regs.mu.Unlock()

			w.regs.reset()
			before := w.tries.Load()
			time.Sleep(20 * time.Second) // more than the pause between attempts
			if n := w.tries.Load() - before; n != 1 {
				t.Errorf("TX %v: configured %d times, want once", tx, n)
			}
			w.regs.mu.Lock()
			got := w.regs.regs
			w.regs.mu.Unlock()
			if got != want {
				t.Errorf("TX %v: registers\n% X, want\n% X", tx, got, want)
			}
		}
	})
}
