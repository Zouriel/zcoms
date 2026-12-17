package viber

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"
)

// startFakeGateway runs a minimal RCS server: every request frame gets a
// reply echoing the payload with ReplyTo set to the request's seq; a "Ping"
// additionally gets a MessageReceived push. It returns the address and a
// cleanup func.
func startFakeGateway(t *testing.T) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				r := bufio.NewReader(conn)
				for {
					f, err := DecodeFrame(r)
					if err != nil {
						conn.Close()
						return
					}
					if f.Seq == 0 && f.ReplyTo == 0 {
						continue // a push from the client side (none today)
					}
					reply := &Frame{Op: "Echo", ReplyTo: f.Seq, Status: 0, Payload: f.Payload}
					wire, _ := EncodeFrame(reply)
					if _, err := conn.Write(wire); err != nil {
						conn.Close()
						return
					}
					if f.Op == "Ping" {
						push, _ := EncodeFrame(&Frame{Op: OpMessageReceived,
							Payload: json.RawMessage(`{"chat":"9607988692","text":"pushed","sender":{"name":"Shanna"}}`)})
						if _, err := conn.Write(push); err != nil {
							conn.Close()
							return
						}
					}
				}
			}(conn)
		}
	}()
	return ln.Addr().String(), func() { ln.Close() }
}

func TestClientRequestReply(t *testing.T) {
	addr, done := startFakeGateway(t)
	defer done()

	c := NewClient(addr)
	if err := c.Dial(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	pushed := make(chan *Frame, 1)
	c.On(OpMessageReceived, func(f *Frame) { pushed <- f })

	reply, err := c.Do(context.Background(), "Ping", map[string]any{"hello": 1})
	if err != nil {
		t.Fatal(err)
	}
	if reply.ReplyTo == 0 {
		t.Fatalf("reply lacks seq correlation: %+v", reply)
	}
	var echo map[string]any
	if err := json.Unmarshal(reply.Payload, &echo); err != nil {
		t.Fatal(err)
	}
	if echo["hello"] != float64(1) {
		t.Fatalf("payload not echoed: %v", echo)
	}

	// The Ping push must have been dispatched to the registered handler.
	select {
	case f := <-pushed:
		if f.Op != OpMessageReceived {
			t.Fatalf("push op = %q", f.Op)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("push never arrived")
	}
}

func TestClientCloseWakesWaiters(t *testing.T) {
	// A silent server: it accepts and reads but never replies, so Do would
	// hang until its deadline — close mid-flight and check the waiter wakes
	// with an error instead.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		buf := make([]byte, 4096)
		for {
			if _, err := conn.Read(buf); err != nil {
				conn.Close()
				return
			}
		}
	}()

	c := NewClient(ln.Addr().String())
	if err := c.Dial(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !c.Connected() {
		t.Fatal("Connected() false right after Dial")
	}
	errCh := make(chan error, 1)
	go func() {
		_, err := c.Do(context.Background(), "Slow", map[string]any{})
		errCh <- err
	}()
	time.Sleep(50 * time.Millisecond)
	c.Close()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("Close did not wake the waiter with an error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiter never woke after Close")
	}
	if c.Connected() {
		t.Fatal("Connected() true after Close")
	}
}
