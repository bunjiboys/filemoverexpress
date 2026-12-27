package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
)

const (
	proxyOrigin        = "http://wails.localhost"
	proxyAuthHeader    = "x-fme-key"
	proxyProcedurePath = "/fme.v1.FmeService/"
	proxyStreamEvent   = "fme:stream:"

	defaultCallTimeout = 30 * time.Second
	maxCallTimeout     = 10 * time.Minute

	codeInvalidArgument = "invalid_argument"
	codeNotFound        = "not_found"

	streamKindMessage = "message"
	streamKindEnd     = "end"
	streamKindError   = "error"
)

var streamIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

type (
	// ConnectionSpec describes a daemon a connection is opened to.
	ConnectionSpec struct {
		BookmarkID string
		Address    string
		PSK        string
	}

	// CallResult is the outcome of a unary call. Code is empty on success.
	CallResult struct {
		Response []byte
		Code     string
		Message  string
	}

	// StreamEvent is the payload of a "fme:stream:<streamID>" event.
	StreamEvent struct {
		Seq     int    `json:"seq"`
		Kind    string `json:"kind"`
		Data    []byte `json:"data,omitempty"`
		Code    string `json:"code,omitempty"`
		Message string `json:"message,omitempty"`
	}

	// eventEmitter delivers stream events to the GUI.
	eventEmitter interface {
		Emit(name string, data any)
	}

	// proxyClock supplies timers so tests can control time.
	proxyClock interface {
		NewTimer(d time.Duration) (<-chan time.Time, func())
	}

	// DaemonProxy is the bound service that owns the connections to daemons. Every connection and
	// stream has an owner: a stream goroutine belongs to its connection, and ServiceShutdown and
	// CloseConnection cancel and wait for them.
	DaemonProxy struct {
		emitter    eventEmitter
		clock      proxyClock
		httpClient func() *http.Client

		mu      sync.Mutex
		conns   map[string]*proxyConn
		streams map[string]*proxyStream
	}

	proxyConn struct {
		address string
		psk     string
		client  *http.Client
		ctx     context.Context
		cancel  context.CancelFunc
		wg      sync.WaitGroup
	}

	proxyStream struct {
		id     string
		conn   *proxyConn
		cancel context.CancelFunc

		mu        sync.Mutex
		seq       int
		cancelled bool
	}

	// rawCodec passes serialized protobuf bytes through unchanged, so the proxy needs no per-RPC code.
	rawCodec struct{}

	// realClock uses wall-clock timers.
	realClock struct{}
)

func (rawCodec) Name() string { return "proto" }

func (rawCodec) Marshal(m any) ([]byte, error) {
	b, ok := m.(*[]byte)
	if !ok {
		return nil, fmt.Errorf("raw codec: unexpected message type %T", m)
	}
	return *b, nil
}

func (rawCodec) Unmarshal(data []byte, m any) error {
	b, ok := m.(*[]byte)
	if !ok {
		return fmt.Errorf("raw codec: unexpected message type %T", m)
	}
	*b = append([]byte(nil), data...)
	return nil
}

func (realClock) NewTimer(d time.Duration) (<-chan time.Time, func()) {
	t := time.NewTimer(d)
	return t.C, func() { t.Stop() }
}

// NewDaemonProxy creates the service that is registered with Wails. The emitter is set in ServiceStartup.
func NewDaemonProxy() *DaemonProxy {
	return buildDaemonProxy(nil, realClock{}, func() *http.Client { return &http.Client{} })
}

func buildDaemonProxy(emitter eventEmitter, clock proxyClock, httpClient func() *http.Client) *DaemonProxy {
	return &DaemonProxy{
		emitter:    emitter,
		clock:      clock,
		httpClient: httpClient,
		conns:      map[string]*proxyConn{},
		streams:    map[string]*proxyStream{},
	}
}

// ServiceShutdown closes every connection and waits for its streams to stop.
func (p *DaemonProxy) ServiceShutdown() error {
	p.mu.Lock()
	conns := make([]*proxyConn, 0, len(p.conns))
	for id, c := range p.conns {
		conns = append(conns, c)
		delete(p.conns, id)
	}
	streams := p.streamsOf(conns...)
	p.mu.Unlock()

	for _, c := range conns {
		c.stop(streams)
	}
	return nil
}

// OpenConnection validates the spec and registers a connection. It does no network I/O.
func (p *DaemonProxy) OpenConnection(spec ConnectionSpec) (string, error) {
	address, err := validateAddress(spec.Address)
	if err != nil {
		return "", err
	}

	base := p.httpClient()
	client := *base
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	ctx, cancel := context.WithCancel(context.Background())
	conn := &proxyConn{address: address, psk: spec.PSK, client: &client, ctx: ctx, cancel: cancel}
	id, err := newConnectionID()
	if err != nil {
		cancel()
		return "", err
	}

	p.mu.Lock()
	p.conns[id] = conn
	p.mu.Unlock()
	return id, nil
}

// CloseConnection cancels the connection's calls and streams and waits for the streams to stop.
func (p *DaemonProxy) CloseConnection(connectionID string) error {
	p.mu.Lock()
	conn, ok := p.conns[connectionID]
	delete(p.conns, connectionID)
	var streams []*proxyStream
	if ok {
		streams = p.streamsOf(conn)
	}
	p.mu.Unlock()
	if !ok {
		return fmt.Errorf("connection %q not found", connectionID)
	}
	conn.stop(streams)
	return nil
}

// Call forwards a unary RPC. timeoutMs of 0 means 30 seconds; the maximum is 10 minutes.
func (p *DaemonProxy) Call(connectionID, method string, request []byte, timeoutMs int) CallResult {
	conn, errResult := p.lookup(connectionID)
	if conn == nil {
		return *errResult
	}
	if !validMethod(method) {
		return CallResult{Code: codeInvalidArgument, Message: fmt.Sprintf("method %q is not allowed", method)}
	}
	timeout, ok := callTimeout(timeoutMs)
	if !ok {
		return CallResult{Code: codeInvalidArgument, Message: "timeoutMs must not be negative"}
	}

	ctx, cancel := context.WithCancel(conn.ctx)
	defer cancel()

	var timedOut atomic.Bool
	expired, stopTimer := p.clock.NewTimer(timeout)
	defer stopTimer()
	finished := make(chan struct{})
	defer close(finished)
	// This goroutine is owned by Call: it ends when the timer fires or Call returns.
	go func() {
		select {
		case <-expired:
			timedOut.Store(true)
			cancel()
		case <-finished:
		}
	}()

	res, err := conn.newClient(method).CallUnary(ctx, conn.newRequest(request))
	if err != nil {
		code := connect.CodeOf(err)
		if timedOut.Load() {
			code = connect.CodeDeadlineExceeded
		}
		return CallResult{Code: code.String(), Message: err.Error()}
	}
	return CallResult{Response: *res.Msg}
}

// StartStream starts a server-streaming RPC. The GUI chooses streamID and listens to
// "fme:stream:<streamID>" before calling, so no event can be missed.
func (p *DaemonProxy) StartStream(connectionID, streamID, method string, request []byte) error {
	if !streamIDPattern.MatchString(streamID) {
		return fmt.Errorf("%s: streamID must be a lowercase UUID", codeInvalidArgument)
	}
	if !validMethod(method) {
		return fmt.Errorf("%s: method %q is not allowed", codeInvalidArgument, method)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	conn, ok := p.conns[connectionID]
	if !ok {
		return fmt.Errorf("%s: connection %q not found", codeNotFound, connectionID)
	}
	if _, dup := p.streams[streamID]; dup {
		return fmt.Errorf("%s: stream %q is already running", codeInvalidArgument, streamID)
	}

	ctx, cancel := context.WithCancel(conn.ctx)
	s := &proxyStream{id: streamID, conn: conn, cancel: cancel}
	p.streams[streamID] = s
	conn.wg.Add(1)
	// The stream goroutine is owned by its connection: CloseConnection and ServiceShutdown cancel
	// ctx and wait on conn.wg.
	go p.runStream(ctx, s, method, request)
	return nil
}

// CancelStream stops a stream. It is idempotent, and no event for the stream is emitted after it returns.
func (p *DaemonProxy) CancelStream(streamID string) error {
	p.mu.Lock()
	s, ok := p.streams[streamID]
	p.mu.Unlock()
	if ok {
		s.stop()
	}
	return nil
}

func (p *DaemonProxy) runStream(ctx context.Context, s *proxyStream, method string, request []byte) {
	defer s.conn.wg.Done()
	defer func() {
		p.mu.Lock()
		delete(p.streams, s.id)
		p.mu.Unlock()
		s.cancel()
	}()

	st, err := s.conn.newClient(method).CallServerStream(ctx, s.conn.newRequest(request))
	if err != nil {
		s.emitError(p.emitter, err)
		return
	}
	defer func() { _ = st.Close() }()

	for st.Receive() {
		s.emit(p.emitter, StreamEvent{Kind: streamKindMessage, Data: *st.Msg()})
	}
	if err := st.Err(); err != nil {
		s.emitError(p.emitter, err)
		return
	}
	s.emit(p.emitter, StreamEvent{Kind: streamKindEnd})
}

// streamsOf returns the running streams that belong to conns. The caller holds p.mu.
func (p *DaemonProxy) streamsOf(conns ...*proxyConn) []*proxyStream {
	var out []*proxyStream
	for _, s := range p.streams {
		if slices.Contains(conns, s.conn) {
			out = append(out, s)
		}
	}
	return out
}

func (p *DaemonProxy) lookup(connectionID string) (*proxyConn, *CallResult) {
	p.mu.Lock()
	defer p.mu.Unlock()
	conn, ok := p.conns[connectionID]
	if !ok {
		return nil, &CallResult{Code: codeNotFound, Message: fmt.Sprintf("connection %q not found", connectionID)}
	}
	return conn, nil
}

func (c *proxyConn) newClient(method string) *connect.Client[[]byte, []byte] {
	return connect.NewClient[[]byte, []byte](c.client, c.address+method, connect.WithCodec(rawCodec{}))
}

func (c *proxyConn) newRequest(body []byte) *connect.Request[[]byte] {
	req := connect.NewRequest(&body)
	req.Header().Set("Origin", proxyOrigin)
	if c.psk != "" {
		req.Header().Set(proxyAuthHeader, c.psk)
	}
	return req
}

// stop silences the given streams (an owner-initiated stop emits nothing), then cancels everything
// the connection owns and waits for its stream goroutines.
func (c *proxyConn) stop(streams []*proxyStream) {
	for _, s := range streams {
		s.silence()
	}
	c.cancel()
	c.wg.Wait()
	c.client.CloseIdleConnections()
}

func (s *proxyStream) stop() {
	s.silence()
	s.cancel()
}

// silence stops the stream from emitting any further event.
func (s *proxyStream) silence() {
	s.mu.Lock()
	s.cancelled = true
	s.mu.Unlock()
}

// emit sends one event unless the stream was cancelled. The lock makes "nothing after CancelStream
// returns" hold, and it keeps seq strictly increasing.
func (s *proxyStream) emit(emitter eventEmitter, ev StreamEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancelled {
		return
	}
	s.seq++
	ev.Seq = s.seq
	emitter.Emit(proxyStreamEvent+s.id, ev)
}

func (s *proxyStream) emitError(emitter eventEmitter, err error) {
	s.emit(emitter, StreamEvent{Kind: streamKindError, Code: connect.CodeOf(err).String(), Message: err.Error()})
}

// newConnectionID returns a random identifier for a connection.
func newConnectionID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generating connection id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

func callTimeout(timeoutMs int) (time.Duration, bool) {
	switch {
	case timeoutMs < 0:
		return 0, false
	case timeoutMs == 0:
		return defaultCallTimeout, true
	}
	d := time.Duration(timeoutMs) * time.Millisecond
	if timeoutMs > int(maxCallTimeout/time.Millisecond) {
		d = maxCallTimeout
	}
	return d, true
}

func validMethod(method string) bool {
	name, ok := strings.CutPrefix(method, proxyProcedurePath)
	if !ok {
		return false
	}
	_, known := fmeServiceProcedures[name]
	return known
}

func validateAddress(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid address: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("invalid address: scheme must be http or https")
	}
	if u.Hostname() == "" {
		return "", errors.New("invalid address: host is required")
	}
	if u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return "", errors.New("invalid address: only scheme, host and port are allowed")
	}
	return u.Scheme + "://" + u.Host, nil
}
