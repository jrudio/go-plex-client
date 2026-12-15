package plex

import (
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// fakeNotificationServer stands in for Plex Media Server's notification
// endpoint and records what the client sends on it.
type fakeNotificationServer struct {
	pings      atomic.Int32
	dataFrames atomic.Int32
	lastData   atomic.Value // string

	mu    sync.Mutex
	conns []*websocket.Conn
}

func (f *fakeNotificationServer) handler(t *testing.T) http.HandlerFunc {
	upgrader := websocket.Upgrader{}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/:/websockets/notifications" {
			http.NotFound(w, r)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		f.mu.Lock()
		f.conns = append(f.conns, conn)
		f.mu.Unlock()

		conn.SetPingHandler(func(appData string) error {
			f.pings.Add(1)
			return conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(time.Second))
		})
		for {
			// ReadMessage only returns data frames; control frames go to the handlers.
			_, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			f.dataFrames.Add(1)
			f.lastData.Store(string(msg))
		}
	}
}

// dropAll closes every server-side connection without a close handshake.
func (f *fakeNotificationServer) dropAll() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.conns {
		c.UnderlyingConn().Close()
	}
}

func withPingInterval(t *testing.T, d time.Duration) {
	t.Helper()
	old := notificationPingInterval
	notificationPingInterval = d
	t.Cleanup(func() { notificationPingInterval = old })
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestSubscribeToNotificationsSendsPingsNotDataFrames(t *testing.T) {
	withPingInterval(t, 20*time.Millisecond)

	fake := &fakeNotificationServer{}
	srv := httptest.NewServer(fake.handler(t))
	defer srv.Close()

	p, err := New(srv.URL, "test-token")
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	interrupt := make(chan os.Signal, 1)
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		p.SubscribeToNotifications(NewNotificationEvents(), interrupt, func(error) {})
	}()

	waitFor(t, "3 pings", func() bool { return fake.pings.Load() >= 3 })

	if n := fake.dataFrames.Load(); n != 0 {
		t.Fatalf("client sent %d data frame(s), last %q; want only pings", n, fake.lastData.Load())
	}

	interrupt <- os.Interrupt
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("SubscribeToNotifications did not return after interrupt")
	}
}

func TestSubscribeToNotificationsReportsErrorOnce(t *testing.T) {
	withPingInterval(t, 10*time.Millisecond)

	fake := &fakeNotificationServer{}
	srv := httptest.NewServer(fake.handler(t))
	defer srv.Close()

	p, err := New(srv.URL, "test-token")
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var calls atomic.Int32
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		p.SubscribeToNotifications(NewNotificationEvents(), make(chan os.Signal), func(error) {
			calls.Add(1)
		})
	}()

	waitFor(t, "first ping", func() bool { return fake.pings.Load() >= 1 })
	fake.dropAll()

	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("SubscribeToNotifications did not return after the connection dropped")
	}
	// Give any stray callback from the other goroutine time to fire.
	time.Sleep(100 * time.Millisecond)

	if n := calls.Load(); n != 1 {
		t.Fatalf("error callback called %d times, want 1", n)
	}
}
