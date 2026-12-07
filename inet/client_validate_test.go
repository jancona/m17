package inet

import "testing"

// NewClient encodes any name and callsign the M17 alphabet allows;
// ValidateReflector rejects what NewClient rejected before it did.
func TestValidateReflector(t *testing.T) {
	for _, tt := range []struct {
		name, module string
		ok           bool
	}{
		{"M17-M17", "C", true},
		{"m17-m17", "c", true},
		{"URF987", "A", true},
		{"N1ADJ", "B", true},
		{"M17-M17", "", false}, // "M17-M17 ": the regexes want a module after the space
		{"LOCALHOST", "P", false},
		{"1.2.3.4", "P", false},
		{"REF.ORG", "P", false},
	} {
		if err := ValidateReflector(tt.name, tt.module); (err == nil) != tt.ok {
			t.Errorf("ValidateReflector(%q, %q) = %v, want ok %v", tt.name, tt.module, err, tt.ok)
		}
	}
	for _, name := range []string{"M17-M17", "1.2.3.4", "REF.ORG"} {
		if _, err := NewClient(name, "localhost", 17000, "", "ECHO", nil, nil, nil); err != nil {
			t.Errorf("NewClient(%q, module \"\", callsign ECHO): %v", name, err)
		}
	}
	if _, err := NewClient("LOCALHOST", "localhost", 17000, "P", "N0CALL", nil, nil, nil); err == nil {
		t.Error("NewClient took LOCALHOST P, 11 characters")
	}
}
