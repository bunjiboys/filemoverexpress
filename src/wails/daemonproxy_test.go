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

	streamA = "11111111-1111-4111-8111-111111111111"
	streamB = "22222222-2222-4222-8222-222222222222"
	streamC = "33333333-3333-4333-8333-333333333333"

	testPSK     = "secret-key"
	errorMarker = 1
)

type (
	rawTestCodec struct{}

	recordedEvent struct {
		name  string
		event StreamEvent
	}

	recorder struct {
		mu     sync.Mutex
		cond   *sync.Cond
		events []recordedEvent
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

func newRecorder() *recorder {
	r := &recorder{}
	r.cond = sync.NewCond(&r.mu)
	return r
}

func (r *recorder) Emit(name string, data any) {
	ev, ok := data.(StreamEvent)
	if !ok {
		panic("emitted payload is not a StreamEvent")
	}
	r.mu.Lock()
	r.events = append(r.events, recordedEvent{name: name, event: ev})
	r.mu.Unlock()
	r.cond.Broadcast()
}

func (r *recorder) forStream(streamID string) []StreamEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []StreamEvent
	for _, e := range r.events {
		if e.name == proxyStreamEvent+streamID {
			out = append(out, e.event)
		}
	}
	return out
}

// waitTerminal blocks until the stream has an end or error event. The package test timeout bounds it.
func (r *recorder) waitTerminal(streamID string) []StreamEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	for {
		var out []StreamEvent
		for _, e := range r.events {
			if e.name == proxyStreamEvent+streamID {
				out = append(out, e.event)
			}
		}
		if n := len(out); n > 0 && out[n-1].Kind != streamKindMessage {
			return out
		}
		r.cond.Wait()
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
	rec    *recorder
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
	rec := newRecorder()
	clock := newFakeClock()
	p := buildDaemonProxy(rec, clock, hc)
	t.Cleanup(func() { _ = p.ServiceShutdown() })
	id, err := p.OpenConnection(ConnectionSpec{BookmarkID: "b1", Address: ts.URL, PSK: psk})
	require.NoError(t, err)
	require.NotEmpty(t, id)
	return &testEnv{proxy: p, rec: rec, clock: clock, daemon: d, server: ts}, id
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
	p := buildDaemonProxy(newRecorder(), newFakeClock(), func() *http.Client { return &http.Client{} })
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

	require.NoError(t, env.proxy.StartStream(id, streamA, procListEvents, []byte{5}))
	events := env.rec.waitTerminal(streamA)

	require.Len(t, events, 6)
	for i := range 5 {
		assert.Equal(t, i+1, events[i].Seq)
		assert.Equal(t, streamKindMessage, events[i].Kind)
		assert.Equal(t, []byte{byte(i)}, events[i].Data)
	}
	assert.Equal(t, 6, events[5].Seq)
	assert.Equal(t, streamKindEnd, events[5].Kind)
	h := env.daemon.lastHeaders()
	assert.Equal(t, proxyOrigin, h.Get("Origin"))
	assert.Equal(t, testPSK, h.Get(proxyAuthHeader))
}

func TestStreamServerErrorEndsWithErrorEvent(t *testing.T) {
	env, id := newTestEnv(t, "")

	require.NoError(t, env.proxy.StartStream(id, streamA, procListEvents, []byte{2, errorMarker}))
	events := env.rec.waitTerminal(streamA)

	require.Len(t, events, 3)
	assert.Equal(t, streamKindError, events[2].Kind)
	assert.Equal(t, 3, events[2].Seq)
	assert.Equal(t, "unauthenticated", events[2].Code)
	assert.Contains(t, events[2].Message, "bad key")
}

func TestStreamUnreachableDaemonEmitsError(t *testing.T) {
	d := newFakeDaemon()
	ts := httptest.NewServer(d.handler())
	env, id := finishEnv(t, d, ts, ts.Client, "")
	ts.Close()

	require.NoError(t, env.proxy.StartStream(id, streamA, procListEvents, []byte{1}))
	events := env.rec.waitTerminal(streamA)

	require.Len(t, events, 1)
	assert.Equal(t, 1, events[0].Seq)
	assert.Equal(t, streamKindError, events[0].Kind)
	assert.Equal(t, "unavailable", events[0].Code)
}

func TestStreamDaemonRestartMidStreamEmitsError(t *testing.T) {
	env, id := newTestEnv(t, "")
	require.NoError(t, env.proxy.StartStream(id, streamA, procBlocking, nil))
	<-env.daemon.blockingStarted

	env.server.CloseClientConnections()
	events := env.rec.waitTerminal(streamA)

	last := events[len(events)-1]
	assert.Equal(t, streamKindError, last.Kind)
	assert.Equal(t, "unavailable", last.Code)
}

func TestCancelStreamIsIdempotentAndSilent(t *testing.T) {
	env, id := newTestEnv(t, "")
	require.NoError(t, env.proxy.StartStream(id, streamA, procBlocking, nil))
	<-env.daemon.blockingStarted

	require.NoError(t, env.proxy.CancelStream(streamA))
	require.NoError(t, env.proxy.CancelStream(streamA))
	<-env.daemon.blockingDone

	assert.NoError(t, env.proxy.CancelStream("never-existed"))
	assert.Empty(t, env.rec.forStream(streamA))
}

func TestCloseConnectionCancelsOnlyItsStreams(t *testing.T) {
	env, id := newTestEnv(t, "")
	otherID, err := env.proxy.OpenConnection(ConnectionSpec{BookmarkID: "b2", Address: env.server.URL})
	require.NoError(t, err)
	require.NoError(t, env.proxy.StartStream(id, streamA, procBlocking, nil))
	require.NoError(t, env.proxy.StartStream(id, streamB, procBlocking, nil))
	require.NoError(t, env.proxy.StartStream(otherID, streamC, procBlocking, nil))
	for range 3 {
		<-env.daemon.blockingStarted
	}

	require.NoError(t, env.proxy.CloseConnection(id))
	<-env.daemon.blockingDone
	<-env.daemon.blockingDone

	assert.Empty(t, env.rec.forStream(streamA))
	assert.Empty(t, env.rec.forStream(streamB))
	assert.Equal(t, codeNotFound, env.proxy.Call(id, procShutdown, nil, 0).Code)
	assert.Empty(t, env.proxy.Call(otherID, procShutdown, nil, 0).Code)

	// The surviving stream still works: cancelling it now is what stops it.
	require.NoError(t, env.proxy.CancelStream(streamC))
	<-env.daemon.blockingDone
}

func TestCloseConnectionUnknownIDIsNotFound(t *testing.T) {
	env, _ := newTestEnv(t, "")

	assert.Error(t, env.proxy.CloseConnection("nope"))
}

func TestServiceShutdownStopsAllStreams(t *testing.T) {
	env, id := newTestEnv(t, "")
	require.NoError(t, env.proxy.StartStream(id, streamA, procBlocking, nil))
	require.NoError(t, env.proxy.StartStream(id, streamB, procBlocking, nil))
	<-env.daemon.blockingStarted
	<-env.daemon.blockingStarted

	require.NoError(t, env.proxy.ServiceShutdown())

	// ServiceShutdown waits for the stream goroutines, so both server handlers have seen the cancel.
	<-env.daemon.blockingDone
	<-env.daemon.blockingDone
	assert.Empty(t, env.rec.forStream(streamA))
	assert.Empty(t, env.rec.forStream(streamB))
	assert.Equal(t, codeNotFound, env.proxy.Call(id, procShutdown, nil, 0).Code)
}

func TestStartStreamValidation(t *testing.T) {
	env, id := newTestEnv(t, "")
	require.NoError(t, env.proxy.StartStream(id, streamA, procBlocking, nil))
	<-env.daemon.blockingStarted

	bad := []struct {
		name         string
		conn, stream string
		method       string
	}{
		{"unknown connection", "nope", streamB, procListEvents},
		{"empty stream id", id, "", procListEvents},
		{"not a uuid", id, "not-a-uuid", procListEvents},
		{"uppercase uuid", id, "AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA", procListEvents},
		{"duplicate live stream", id, streamA, procListEvents},
		{"bad method", id, streamB, "/fme.v1.FmeService/Nope"},
		{"unary method on stream", id, streamB, "/other.v1.Service/ListEvents"},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			assert.Error(t, env.proxy.StartStream(tc.conn, tc.stream, tc.method, []byte{1}))
			assert.Empty(t, env.rec.forStream(streamB))
		})
	}
}

func TestStreamIDCanBeReusedAfterEnd(t *testing.T) {
	env, id := newTestEnv(t, "")
	require.NoError(t, env.proxy.StartStream(id, streamA, procListEvents, []byte{1}))
	env.rec.waitTerminal(streamA)

	// The goroutine that emitted "end" removes the stream shortly after; retry until it does.
	var err error
	for range 1000 {
		if err = env.proxy.StartStream(id, streamA, procListEvents, []byte{1}); err == nil {
			break
		}
	}
	require.NoError(t, err)
}

func TestConcurrentCallsAndStreams(t *testing.T) {
	env, id := newTestEnv(t, "")
	ids := []string{streamA, streamB, streamC}
	var wg sync.WaitGroup
	for _, s := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.NoError(t, env.proxy.StartStream(id, s, procListEvents, []byte{20}))
			events := env.rec.waitTerminal(s)
			assert.Len(t, events, 21)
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

func TestStreamEventJSONShape(t *testing.T) {
	b, err := json.Marshal(StreamEvent{Seq: 2, Kind: streamKindMessage, Data: []byte("hi")})
	require.NoError(t, err)
	assert.JSONEq(t, `{"seq":2,"kind":"message","data":"aGk="}`, string(b))

	b, err = json.Marshal(StreamEvent{Seq: 3, Kind: streamKindError, Code: "unavailable", Message: "gone"})
	require.NoError(t, err)
	assert.JSONEq(t, `{"seq":3,"kind":"error","code":"unavailable","message":"gone"}`, string(b))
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
