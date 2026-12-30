package mqttstatus

import (
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// TestDeliver: a message reaches the handler with its own copy of the
// payload; a retained one, or one over maxMessageLen, doesn't.
func TestDeliver(t *testing.T) {
	got := make(chan []byte, 4)
	s := subscription{topic: "m17-gateway/command", handler: func(b []byte) { got <- b }}
	payload := []byte("Reflector M17-M17 C")
	deliver(s, false, payload)
	payload[0] = 'X' // the client may reuse its buffer
	select {
	case b := <-got:
		if string(b) != "Reflector M17-M17 C" {
			t.Errorf("handler got %q", b)
		}
	case <-time.After(time.Second):
		t.Fatal("message not delivered")
	}
	deliver(s, true, []byte("Reflector M17-M17 C"))
	deliver(s, false, make([]byte, maxMessageLen+1))
	deliver(s, false, make([]byte, maxMessageLen)) // the limit itself is fine
	select {
	case b := <-got:
		if len(b) != maxMessageLen {
			t.Errorf("handler got %d bytes; a retained or oversize message got through", len(b))
		}
	case <-time.After(time.Second):
		t.Fatal("a message of exactly maxMessageLen wasn't delivered")
	}
	select {
	case b := <-got:
		t.Errorf("unexpected message of %d bytes", len(b))
	case <-time.After(100 * time.Millisecond):
	}
}

// testBroker returns a broker from M17_TEST_MQTT (host:port), or skips:
// the package has no broker of its own to test against.
func testBroker(t *testing.T) Config {
	t.Helper()
	addr := os.Getenv("M17_TEST_MQTT")
	if addr == "" {
		t.Skip("set M17_TEST_MQTT=host:port to test against a broker")
	}
	host, port, _ := strings.Cut(addr, ":")
	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatalf("M17_TEST_MQTT %q: %v", addr, err)
	}
	c := testConfig()
	c.Host, c.Port, c.Name = host, n, "m17-test-"+strconv.FormatInt(time.Now().UnixNano()%1e6, 10)
	return c
}

// sender is another client on the test broker.
func sender(t *testing.T, cfg Config, id string) mqtt.Client {
	t.Helper()
	c := mqtt.NewClient(mqtt.NewClientOptions().AddBroker("tcp://" + cfg.Host + ":" + strconv.Itoa(cfg.Port)).SetClientID(id))
	if tk := c.Connect(); !tk.WaitTimeout(5*time.Second) || tk.Error() != nil {
		t.Fatalf("connecting %s: %v", id, tk.Error())
	}
	t.Cleanup(func() { c.Disconnect(100) })
	return c
}

func send(t *testing.T, c mqtt.Client, topic, payload string, retain bool) {
	t.Helper()
	if tk := c.Publish(topic, 1, retain, payload); !tk.WaitTimeout(5*time.Second) || tk.Error() != nil {
		t.Fatalf("publishing: %v", tk.Error())
	}
}

func expect(t *testing.T, got chan string, want string) {
	t.Helper()
	select {
	case s := <-got:
		if s != want {
			t.Errorf("got %q, want %q", s, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("no %q", want)
	}
}

// TestSubscribeBroker, against a real broker: a subscription made before
// Start receives messages; a retained one left on the broker is ignored;
// after the broker drops the connection the subscription is made again.
func TestSubscribeBroker(t *testing.T) {
	cfg := testBroker(t)
	topic := cfg.Name + "/command"
	s := sender(t, cfg, cfg.Name+"-sender")
	send(t, s, topic, "left retained", true)
	t.Cleanup(func() { send(t, s, topic, "", true) }) // clears it

	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan string, 8)
	p.Subscribe("command", func(b []byte) { got <- string(b) })
	p.Start()
	t.Cleanup(p.Close)
	deadline := time.Now().Add(5 * time.Second)
	for !p.client.IsConnected() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond) // the subscription is made after connecting
	send(t, s, topic, "status", false)
	expect(t, got, "status")

	// Another client with the gateway's client ID makes the broker drop
	// the gateway's connection; it reconnects and must subscribe again
	kick := sender(t, cfg, clientID(cfg.Name, hostname()))
	kick.Disconnect(100)
	time.Sleep(200 * time.Millisecond)
	deadline = time.Now().Add(30 * time.Second)
	for !p.client.IsConnected() && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(500 * time.Millisecond)
	p.mu.Lock()
	connects := p.connects
	p.mu.Unlock()
	if connects < 2 {
		t.Fatalf("%d connections; the broker didn't drop the first", connects)
	}
	send(t, s, topic, "host", false)
	expect(t, got, "host")
	select {
	case m := <-got:
		t.Errorf("unexpected message %q (the retained one?)", m)
	case <-time.After(200 * time.Millisecond):
	}
}

func hostname() string {
	h, _ := os.Hostname()
	return h
}
