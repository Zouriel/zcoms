package viber

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"sync"
	"time"
)

// doTimeout bounds one request/reply exchange. The desktop expects a reply to
// every request op; a reply that never arrives means the session is wedged.
const doTimeout = 30 * time.Second

// Client is one RCS session: a single TCP connection to the gateway with
// request/reply correlation by seq and server-push dispatch to registered
// handlers. The Transport owns the session lifecycle (dial → handshake → QR
// pairing when needed → steady state); the Client only moves frames.
type Client struct {
	gateway string

	// dial is overridable for tests.
	dial func(ctx context.Context, network, addr string) (net.Conn, error)

	wmu sync.Mutex // serializes frame writes on the one connection

	mu       sync.Mutex
	conn     net.Conn
	seq      uint32
	pending  map[uint32]chan *Frame
	handlers map[string][]func(*Frame)
}

// NewClient returns a client aimed at gateway ("host:port").
func NewClient(gateway string) *Client {
	return &Client{
		gateway:  gateway,
		dial:     (&net.Dialer{Timeout: 15 * time.Second}).DialContext,
		pending:  map[uint32]chan *Frame{},
		handlers: map[string][]func(*Frame){},
	}
}

// Dial connects and starts the frame read loop. Fails if the session is
// already connected.
func (c *Client) Dial(ctx context.Context) error {
	c.mu.Lock()
	if c.conn != nil {
		c.mu.Unlock()
		return fmt.Errorf("viber: already connected")
	}
	c.mu.Unlock()

	conn, err := c.dial(ctx, "tcp", c.gateway)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.conn = conn
	c.mu.Unlock()
	go c.readLoop(conn)
	return nil
}

// Connected reports whether the session socket is live.
func (c *Client) Connected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn != nil
}

// On registers a handler for a server-push op (QrCodeUrl, PairSuccess,
// MessageReceived, …). Handlers run on the read-loop goroutine; keep them
// short and non-blocking.
func (c *Client) On(op string, fn func(*Frame)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.handlers[op] = append(c.handlers[op], fn)
}

// Do sends a request frame and waits for the correlated reply (reply_to ==
// seq), or fails when the deadline (30s, or ctx's own) passes first.
func (c *Client) Do(ctx context.Context, op string, payload any) (*Frame, error) {
	c.mu.Lock()
	conn := c.conn
	if conn == nil {
		c.mu.Unlock()
		return nil, fmt.Errorf("viber: not connected")
	}
	c.seq++
	seq := c.seq
	ch := make(chan *Frame, 1)
	c.pending[seq] = ch
	c.mu.Unlock()

	var body json.RawMessage
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			c.forget(seq)
			return nil, fmt.Errorf("viber: %s payload: %w", op, err)
		}
		body = b
	}
	wire, err := EncodeFrame(&Frame{Op: op, Seq: seq, Payload: body})
	if err != nil {
		c.forget(seq)
		return nil, err
	}
	c.wmu.Lock()
	_, err = conn.Write(wire)
	c.wmu.Unlock()
	if err != nil {
		c.forget(seq)
		return nil, err
	}

	wait := ctx
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		wait, cancel = context.WithTimeout(ctx, doTimeout)
		defer cancel()
	}
	select {
	case f, ok := <-ch:
		if !ok {
			return nil, fmt.Errorf("viber: %s: connection closed waiting for reply", op)
		}
		return f, nil
	case <-wait.Done():
		c.forget(seq)
		return nil, fmt.Errorf("viber: %s: no reply within %s", op, wait)
	}
}

// Close tears the session down, waking any waiting Do callers.
func (c *Client) Close() error {
	c.mu.Lock()
	conn, pending := c.conn, c.pending
	c.conn = nil
	c.pending = map[uint32]chan *Frame{}
	c.mu.Unlock()
	if conn != nil {
		conn.Close()
	}
	for _, ch := range pending {
		close(ch)
	}
	return nil
}

func (c *Client) forget(seq uint32) {
	c.mu.Lock()
	delete(c.pending, seq)
	c.mu.Unlock()
}

// readLoop reads frames until the connection drops, then routes replies to
// waiting Do callers and pushes to registered handlers. Teardown wakes every
// outstanding waiter so a dead socket never leaves a send hanging.
func (c *Client) readLoop(conn net.Conn) {
	defer func() {
		c.mu.Lock()
		pending := c.pending
		c.pending = map[uint32]chan *Frame{}
		c.conn = nil
		c.mu.Unlock()
		for _, ch := range pending {
			close(ch)
		}
	}()

	r := bufio.NewReader(conn)
	for {
		f, err := DecodeFrame(r)
		if err != nil {
			return // connection ended or a frame was corrupt: teardown handles the rest
		}
		if f.ReplyTo > 0 {
			c.mu.Lock()
			ch, ok := c.pending[f.ReplyTo]
			delete(c.pending, f.ReplyTo)
			c.mu.Unlock()
			if ok {
				ch <- f
			}
			continue
		}
		c.mu.Lock()
		handlers := c.handlers[f.Op]
		c.mu.Unlock()
		for _, fn := range handlers {
			fn(f)
		}
	}
}
