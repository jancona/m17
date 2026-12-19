package inet

import (
	"bufio"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
)

// Hostfile is a list of reflectors, read by NewHostfile.
type Hostfile struct {
	Hosts map[string]Host
	// Problems are the lines that were skipped, and why
	Problems []string
}

// NewHostfile reads the host file called name: a reflector a line, as
// NAME ADDRESS PORT, separated by spaces or tabs. Anything after those is
// ignored, and so are blank lines and those starting with #. The address is
// an IPv4 or IPv6 address or a hostname.
//
// A line it can't use is logged, noted in Problems and skipped, so that one
// bad line doesn't cost the rest of the list.
func NewHostfile(name string) (*Hostfile, error) {
	log.Printf("[DEBUG] Loading hostfile: %s", name)
	f, err := os.Open(name)
	if err != nil {
		return nil, fmt.Errorf("unable to open hostfile %s: %v", name, err)
	}
	defer f.Close()
	ret := &Hostfile{
		Hosts: make(map[string]Host),
	}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		fields := strings.Fields(sc.Text())
		if len(fields) == 0 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		h, err := parseHost(fields)
		if err != nil {
			problem := fmt.Sprintf("%s line %d is ignored: %v", name, n, err)
			log.Printf("[ERROR] %s", problem)
			ret.Problems = append(ret.Problems, problem)
			continue
		}
		ret.Hosts[h.Name] = h
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("unable to read hostfile %s: %v", name, err)
	}
	return ret, nil
}

func parseHost(fields []string) (Host, error) {
	if len(fields) < 3 {
		return Host{}, errors.New("it needs a name, an address and a port")
	}
	server := fields[1]
	if ip := net.ParseIP(server); ip != nil && ip.To4() == nil {
		// it's IPv6, so wrap it in brackets
		server = "[" + server + "]"
	}
	port, err := strconv.ParseUint(fields[2], 10, 16)
	if err != nil || port == 0 {
		return Host{}, fmt.Errorf("bad port %q", fields[2])
	}
	return Host{Name: fields[0], Server: server, Port: uint(port)}, nil
}

type Host struct {
	Name   string
	Server string
	Port   uint
}
