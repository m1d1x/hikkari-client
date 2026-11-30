package diag

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// Every Hikkari entry is looked at once with its profile's TLS name; other
// protocols and entries given by name are left out.
func TestWakeEntriesListHikkariEntriesWithTheirName(t *testing.T) {
	config := []byte(`{"outbounds": [
		{"tag": "p-hk", "type": "hikkari", "server": "10.0.0.1", "server_port": 8443, "tls": {"server_name": "edge.example"},
			"entries": [{"server": "10.0.0.2", "server_port": 8443}, {"server": "entry.example", "server_port": 8443}]},
		{"tag": "p-hk2", "type": "hikkari", "server": "10.0.0.1", "server_port": 8443, "tls": {"server_name": "edge.example"}},
		{"tag": "p-vl", "type": "vless", "server": "10.0.0.3", "server_port": 443, "tls": {"server_name": "x.example"}},
		{"tag": "direct", "type": "direct"}]}`)
	got, err := wakeEntries(config)
	if err != nil {
		t.Fatal(err)
	}
	want := []wakeEntry{
		{Tag: "p-hk", Index: 0, Addr: "10.0.0.1:8443", SNI: "edge.example"},
		{Tag: "p-hk", Index: 1, Addr: "10.0.0.2:8443", SNI: "edge.example"},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("entries %+v, want %+v", got, want)
	}
}

// The handshake says how it ended: through, reset by the other side, or no
// connection at all.
func TestWakeTLSTellsHowTheHandshakeEnded(t *testing.T) {
	local := net.ParseIP("127.0.0.1")
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	if got := wakeTLS(context.Background(), local, srv.Listener.Addr().String(), "edge.example"); !strings.HasPrefix(got, "ok(") {
		t.Fatalf("live server: %s", got)
	}

	resetter, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer resetter.Close()
	go func() {
		for {
			conn, err := resetter.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 1)
			_, _ = conn.Read(buf) // the hello arrives, then the reset
			_ = conn.(*net.TCPConn).SetLinger(0)
			_ = conn.Close()
		}
	}()
	if got := wakeTLS(context.Background(), local, resetter.Addr().String(), "edge.example"); got != "reset" && got != "eof" {
		t.Fatalf("resetting server: %s", got)
	}

	closed, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := closed.Addr().String()
	_ = closed.Close()
	if got := wakeTLS(context.Background(), local, addr, "edge.example"); !strings.HasPrefix(got, "tcp-") {
		t.Fatalf("closed port: %s", got)
	}
}

type wakeLog struct {
	mu  sync.Mutex
	all []string
}

func (l *wakeLog) Logf(format string, args ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.all = append(l.all, fmt.Sprintf(format, args...))
}

func (l *wakeLog) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.all, "\n")
}

// answerDelay stands in for the core's API with a profile that answers.
func answerDelay(t *testing.T, delay int) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"delay": %d}`, delay)
	}))
	base := clashBase
	clashBase = srv.URL
	t.Cleanup(func() { clashBase = base; srv.Close() })
}

// Outside tester mode nothing is looked at; a start that finds the profile
// alive leaves one short line and no episode.
func TestWakeStartAliveIsOneLineAndOnlyInTesterMode(t *testing.T) {
	answerDelay(t, 120)
	log := &wakeLog{}
	r := New(log, "/nonexistent")
	r.startWake(context.Background(), "start", 0)
	if log.text() != "" {
		t.Fatalf("ran with no gate: %q", log.text())
	}
	r.SetReachGate(func() bool { return true })
	r.startWake(context.Background(), "start", 0)
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(log.text(), "verdict=alive") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got := log.text()
	if !strings.Contains(got, "[diag:wake] start profile=120ms") || !strings.Contains(got, "end reason=start rounds=1 verdict=alive") {
		t.Fatalf("log %q", got)
	}
	if strings.Contains(got, "round=") {
		t.Fatalf("a live start took a full round: %q", got)
	}
}

// A dead profile reads as such, with the core's reason.
func TestWakePingSaysWhyTheProfileIsDead(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"message":"context deadline exceeded"}`, http.StatusGatewayTimeout)
	}))
	defer srv.Close()
	base := clashBase
	clashBase = srv.URL
	defer func() { clashBase = base }()
	got, alive := wakePing()
	if alive || !strings.HasPrefix(got, "fail(") {
		t.Fatalf("ping %q alive=%v", got, alive)
	}
}
