package main

import (
	"runtime"
	"testing"
)

func TestAllowBlockingCalls(t *testing.T) {
	defer runtime.SetDefaultGOMAXPROCS()
	for _, tt := range []struct {
		name        string
		env         string
		procs, want int
	}{
		{"one core", "", 1, minProcs},
		{"enough cores", "", minProcs + 4, minProcs + 4},
		{"set by the user", "1", 1, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("GOMAXPROCS", tt.env)
			runtime.GOMAXPROCS(tt.procs)
			allowBlockingCalls()
			if got := runtime.GOMAXPROCS(0); got != tt.want {
				t.Errorf("GOMAXPROCS = %d, want %d", got, tt.want)
			}
		})
	}
}
