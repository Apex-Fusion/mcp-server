// Package stdio adapts newline-delimited JSON-RPC to the MCP SDK.
package stdio

import (
	"bufio"
	"context"
	"io"
	"os"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// New returns the signer's server transport. The SDK handles MCP methods,
// negotiation and cancellation notifications; the adapter only handles frames.
func New() mcp.Transport { return transport{} }

type transport struct{}

func (transport) Connect(ctx context.Context) (mcp.Connection, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lifetime, cancel := context.WithCancelCause(ctx)
	c := &connection{
		lifetime: lifetime,
		cancel:   cancel,
		in:       os.Stdin,
		out:      os.Stdout,
		incoming: make(chan frame),
		outgoing: make(chan writeRequest),
	}
	// Not all platforms can interrupt an inherited descriptor's I/O. Use one
	// reader and one writer so Close and context cancellation can release
	// SDK callers without waiting for a blocked file operation.
	go c.readFrames()
	go c.writeFrames()
	return c, nil
}

type connection struct {
	lifetime  context.Context
	cancel    context.CancelCauseFunc
	in, out   *os.File
	incoming  chan frame
	outgoing  chan writeRequest
	closeOnce sync.Once

	// The SDK serializes calls to Read. Writes can be concurrent with reads.
	queue  []jsonrpc.Message
	mu     sync.Mutex
	legacy bool
	calls  map[jsonrpc.ID]pendingCall
}

func (c *connection) SessionID() string { return "" }

func (c *connection) Close() error {
	c.closeOnce.Do(func() {
		c.cancel(io.EOF)
		_ = c.in.Close()
		_ = c.out.Close()
	})
	return nil
}

func (c *connection) status(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.closedError()
}

func (c *connection) closedError() error {
	err := c.lifetime.Err()
	if err != nil && context.Cause(c.lifetime) == io.EOF {
		return io.EOF
	}
	return err
}

func (c *connection) Read(ctx context.Context) (jsonrpc.Message, error) {
	if err := c.status(ctx); err != nil {
		return nil, err
	}
	if len(c.queue) == 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-c.lifetime.Done():
			return nil, c.closedError()
		case f, ok := <-c.incoming:
			if !ok {
				return nil, io.EOF
			}
			if f.err != nil {
				return nil, f.err
			}
			if err := c.status(ctx); err != nil {
				return nil, err
			}
			if err := c.track(f); err != nil {
				return nil, err
			}
			if f.batch == nil {
				return f.single, nil
			}
			c.queue = f.batch
		}
	}
	msg := c.queue[0]
	c.queue[0] = nil
	c.queue = c.queue[1:]
	if len(c.queue) == 0 {
		c.queue = nil
	}
	return msg, nil
}

func (c *connection) readFrames() {
	defer close(c.incoming)
	r := bufio.NewReader(c.in)
	for {
		f := readFrame(r)
		select {
		case <-c.lifetime.Done():
			return
		case c.incoming <- f:
		}
		if f.err != nil {
			return
		}
	}
}

type writeRequest struct {
	line []byte
	done chan error
}

func (c *connection) Write(ctx context.Context, msg jsonrpc.Message) error {
	if err := c.status(ctx); err != nil {
		return err
	}
	line, err := c.encode(msg)
	if err != nil || line == nil {
		return err
	}
	w := writeRequest{line: append(line, '\n'), done: make(chan error, 1)}
	select {
	case c.outgoing <- w:
	case <-ctx.Done():
		_ = c.Close()
		return ctx.Err()
	case <-c.lifetime.Done():
		return c.closedError()
	}
	select {
	case err := <-w.done:
		if err != nil {
			_ = c.Close()
		}
		return err
	case <-ctx.Done():
		// An interrupted write can have sent part of a frame.
		_ = c.Close()
		return ctx.Err()
	case <-c.lifetime.Done():
		return c.closedError()
	}
}

func (c *connection) writeFrames() {
	for {
		select {
		case <-c.lifetime.Done():
			return
		case w := <-c.outgoing:
			if n, err := c.out.Write(w.line); err != nil || n != len(w.line) {
				w.done <- errWrite
				return
			}
			w.done <- nil
		}
	}
}
