package logfilter

import (
	"bytes"
	"testing"
)

func TestFilter(t *testing.T) {
	tests := []struct {
		min  string
		want string
	}{
		{"DEBUG", "D I W E "},
		{"INFO", "I W E "},
		{"WARN", "W E "},
		{"ERROR", "E "},
	}
	for _, tt := range tests {
		var b bytes.Buffer
		f := New(tt.min, &b)
		for _, line := range []string{"[DEBUG] D ", "[INFO] I ", "[WARN] W ", "[ERROR] E "} {
			f.Write([]byte(line))
		}
		got := ""
		for _, l := range bytes.Fields(b.Bytes()) {
			if l[0] != '[' {
				got += string(l) + " "
			}
		}
		if got != tt.want {
			t.Errorf("at %s: got %q, want %q", tt.min, got, tt.want)
		}
	}
}

func TestValid(t *testing.T) {
	for _, l := range []string{"ERROR", "WARN", "INFO", "DEBUG"} {
		if !Valid(l) {
			t.Errorf("%s not valid", l)
		}
	}
	if Valid("TRACE") || Valid("info") {
		t.Error("TRACE or info valid")
	}
}
