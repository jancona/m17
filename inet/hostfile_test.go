package inet

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestNewHostfile(t *testing.T) {
	type args struct {
		fileName string
		hostName string
	}
	tests := []struct {
		name    string
		args    args
		want    Host
		wantErr bool
	}{
		{"Bad file", args{"../cmd/m17-gateway/packaging/M17Hosts.txtX", ""}, Host{}, true},
		{"M17-M17", args{"../cmd/m17-gateway/packaging/M17Hosts.txt", "M17-M17"}, Host{"M17-M17", "107.191.121.105", 17000}, false},
		{"M17-IP6", args{"../cmd/m17-gateway/packaging/M17Hosts.txt", "M17-IP6"}, Host{"M17-IP6", "[2401:c080:2000:2c78:5400:4ff:fe51:7afe]", 17000}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hf, err := NewHostfile(tt.args.fileName)
			if (err != nil) != tt.wantErr {
				t.Errorf("NewHostfile() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if hf != nil {
				got := hf.Hosts[tt.args.hostName]
				if !reflect.DeepEqual(got, tt.want) {
					t.Errorf("NewHostfile() = %v, want %v", got, tt.want)
				}
			}
		})
	}
}

// TestHostfileLines: spacing doesn't matter, and lines it can't use are
// skipped and reported, not fatal.
func TestHostfileLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hosts")
	text := strings.Join([]string{
		"# my own",
		"M17-ONE 192.0.2.1 17000 ",
		"M17-TWO   192.0.2.2\t17001",
		"",
		"M17-SIX\t2001:db8::1\t17000\r",
		"  # indented comment",
		"M17-EXT host.example.com 17000 # mine",
		"M17-NOP 192.0.2.3",
		"M17-BAD 192.0.2.4 1700O",
		"M17-BIG 192.0.2.5 70000",
		"M17-NIL",
	}, "\n")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	hf, err := NewHostfile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]Host{
		"M17-ONE": {"M17-ONE", "192.0.2.1", 17000},
		"M17-TWO": {"M17-TWO", "192.0.2.2", 17001},
		"M17-SIX": {"M17-SIX", "[2001:db8::1]", 17000},
		"M17-EXT": {"M17-EXT", "host.example.com", 17000},
	}
	if !reflect.DeepEqual(hf.Hosts, want) {
		t.Errorf("hosts: %v, want %v", hf.Hosts, want)
	}
	if len(hf.Problems) != 4 || !strings.Contains(hf.Problems[0], "line 8 is ignored") || !strings.Contains(hf.Problems[1], `bad port "1700O"`) {
		t.Errorf("problems: %q", hf.Problems)
	}
}
