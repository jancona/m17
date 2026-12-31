package main

import (
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/jancona/m17/mqttstatus"
)

func TestParseReflector(t *testing.T) {
	for _, c := range []struct{ in, name, module string }{
		{"M17-M17 C", "M17-M17", "C"},
		{"M17-M17_C", "M17-M17", "C"},
		{"M17-AB C", "M17-AB", "C"},
		{"M17-AB_C", "M17-AB", "C"},
		{"M17-AB  C", "M17-AB", "C"},
		{"M17-M17 C  ", "M17-M17", "C"},
		{"M17-M17", "M17-M17", ""},
		{"", "", ""},
		{"   ", "", ""},
		{"M17-M17 CX", "M17-M17", "C"}, // as M17Gateway: the ninth character
	} {
		if n, m := parseReflector(c.in); n != c.name || m != c.module {
			t.Errorf("parseReflector(%q) = %q, %q; want %q, %q", c.in, n, m, c.name, c.module)
		}
	}
}

func TestHostReply(t *testing.T) {
	for _, c := range []struct {
		name   string
		module byte
		want   string
	}{{"M17-M17", 'C', `m17:"M17-M17_C"`}, {"M17-AB", 'C', `m17:"M17-AB__C"`}, {"M17-M17", 0, `m17:"M17-M17__"`}} {
		if got := hostReply(c.name, c.module); got != c.want {
			t.Errorf("hostReply(%q, %q) = %s, want %s", c.name, c.module, got, c.want)
		}
	}
}

// TestCommands runs each command against a gateway linked to M17-AAA C
// and checks the reply byte for byte, and the link that results.
func TestCommands(t *testing.T) {
	g, r := requestGateway(t)
	steps := []struct {
		cmd, reply string
		st         linkStatus
		link       string // after the command
	}{
		{"status", "m17:conn", statusLinked, "M17-AAA C"},
		{"host", `m17:"M17-AAA_C"`, statusLinked, "M17-AAA C"},
		{"Reflector M17-BBB_D\n", "", statusLinked, "M17-BBB D"},
		{"host\r\n", `m17:"M17-BBB_D"`, statusLinked, "M17-BBB D"},
		{"Reflector", "", statusUnlinked, ""},
		{"status", "m17:disc", statusUnlinked, ""},
		{"host", `m17:"NONE"`, statusUnlinked, ""},
		{"Reflector M17-AAA C", "", statusLinked, "M17-AAA C"},
		{"Reflector M17-AAA C", "", statusLinked, "M17-AAA C"}, // the current link: no change
		{"Reflector M17-ZZZ C", "", statusUnlinked, ""},        // not in the host files: drops the link
		{"Reflector M17-AAA C", "", statusLinked, "M17-AAA C"},
		{"Reflector M17-AAA", "", statusUnlinked, ""}, // no module: drops the link
		{"Reflector M17-AAA C", "", statusLinked, "M17-AAA C"},
		{"Reflector M17-AAA 1", "", statusUnlinked, ""}, // not A-Z: drops the link
		{"Reflector M17-AAA C", "", statusLinked, "M17-AAA C"},
		{"STATUS", "", statusLinked, "M17-AAA C"}, // unknown: no reply, no change
		{"unlink", "", statusLinked, "M17-AAA C"},
		{"", "", statusLinked, "M17-AAA C"},
	}
	for _, s := range steps {
		if got := g.command(s.cmd); got != s.reply {
			t.Errorf("%q: reply %q, want %q", s.cmd, got, s.reply)
		}
		waitLink(t, g, s.st, s.link)
	}
	for _, w := range []string{"unlinked remote M17-AAA C", "linking remote M17-BBB D", "unlinked remote M17-BBB D", "linking remote M17-AAA C"} {
		if !r.has(w) {
			t.Errorf("no %q report in %q", w, r.got())
		}
	}
}

// TestCommandReplies: a reply goes on <Name>/response, not retained; a
// command with no reply publishes nothing.
func TestCommandReplies(t *testing.T) {
	g, _ := requestGateway(t)
	p := testPublisher(t)
	h := g.commandHandler(p)
	h([]byte("status"))
	h([]byte("Reflector M17-AAA C"))
	h([]byte("nonsense"))
	h([]byte("host"))
	got := p.Drain()
	want := []mqttstatus.Message{
		{Topic: "m17-gateway/response", Payload: "m17:conn"},
		{Topic: "m17-gateway/response", Payload: `m17:"M17-AAA_C"`},
	}
	if !slices.Equal(got, want) {
		t.Errorf("published %+v, want %+v", got, want)
	}
}

func TestCommandsConfig(t *testing.T) {
	for _, tc := range []struct {
		mqtt    string
		want    bool
		wantErr bool
	}{
		{"[MQTT]\nEnable=1\n", false, false},
		{"[MQTT]\nEnable=1\nCommands=true\n", true, false},
		{"[MQTT]\nEnable=1\nCommands=false\n", false, false},
		{"[MQTT]\nEnable=1\nCommands=sometimes\n", false, true},
		{"[MQTT]\nCommands=true\n", false, false}, // MQTT off: not read
	} {
		t.Run(strings.ReplaceAll(tc.mqtt, "\n", " "), func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "gateway.ini")
			if err := os.WriteFile(p, []byte(configIni+tc.mqtt), 0o644); err != nil {
				t.Fatal(err)
			}
			c, err := loadConfig(p, "", "")
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "Commands") {
					t.Errorf("got %v, want an error naming Commands", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if c.mqttCommands != tc.want {
				t.Errorf("mqttCommands %v, want %v", c.mqttCommands, tc.want)
			}
		})
	}
}

// TestCommandsBroker, against a real broker (M17_TEST_MQTT=host:port):
// commands published by another client reach the gateway, in order, and
// the replies come back on <Name>/response.
func TestCommandsBroker(t *testing.T) {
	addr := os.Getenv("M17_TEST_MQTT")
	if addr == "" {
		t.Skip("set M17_TEST_MQTT=host:port to test against a broker")
	}
	host, port, _ := strings.Cut(addr, ":")
	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	name := "m17-cmdtest-" + strconv.FormatInt(time.Now().UnixNano()%1e6, 10)
	p, err := mqttstatus.New(mqttstatus.Config{Host: host, Port: n, Keepalive: time.Minute, Name: name, LogLevel: "NONE"})
	if err != nil {
		t.Fatal(err)
	}
	g, _ := requestGateway(t)
	p.Subscribe("command", g.commandHandler(p))
	p.Start()
	t.Cleanup(p.Close)

	replies := make(chan string, 8)
	c := mqtt.NewClient(mqtt.NewClientOptions().AddBroker("tcp://" + addr).SetClientID(name + "-ctl"))
	if tk := c.Connect(); !tk.WaitTimeout(5*time.Second) || tk.Error() != nil {
		t.Fatalf("connecting: %v", tk.Error())
	}
	t.Cleanup(func() { c.Disconnect(100) })
	if tk := c.Subscribe(name+"/response", 2, func(_ mqtt.Client, m mqtt.Message) { replies <- string(m.Payload()) }); !tk.WaitTimeout(5*time.Second) || tk.Error() != nil {
		t.Fatalf("subscribing: %v", tk.Error())
	}
	send := func(cmd string) {
		t.Helper()
		if tk := c.Publish(name+"/command", 2, false, cmd); !tk.WaitTimeout(5*time.Second) || tk.Error() != nil {
			t.Fatalf("publishing: %v", tk.Error())
		}
	}
	reply := func(want string) {
		t.Helper()
		select {
		case got := <-replies:
			if got != want {
				t.Errorf("reply %q, want %q", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no reply %q", want)
		}
	}
	// Wait until the gateway is listening
	deadline := time.Now().Add(10 * time.Second)
	for {
		send("status")
		select {
		case got := <-replies:
			if got != "m17:conn" {
				t.Fatalf("first reply %q", got)
			}
		case <-time.After(300 * time.Millisecond):
			if time.Now().After(deadline) {
				t.Fatal("the gateway never answered")
			}
			continue
		}
		break
	}
	// Sent together: the last one wins
	send("Reflector M17-BBB C")
	send("Reflector")
	send("Reflector M17-BBB D")
	waitLink(t, g, statusLinked, "M17-BBB D")
	send("host")
	reply(`m17:"M17-BBB_D"`)
	send("Reflector")
	waitLink(t, g, statusUnlinked, "")
	send("status")
	reply("m17:disc")
	send("host")
	reply(`m17:"NONE"`)
}

// TestCommandLogQuoted: a line break inside a command doesn't reach the
// log unquoted.
func TestCommandLogQuoted(t *testing.T) {
	g, _ := requestGateway(t)
	logs := &logBuffer{}
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	g.command("Reflector M17-AAA\n[ERROR] fake C")
	waitLink(t, g, statusUnlinked, "")
	if s := logs.String(); strings.Contains(s, "\n[ERROR] fake") {
		t.Errorf("a line break from the command reached the log:\n%s", s)
	}
}
