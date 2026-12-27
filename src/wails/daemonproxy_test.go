package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	procShutdown   = proxyProcedurePath + "Shutdown"
	procConfig     = proxyProcedurePath + "GetConfiguration"
	procListEvents = proxyProcedurePath + "ListEvents"
	procBlocking   = proxyProcedurePath + "ListTasksForJobStream"

	testPSK     = "secret-key"
	errorMarker = 1
)

type (
	rawTestCodec struct{}

	// fakeStreamConn stands in for a Wails StreamConn: the test pushes page frames into in and
	// reads the frames Go sends from out.
	fakeStreamConn struct {
		in     chan []byte
		out    chan StreamFrame
		ctx    context.Context
		cancel context.CancelFunc
		closed chan struct{}
		once   sync.Once
	}
	fakeTimer struct {
		d time.Duration
		c chan time.Time
	}

	fakeClock struct {
		mu     sync.Mutex
		timers []*fakeTimer
		added  chan *fakeTimer
	}

	// fakeDaemon is an in-process Connect server that speaks raw bytes, standing in for the daemon.
	fakeDaemon struct {
		mu      sync.Mutex
		headers []http.Header

		blockingStarted chan struct{}
		blockingDone    chan struct{}
	}
)

func (rawTestCodec) Name() string { return "proto" }

func (rawTestCodec) Marshal(m any) ([]byte, error) {
	b, ok := m.(*[]byte)
	if !ok {
		return nil, errors.New("unexpected message type")
	}
	return *b, nil
}

func (rawTestCodec) Unmarshal(data []byte, m any) error {
	b, ok := m.(*[]byte)
	if !ok {
		return errors.New("unexpected message type")
	}
	*b = append([]byte(nil), data...)
	return nil
}

func newFakeStreamConn() *fakeStreamConn {
	ctx, cancel := context.WithCancel(context.Background())
	return &fakeStreamConn{
		in:     make(chan []byte, 1),
		out:    make(chan StreamFrame, 64),
		ctx:    ctx,
		cancel: cancel,
		closed: make(chan struct{}),
	}
}

func (f *fakeStreamConn) Receive() ([]byte, error) {
	select {
	case b := <-f.in:
		return b, nil
	case <-f.ctx.Done():
		return nil, errors.New("stream closed")
	}
}

func (f *fakeStreamConn) Send(data []byte) error {
	if f.ctx.Err() != nil {
		return errors.New("stream closed")
	}
	var frame StreamFrame
	if err := json.Unmarshal(data, &frame); err != nil {
		return err
	}
	select {
	case f.out <- frame:
		return nil
	case <-f.ctx.Done():
		return errors.New("stream closed")
	}
}

func (f *fakeStreamConn) Context() context.Context { return f.ctx }

func (f *fakeStreamConn) Close() error {
	f.once.Do(func() { close(f.closed) })
	return nil
}

// pageClose is the page closing its end of the stream.
func (f *fakeStreamConn) pageClose() { f.cancel() }

// open starts serveStream for one page connection and sends its request frame.
func (env *testEnv) open(t *testing.T, connectionID, method string, request []byte) (*fakeStreamConn, chan struct{}) {
	t.Helper()
	c := newFakeStreamConn()
	t.Cleanup(c.pageClose)
	done := make(chan struct{})
	go func() {
		defer close(done)
		env.proxy.serveStream(c)
	}()
	frame, err := json.Marshal(StreamRequest{ConnectionID: connectionID, Method: method, Request: request})
	require.NoError(t, err)
	c.in <- frame
	return c, done
}

// frames collects every frame until Go closes the stream. The package test timeout bounds it.
func (f *fakeStreamConn) frames(done chan struct{}) []StreamFrame {
	<-done
	<-f.closed
	var out []StreamFrame
	for {
		select {
		case fr := <-f.out:
			out = append(out, fr)
		default:
			return out
		}
	}
}
func newFakeClock() *fakeClock {
	return &fakeClock{added: make(chan *fakeTimer, 16)}
}

func (f *fakeClock) NewTimer(d time.Duration) (<-chan time.Time, func()) {
	t := &fakeTimer{d: d, c: make(chan time.Time, 1)}
	f.mu.Lock()
	f.timers = append(f.timers, t)
	f.mu.Unlock()
	f.added <- t
	return t.c, func() {}
}

func (t *fakeTimer) fire() { t.c <- time.Time{} }

func newFakeDaemon() *fakeDaemon {
	return &fakeDaemon{
		blockingStarted: make(chan struct{}, 8),
		blockingDone:    make(chan struct{}, 8),
	}
}

func (d *fakeDaemon) record(h http.Header) {
	d.mu.Lock()
	d.headers = append(d.headers, h.Clone())
	d.mu.Unlock()
}

func (d *fakeDaemon) lastHeaders() http.Header {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.headers[len(d.headers)-1]
}

func (d *fakeDaemon) handler() http.Handler {
	mux := http.NewServeMux()
	codec := connect.WithCodec(rawTestCodec{})

	mux.Handle(procShutdown, connect.NewUnaryHandler(procShutdown,
		func(_ context.Context, req *connect.Request[[]byte]) (*connect.Response[[]byte], error) {
			d.record(req.Header())
			out := append([]byte("echo:"), *req.Msg...)
			return connect.NewResponse(&out), nil
		}, codec))

	mux.Handle(procConfig, connect.NewUnaryHandler(procConfig,
		func(_ context.Context, _ *connect.Request[[]byte]) (*connect.Response[[]byte], error) {
			return nil, connect.NewError(connect.CodePermissionDenied, errors.New("no config for you"))
		}, codec))

	// ListEvents: request byte 0 is the message count, byte 1 non-zero ends the stream with an error.
	mux.Handle(procListEvents, connect.NewServerStreamHandler(procListEvents,
		func(_ context.Context, req *connect.Request[[]byte], st *connect.ServerStream[[]byte]) error {
			d.record(req.Header())
			count := int((*req.Msg)[0])
			for i := range count {
				msg := []byte{byte(i)}
				if err := st.Send(&msg); err != nil {
					return err
				}
			}
			if len(*req.Msg) > 1 && (*req.Msg)[1] == errorMarker {
				return connect.NewError(connect.CodeUnauthenticated, errors.New("bad key"))
			}
			return nil
		}, codec))

	mux.Handle(procBlocking, connect.NewServerStreamHandler(procBlocking,
		func(ctx context.Context, _ *connect.Request[[]byte], _ *connect.ServerStream[[]byte]) error {
			d.blockingStarted <- struct{}{}
			<-ctx.Done()
			d.blockingDone <- struct{}{}
			return ctx.Err()
		}, codec))

	return mux
}

type testEnv struct {
	proxy  *DaemonProxy
	clock  *fakeClock
	daemon *fakeDaemon
	server *httptest.Server
}

func newTestEnv(t *testing.T, psk string) (*testEnv, string) {
	t.Helper()
	d := newFakeDaemon()
	ts := httptest.NewServer(d.handler())
	t.Cleanup(ts.Close)
	return finishEnv(t, d, ts, ts.Client, psk)
}

func finishEnv(t *testing.T, d *fakeDaemon, ts *httptest.Server, hc func() *http.Client, psk string) (*testEnv, string) {
	t.Helper()
	clock := newFakeClock()
	p := buildDaemonProxy(clock, hc)
	t.Cleanup(func() { _ = p.ServiceShutdown() })
	id, err := p.OpenConnection(ConnectionSpec{BookmarkID: "b1", Address: ts.URL, PSK: psk})
	require.NoError(t, err)
	require.NotEmpty(t, id)
	return &testEnv{proxy: p, clock: clock, daemon: d, server: ts}, id
}

func TestCallRoundTrip(t *testing.T) {
	env, id := newTestEnv(t, "")

	res := env.proxy.Call(id, procShutdown, []byte("ping"), 0)

	assert.Empty(t, res.Code)
	assert.Empty(t, res.Message)
	assert.Equal(t, []byte("echo:ping"), res.Response)
}

func TestCallSendsOriginAndPSK(t *testing.T) {
	env, id := newTestEnv(t, testPSK)

	res := env.proxy.Call(id, procShutdown, nil, 0)

	require.Empty(t, res.Code)
	h := env.daemon.lastHeaders()
	assert.Equal(t, proxyOrigin, h.Get("Origin"))
	assert.Equal(t, testPSK, h.Get(proxyAuthHeader))
}

func TestCallOmitsKeyHeaderWithoutPSK(t *testing.T) {
	env, id := newTestEnv(t, "")

	res := env.proxy.Call(id, procShutdown, nil, 0)

	require.Empty(t, res.Code)
	h := env.daemon.lastHeaders()
	assert.Equal(t, proxyOrigin, h.Get("Origin"))
	assert.Empty(t, h.Values(proxyAuthHeader))
}

func TestCallPreservesServerErrorCode(t *testing.T) {
	env, id := newTestEnv(t, "")

	res := env.proxy.Call(id, procConfig, nil, 0)

	assert.Equal(t, "permission_denied", res.Code)
	assert.Contains(t, res.Message, "no config for you")
	assert.Empty(t, res.Response)
}

func TestCallUnreachableDaemonIsUnavailable(t *testing.T) {
	d := newFakeDaemon()
	ts := httptest.NewServer(d.handler())
	env, id := finishEnv(t, d, ts, ts.Client, "")
	ts.Close()

	res := env.proxy.Call(id, procShutdown, nil, 0)

	assert.Equal(t, "unavailable", res.Code)
	assert.NotEmpty(t, res.Message)
}

func TestCallUntrustedTLSIsUnavailable(t *testing.T) {
	d := newFakeDaemon()
	ts := httptest.NewTLSServer(d.handler())
	t.Cleanup(ts.Close)
	// A plain client uses system roots, which do not trust the test server certificate.
	env, id := finishEnv(t, d, ts, func() *http.Client { return &http.Client{} }, "")

	res := env.proxy.Call(id, procShutdown, nil, 0)

	assert.Equal(t, "unavailable", res.Code)
}

func TestCallTrustedTLSWorks(t *testing.T) {
	d := newFakeDaemon()
	ts := httptest.NewTLSServer(d.handler())
	t.Cleanup(ts.Close)
	env, id := finishEnv(t, d, ts, ts.Client, "")

	res := env.proxy.Call(id, procShutdown, []byte("x"), 0)

	assert.Empty(t, res.Code)
	assert.Equal(t, []byte("echo:x"), res.Response)
}

func TestCallTimeoutDurations(t *testing.T) {
	cases := []struct {
		name      string
		timeoutMs int
		want      time.Duration
	}{
		{"zero uses default", 0, 30 * time.Second},
		{"explicit", 5000, 5 * time.Second},
		{"clamped to max", 99_999_999, 10 * time.Minute},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env, id := newTestEnv(t, "")
			done := make(chan CallResult, 1)
			go func() { done <- env.proxy.Call(id, procShutdown, nil, tc.timeoutMs) }()

			timer := <-env.clock.added
			res := <-done

			assert.Equal(t, tc.want, timer.d)
			assert.Empty(t, res.Code)
		})
	}
}

func TestCallNegativeTimeoutIsInvalid(t *testing.T) {
	env, id := newTestEnv(t, "")

	res := env.proxy.Call(id, procShutdown, nil, -1)

	assert.Equal(t, codeInvalidArgument, res.Code)
}

func TestCallTimeoutFiresOnInjectedClock(t *testing.T) {
	env, _ := newTestEnv(t, "")
	// A daemon that never answers until the test ends.
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		<-release
	}))
	t.Cleanup(slow.Close)
	t.Cleanup(func() { close(release) }) // runs before slow.Close
	slowID, err := env.proxy.OpenConnection(ConnectionSpec{BookmarkID: "slow", Address: slow.URL})
	require.NoError(t, err)

	done := make(chan CallResult, 1)
	go func() { done <- env.proxy.Call(slowID, procShutdown, nil, 1000) }()
	timer := <-env.clock.added
	timer.fire()
	res := <-done

	assert.Equal(t, "deadline_exceeded", res.Code)
}

func TestCallRefusesBadMethods(t *testing.T) {
	env, id := newTestEnv(t, "")
	methods := []string{
		"",
		"Shutdown",
		"/Shutdown",
		"/other.v1.Service/Shutdown",
		"/fme.v1.FmeService/",
		"/fme.v1.FmeService/DoesNotExist",
		"/fme.v1.FmeService/../Shutdown",
		"/fme.v1.FmeService/Shutdown/extra",
		"/fme.v1.FmeService/Shutdown?x=1",
		"http://evil.example/fme.v1.FmeService/Shutdown",
	}
	for _, m := range methods {
		t.Run(m, func(t *testing.T) {
			res := env.proxy.Call(id, m, nil, 0)
			assert.Equal(t, codeInvalidArgument, res.Code)
		})
	}
}

func TestCallUnknownConnection(t *testing.T) {
	env, _ := newTestEnv(t, "")

	res := env.proxy.Call("nope", procShutdown, nil, 0)

	assert.Equal(t, codeNotFound, res.Code)
}

func TestOpenConnectionValidatesAddress(t *testing.T) {
	p := buildDaemonProxy(newFakeClock(), func() *http.Client { return &http.Client{} })
	t.Cleanup(func() { _ = p.ServiceShutdown() })

	bad := []string{
		"",
		"localhost:8080",
		"ftp://host:1",
		"ws://host:1",
		"file:///etc/passwd",
		"http://",
		"http://user:pw@host:1",
		"http://host:1/some/path",
		"http://host:1?x=1",
		"http://host:1#frag",
	}
	for _, addr := range bad {
		_, err := p.OpenConnection(ConnectionSpec{Address: addr})
		assert.Error(t, err, addr)
	}

	good := []string{"http://127.0.0.1:8080", "https://daemon.example:9443", "http://[::1]:8080/"}
	for _, addr := range good {
		id, err := p.OpenConnection(ConnectionSpec{Address: addr})
		require.NoError(t, err, addr)
		assert.NotEmpty(t, id)
	}
}

func TestStreamDeliversMessagesInOrderThenEnd(t *testing.T) {
	env, id := newTestEnv(t, testPSK)

	c, done := env.open(t, id, procListEvents, []byte{5})
	frames := c.frames(done)

	require.Len(t, frames, 6)
	for i := range 5 {
		assert.Equal(t, streamKindMessage, frames[i].Kind)
		assert.Equal(t, []byte{byte(i)}, frames[i].Data)
	}
	assert.Equal(t, StreamFrame{Kind: streamKindEnd}, frames[5])
	h := env.daemon.lastHeaders()
	assert.Equal(t, proxyOrigin, h.Get("Origin"))
	assert.Equal(t, testPSK, h.Get(proxyAuthHeader))
}

func TestStreamServerErrorEndsWithErrorFrame(t *testing.T) {
	env, id := newTestEnv(t, "")

	c, done := env.open(t, id, procListEvents, []byte{2, errorMarker})
	frames := c.frames(done)

	require.Len(t, frames, 3)
	assert.Equal(t, streamKindError, frames[2].Kind)
	assert.Equal(t, "unauthenticated", frames[2].Code)
	assert.Contains(t, frames[2].Message, "bad key")
}

func TestStreamUnreachableDaemonSendsError(t *testing.T) {
	d := newFakeDaemon()
	ts := httptest.NewServer(d.handler())
	env, id := finishEnv(t, d, ts, ts.Client, "")
	ts.Close()

	c, done := env.open(t, id, procListEvents, []byte{1})
	frames := c.frames(done)

	require.Len(t, frames, 1)
	assert.Equal(t, streamKindError, frames[0].Kind)
	assert.Equal(t, "unavailable", frames[0].Code)
}

func TestStreamDaemonRestartMidStreamSendsError(t *testing.T) {
	env, id := newTestEnv(t, "")
	c, done := env.open(t, id, procBlocking, nil)
	<-env.daemon.blockingStarted

	env.server.CloseClientConnections()
	frames := c.frames(done)

	require.NotEmpty(t, frames)
	last := frames[len(frames)-1]
	assert.Equal(t, streamKindError, last.Kind)
	assert.Equal(t, "unavailable", last.Code)
}

func TestStreamRequestErrors(t *testing.T) {
	env, id := newTestEnv(t, "")
	cases := []struct {
		name  string
		frame []byte
		code  string
	}{
		{"not json", []byte("{"), codeInvalidArgument},
		{"unknown connection", mustJSON(t, StreamRequest{ConnectionID: "nope", Method: procListEvents}), codeNotFound},
		{"method not allowed", mustJSON(t, StreamRequest{ConnectionID: id, Method: "/other.v1.Service/ListEvents"}), codeInvalidArgument},
		{"unknown method", mustJSON(t, StreamRequest{ConnectionID: id, Method: "/fme.v1.FmeService/Nope"}), codeInvalidArgument},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newFakeStreamConn()
			t.Cleanup(c.pageClose)
			done := make(chan struct{})
			go func() {
				defer close(done)
				env.proxy.serveStream(c)
			}()
			c.in <- tc.frame
			frames := c.frames(done)

			require.Len(t, frames, 1)
			assert.Equal(t, streamKindError, frames[0].Kind)
			assert.Equal(t, tc.code, frames[0].Code)
		})
	}
}

func TestStreamPageGoneBeforeRequest(t *testing.T) {
	env, _ := newTestEnv(t, "")
	c := newFakeStreamConn()
	c.pageClose()

	done := make(chan struct{})
	go func() {
		defer close(done)
		env.proxy.serveStream(c)
	}()

	assert.Empty(t, c.frames(done))
}

func TestStreamPageCloseCancelsDaemonStream(t *testing.T) {
	env, id := newTestEnv(t, "")
	c, done := env.open(t, id, procBlocking, nil)
	<-env.daemon.blockingStarted

	c.pageClose()
	<-env.daemon.blockingDone

	assert.Empty(t, c.frames(done))
}

func TestCloseConnectionStopsOnlyItsStreams(t *testing.T) {
	env, id := newTestEnv(t, "")
	otherID, err := env.proxy.OpenConnection(ConnectionSpec{BookmarkID: "b2", Address: env.server.URL})
	require.NoError(t, err)
	a, doneA := env.open(t, id, procBlocking, nil)
	b, doneB := env.open(t, id, procBlocking, nil)
	other, doneOther := env.open(t, otherID, procBlocking, nil)
	for range 3 {
		<-env.daemon.blockingStarted
	}

	require.NoError(t, env.proxy.CloseConnection(id))

	// CloseConnection waits for the stream handlers, so both have returned and closed their stream.
	assert.Empty(t, a.frames(doneA))
	assert.Empty(t, b.frames(doneB))
	<-env.daemon.blockingDone
	<-env.daemon.blockingDone
	assert.Equal(t, codeNotFound, env.proxy.Call(id, procShutdown, nil, 0).Code)
	assert.Empty(t, env.proxy.Call(otherID, procShutdown, nil, 0).Code)

	// The other connection's stream still runs until its page closes it.
	other.pageClose()
	<-env.daemon.blockingDone
	assert.Empty(t, other.frames(doneOther))
}

func TestCloseConnectionUnknownIDIsNotFound(t *testing.T) {
	env, _ := newTestEnv(t, "")

	assert.Error(t, env.proxy.CloseConnection("nope"))
}

func TestServiceShutdownStopsAllStreams(t *testing.T) {
	env, id := newTestEnv(t, "")
	a, doneA := env.open(t, id, procBlocking, nil)
	b, doneB := env.open(t, id, procBlocking, nil)
	<-env.daemon.blockingStarted
	<-env.daemon.blockingStarted

	require.NoError(t, env.proxy.ServiceShutdown())

	assert.Empty(t, a.frames(doneA))
	assert.Empty(t, b.frames(doneB))
	<-env.daemon.blockingDone
	<-env.daemon.blockingDone
	assert.Equal(t, codeNotFound, env.proxy.Call(id, procShutdown, nil, 0).Code)
}

func TestConcurrentCallsAndStreams(t *testing.T) {
	env, id := newTestEnv(t, "")
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, done := env.open(t, id, procListEvents, []byte{20})
			assert.Len(t, c.frames(done), 21)
		}()
	}
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.Empty(t, env.proxy.Call(id, procShutdown, []byte("c"), 0).Code)
		}()
	}
	wg.Wait()
}

func TestStreamJSONShapes(t *testing.T) {
	b, err := json.Marshal(StreamFrame{Kind: streamKindMessage, Data: []byte("hi")})
	require.NoError(t, err)
	assert.JSONEq(t, `{"kind":"message","data":"aGk="}`, string(b))

	b, err = json.Marshal(StreamFrame{Kind: streamKindError, Code: "unavailable", Message: "gone"})
	require.NoError(t, err)
	assert.JSONEq(t, `{"kind":"error","code":"unavailable","message":"gone"}`, string(b))

	var req StreamRequest
	require.NoError(t, json.Unmarshal([]byte(`{"connectionID":"c1","method":"/m","request":"aGk="}`), &req))
	assert.Equal(t, StreamRequest{ConnectionID: "c1", Method: "/m", Request: []byte("hi")}, req)
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}

func TestFmeServiceProceduresMatchProto(t *testing.T) {
	src, err := os.ReadFile("../protobuf/fme/v1/fme_service.proto")
	require.NoError(t, err)
	matches := regexp.MustCompile(`(?m)^\s*rpc\s+(\w+)\s*\(`).FindAllStringSubmatch(string(src), -1)
	want := map[string]struct{}{}
	for _, m := range matches {
		want[m[1]] = struct{}{}
	}

	assert.Len(t, want, 37)
	assert.Equal(t, want, fmeServiceProcedures)
}
