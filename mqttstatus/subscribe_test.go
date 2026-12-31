package mqttstatus

import (
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// TestDeliver: a message reaches the handler, before deliver returns, with
// its own copy of the payload; a retained one, or one over maxMessageLen,
// doesn't.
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
	default:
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
	default:
		t.Fatal("a message of exactly maxMessageLen wasn't delivered")
	}
	select {
	case b := <-got:
		t.Errorf("unexpected message of %d bytes", len(b))
	default:
	}
}

// TestDeliverInOrder: messages reach the handler in the order they're
// delivered, so the last command wins.
func TestDeliverInOrder(t *testing.T) {
	var got []string
	s := subscription{topic: "m17-gateway/command", handler: func(b []byte) { got = append(got, string(b)) }}
	var want []string
	for i := range 200 {
		m := "Reflector M17-M17 C"
		if i%2 == 1 {
			m = "Reflector"
		}
		m += " " + strconv.Itoa(i)
		want = append(want, m)
		deliver(s, false, []byte(m))
	}
	if !slices.Equal(got, want) {
		t.Errorf("handler got the messages out of order or not at all: first difference at %d", firstDiff(got, want))
	}
}

func firstDiff(a, b []string) int {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return i
		}
	}
	return min(len(a), len(b))
}

// TestRefused: a SUBACK of 0x80 for the topic is a refusal; a granted QoS
// isn't.
func TestRefused(t *testing.T) {
	topic := "m17-gateway/command"
	for _, c := range []struct {
		result map[string]byte
		want   bool
	}{{map[string]byte{topic: 0x80}, true}, {map[string]byte{topic: 2}, false}, {map[string]byte{topic: 0}, false}} {
		if got := refused(c.result, topic); got != c.want {
			t.Errorf("refused(%v) = %v, want %v", c.result, got, c.want)
		}
	}
}

// TestSubscribeErr: a timeout is logged as one, not as paho's "context
// canceled"; other errors are kept.
func TestSubscribeErr(t *testing.T) {
	if got, want := subscribeErr(mqtt.TimedOut).Error(), "no answer in 10s"; got != want {
		t.Errorf("timeout: %q, want %q", got, want)
	}
	other := errors.New("not authorized")
	if got := subscribeErr(other); got != other {
		t.Errorf("other error: %v, want it unchanged", got)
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
	for !p.client.IsConnectionOpen() && time.Now().Before(deadline) {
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
	for !p.client.IsConnectionOpen() && time.Now().Before(deadline) {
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

// TestText: a reply goes on <Name>/<suffix>, not retained.
func TestText(t *testing.T) {
	p, err := New(testConfig())
	if err != nil {
		t.Fatal(err)
	}
	p.Text("response", "m17:conn")
	got := p.Drain()
	want := []Message{{Topic: p.cfg.Name + "/response", Payload: "m17:conn"}}
	if !slices.Equal(got, want) {
		t.Errorf("queued %+v, want %+v", got, want)
	}
}
