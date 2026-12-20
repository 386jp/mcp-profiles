package upstream

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/386jp/mcp-profiles/internal/config"
)

// legacyVersion is an older protocol version: with it the upstream keeps a stateful session,
// which a restart of the upstream loses.
const legacyVersion = "2025-11-25"

// restartableServer is an HTTP upstream that can be restarted (forgetting its sessions) or made to fail.
type restartableServer struct {
	handler atomic.Pointer[http.Handler]
	failing atomic.Bool
	ts      *httptest.Server
}

func newRestartableServer(t *testing.T) *restartableServer {
	t.Helper()
	s := &restartableServer{}
	s.restart()
	s.ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.failing.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		(*s.handler.Load()).ServeHTTP(w, r)
	}))
	t.Cleanup(s.ts.Close)
	return s
}

// restart replaces the handler, so that the sessions of the old one are unknown.
func (s *restartableServer) restart() {
	server := mcp.NewServer(&mcp.Implementation{Name: "http-upstream"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "echo"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil, nil
	})
	var h http.Handler = mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	s.handler.Store(&h)
}

func (s *restartableServer) profile() config.Profile {
	return config.Profile{Type: config.TypeHTTP, URL: s.ts.URL, ProtocolVersion: legacyVersion}
}

func newHTTPUpstream(t *testing.T, s *restartableServer, opts Options) *Upstream {
	t.Helper()
	opts.ConnectTimeout = 5 * time.Second
	opts.RetryInitialInterval = 10 * time.Millisecond
	opts.RetryMaxInterval = 50 * time.Millisecond
	u := New("http", s.profile(), opts)
	t.Cleanup(func() { _ = u.Close() })
	tools, err := u.Connect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	u.SetExpected(tools)
	return u
}

func callEcho(t *testing.T, u *Upstream) {
	t.Helper()
	res, err := u.CallTool(context.Background(), &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("call: %v (state %+v)", err, u.State())
	}
	if res.IsError {
		t.Fatalf("call returned an error result: %+v", res)
	}
}

func waitStatus(t *testing.T, u *Upstream, want Status) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if u.State().Status == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("status did not become %s: %+v", want, u.State())
}

func TestProtocolVersionIsRequested(t *testing.T) {
	s := newRestartableServer(t)
	u := newHTTPUpstream(t, s, Options{})
	u.mu.Lock()
	got := u.session.InitializeResult().ProtocolVersion
	u.mu.Unlock()
	if got != legacyVersion {
		t.Fatalf("protocol version = %s, want %s", got, legacyVersion)
	}
}

func TestLostHTTPSessionIsRecoveredAndCallRetried(t *testing.T) {
	s := newRestartableServer(t)
	u := newHTTPUpstream(t, s, Options{})
	callEcho(t, u)

	s.restart() // the upstream forgets the session
	callEcho(t, u)
	if st := u.State(); st.Status != StatusActive {
		t.Fatalf("state = %+v", st)
	}
	callEcho(t, u)
}

func TestLostHTTPSessionInLazyModeGoesIdleAndReconnects(t *testing.T) {
	s := newRestartableServer(t)
	u := newHTTPUpstream(t, s, Options{Lazy: true})
	callEcho(t, u)

	s.restart()
	callEcho(t, u)
	if st := u.State(); st.Status != StatusActive {
		t.Fatalf("state = %+v", st)
	}
}

func TestFailedReconnectRetriesWithBackoff(t *testing.T) {
	s := newRestartableServer(t)
	u := newHTTPUpstream(t, s, Options{})

	s.failing.Store(true)
	if st := u.Reconnect(context.Background()); st.Status != StatusReconnecting {
		t.Fatalf("state after a failed reconnect = %+v, want reconnecting", st)
	}
	// Calls fail while reconnecting, but do not disable the profile.
	if _, err := u.CallTool(context.Background(), &mcp.CallToolParams{Name: "echo"}); err == nil {
		t.Fatal("call succeeded while the upstream was failing")
	}
	if st := u.State(); st.Status != StatusReconnecting {
		t.Fatalf("state = %+v, want reconnecting", st)
	}

	s.failing.Store(false)
	s.restart()
	waitStatus(t, u, StatusActive)
	callEcho(t, u)
}

func TestCloseStopsRetrying(t *testing.T) {
	s := newRestartableServer(t)
	u := newHTTPUpstream(t, s, Options{})
	s.failing.Store(true)
	u.Reconnect(context.Background())
	if err := u.Close(); err != nil {
		t.Fatal(err)
	}
	s.failing.Store(false)
	time.Sleep(200 * time.Millisecond)
	if st := u.State(); st.Status != StatusDisabled || st.Reason != "closed" {
		t.Fatalf("state after close = %+v", st)
	}
}
