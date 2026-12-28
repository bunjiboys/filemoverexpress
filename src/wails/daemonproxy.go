package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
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

	defaultCallTimeout = 30 * time.Second
	maxCallTimeout     = 10 * time.Minute

	codeInvalidArgument = "invalid_argument"
	codeNotFound        = "not_found"

	// daemonStreamName is the Wails stream that carries server-streaming RPCs to the page.
	daemonStreamName = "fme-daemon-stream"

	streamKindMessage = "message"
	streamKindEnd     = "end"
	streamKindError   = "error"
)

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

	// StreamRequest is the first frame the page sends on a daemon stream.
	StreamRequest struct {
		ConnectionID string `json:"connectionID"`
		Method       string `json:"method"`
		Request      []byte `json:"request"`
	}

	// StreamFrame is a frame Go sends on a daemon stream. "end" or "error" is the last frame.
	StreamFrame struct {
		Kind    string `json:"kind"`
		Data    []byte `json:"data,omitempty"`
		Code    string `json:"code,omitempty"`
		Message string `json:"message,omitempty"`
	}

	// streamConn is the part of a Wails StreamConn the proxy uses.
	streamConn interface {
		Receive() ([]byte, error)
		Send(data []byte) error
		Context() context.Context
		Close() error
	}

	// proxyClock supplies timers so tests can control time.
	proxyClock interface {
		NewTimer(d time.Duration) (<-chan time.Time, func())
	}

	// DaemonProxy is the bound service that owns the connections to daemons. A daemon stream belongs
	// to its connection: CloseConnection and ServiceShutdown cancel it and wait for its handler.
	DaemonProxy struct {
		clock      proxyClock
		httpClient func() *http.Client

		mu    sync.Mutex
		conns map[string]*proxyConn
	}

	proxyConn struct {
		address string
		psk     string
		client  *http.Client
		ctx     context.Context
		cancel  context.CancelFunc
		wg      sync.WaitGroup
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

// NewDaemonProxy creates the service that is registered with Wails.
func NewDaemonProxy() *DaemonProxy {
	return buildDaemonProxy(realClock{}, func() *http.Client { return &http.Client{} })
}

func buildDaemonProxy(clock proxyClock, httpClient func() *http.Client) *DaemonProxy {
	return &DaemonProxy{
		clock:      clock,
		httpClient: httpClient,
		conns:      map[string]*proxyConn{},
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
	p.mu.Unlock()

	for _, c := range conns {
		c.stop()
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
	p.mu.Unlock()
	if !ok {
		return fmt.Errorf("connection %q not found", connectionID)
	}
	conn.stop()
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

// serveStream serves one page connection to the daemon stream; see registerDaemonStream.
func (p *DaemonProxy) serveStream(c streamConn) {
	defer func() { _ = c.Close() }()

	first, err := c.Receive()
	if err != nil {
		return
	}
	var req StreamRequest
	if err := json.Unmarshal(first, &req); err != nil {
		sendFrame(c, requestError(codeInvalidArgument, "invalid stream request"))
		return
	}
	if !validMethod(req.Method) {
		sendFrame(c, requestError(codeInvalidArgument, fmt.Sprintf("method %q is not allowed", req.Method)))
		return
	}

	conn := p.joinStream(req.ConnectionID)
	if conn == nil {
		sendFrame(c, requestError(codeNotFound, fmt.Sprintf("connection %q not found", req.ConnectionID)))
		return
	}
	defer conn.wg.Done()

	// The daemon stream ends when the page goes away or when the connection is closed.
	ctx, cancel := context.WithCancel(conn.ctx)
	defer cancel()
	stopAfter := context.AfterFunc(c.Context(), cancel)
	defer stopAfter()

	frame := forward(ctx, c, conn, req)
	// Nothing is sent once the page or the connection's owner stopped the stream.
	if c.Context().Err() != nil || conn.ctx.Err() != nil {
		return
	}
	sendFrame(c, frame)
}

// joinStream finds the connection and registers a stream on it while p.mu is held, so a concurrent
// CloseConnection either sees the stream and waits for it, or the stream never starts.
func (p *DaemonProxy) joinStream(connectionID string) *proxyConn {
	p.mu.Lock()
	defer p.mu.Unlock()
	conn, ok := p.conns[connectionID]
	if !ok {
		return nil
	}
	conn.wg.Add(1)
	return conn
}

// forward runs the daemon stream, sends each message on c, and returns the terminal frame.
func forward(ctx context.Context, c streamConn, conn *proxyConn, req StreamRequest) StreamFrame {
	st, err := conn.newClient(req.Method).CallServerStream(ctx, conn.newRequest(req.Request))
	if err != nil {
		return errorFrame(err)
	}
	defer func() { _ = st.Close() }()

	for st.Receive() {
		if !sendFrame(c, StreamFrame{Kind: streamKindMessage, Data: *st.Msg()}) {
			// The page is gone; HandleStream sends nothing more.
			return StreamFrame{}
		}
	}
	if err := st.Err(); err != nil {
		return errorFrame(err)
	}
	return StreamFrame{Kind: streamKindEnd}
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

// stop cancels everything the connection owns and waits for its stream handlers to return.
func (c *proxyConn) stop() {
	c.cancel()
	c.wg.Wait()
	c.client.CloseIdleConnections()
}

// sendFrame marshals and sends one frame. It reports false when the page can no longer receive.
func sendFrame(c streamConn, frame StreamFrame) bool {
	data, err := json.Marshal(frame)
	if err != nil {
		return false
	}
	return c.Send(data) == nil
}

func requestError(code, message string) StreamFrame {
	return StreamFrame{Kind: streamKindError, Code: code, Message: message}
}

func errorFrame(err error) StreamFrame {
	return StreamFrame{Kind: streamKindError, Code: connect.CodeOf(err).String(), Message: err.Error()}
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
