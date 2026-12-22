package main

// The transport with raw bytes, which the client of the SDK cannot send.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// wire is a signer that the test feeds with bytes.
type wire struct {
	t      *testing.T
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
	stderr bytes.Buffer
}

type reply struct {
	ID     int `json:"id"`
	Result *struct {
		ProtocolVersion string `json:"protocolVersion"`
		Content         []struct{ Text string }
	} `json:"result"`
	Error json.RawMessage `json:"error"`
}

func (r reply) answers(id int) bool { return r.ID == id && r.Result != nil && r.Error == nil }

func request(id int, method string, params any) map[string]any {
	message := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		message["params"] = params
	}
	return message
}

func notification(method string, params any) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
}

func progress(token string) map[string]any {
	return notification("notifications/progress", map[string]any{"progressToken": token, "progress": 1})
}

func signCall(id int, tx string, meta map[string]any) map[string]any {
	params := map[string]any{"name": "vector_signer_sign", "arguments": map[string]any{"txCbor": tx}}
	if meta != nil {
		params["_meta"] = meta
	}
	return request(id, "tools/call", params)
}

func encodeJSON(message any) string {
	data, err := json.Marshal(message)
	if err != nil {
		panic(err)
	}
	return string(data)
}

// handshake starts a signer and initializes it.
func handshake(t *testing.T, key testKey, log, version, negotiated string) *wire {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	w := &wire{t: t, cmd: command(ctx, slices.Concat(key.env, []string{"VECTOR_SIGNER_AUDIT_LOG_PATH=" + log}))}
	w.cmd.Stderr = &w.stderr
	var err error
	if w.stdin, err = w.cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	stdout, err := w.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	w.stdout = bufio.NewReader(stdout)
	if err := w.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Spaces, a tab and CR before the newline are part of a valid line.
	w.send(encodeJSON(request(1, "initialize", map[string]any{
		"protocolVersion": version, "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "wire", "version": "1"},
	})) + " \t\r\n")
	var initialized reply
	if w.read(&initialized); !initialized.answers(1) || initialized.Result.ProtocolVersion != negotiated {
		t.Fatalf("initialize %s: %+v", version, initialized)
	}
	w.send(encodeJSON(notification("notifications/initialized", map[string]any{})) + "\n")
	return w
}

// send writes bytes. A signer that refuses a frame can close the pipe first;
// the exit code and the output show what happened.
func (w *wire) send(data string) { _, _ = io.WriteString(w.stdin, data) }

// read takes the next line of stdout. Each line must be one JSON value.
func (w *wire) read(into any) {
	w.t.Helper()
	line, err := w.stdout.ReadBytes('\n')
	if err != nil {
		w.t.Fatalf("no reply: %v %q", err, line)
	}
	if err := json.Unmarshal(line, into); err != nil {
		w.t.Fatalf("stdout line: %v %q", err, line)
	}
}

// exit expects no more output and returns the exit code.
func (w *wire) exit() int {
	w.t.Helper()
	if rest, err := io.ReadAll(w.stdout); err != nil || len(rest) != 0 {
		w.t.Fatalf("more output: %q %v", rest, err)
	}
	_ = w.cmd.Wait()
	return w.cmd.ProcessState.ExitCode()
}

func TestStdioMixedBatches(t *testing.T) {
	t.Parallel()
	key := rawKey(t, 0x51)
	log := filepath.Join(t.TempDir(), "audit.json")
	const legacy = "2025-03-26"
	w := handshake(t, key, log, legacy, legacy)

	// A batch of notifications gets no reply. One call in a batch gets an array.
	// Empty lines are not frames. A line can be longer than one read buffer.
	w.send("\r\n \t\n")
	w.send(encodeJSON([]any{progress("first"), progress("second")}) + "\n")
	long := progress(strings.Repeat("p", 10_000))
	w.send(encodeJSON([]any{long, signCall(2, payment(key.address, 4_000_000), nil), progress("after")}) + "\t \n")
	var replies []reply
	if w.read(&replies); len(replies) != 1 || !replies[0].answers(2) || !strings.HasPrefix(replies[0].Result.Content[0].Text, "# Signed") {
		t.Fatalf("batch with one call: %+v", replies)
	}
	w.send(encodeJSON([]any{request(3, "ping", nil), progress("middle"), request(4, "ping", nil)}) + "\n")
	replies = nil
	if w.read(&replies); len(replies) != 2 || replies[0].ID == replies[1].ID ||
		!replies[0].answers(3) && !replies[0].answers(4) || !replies[1].answers(3) && !replies[1].answers(4) {
		t.Fatalf("batch with two calls: %+v", replies)
	}
	w.send(encodeJSON(request(5, "ping", nil)) + "\n")
	var single reply
	if w.read(&single); !single.answers(5) {
		t.Fatalf("ping: %+v", single)
	}
	w.stdin.Close()
	if code := w.exit(); code != 0 {
		t.Fatalf("exit %d: %s", code, &w.stderr)
	}
	if got := decisions(t, log); !slices.Equal(got, []string{"signed 200000"}) {
		t.Fatal(got)
	}
}

// A frame that is not acceptable ends the connection before any of its calls
// reaches the signing tool.
func TestStdioRejectsFrame(t *testing.T) {
	t.Parallel()
	key := rawKey(t, 0x51)
	sign := func(id int, meta map[string]any) map[string]any {
		return signCall(id, payment(key.address, 4_000_000), meta)
	}
	const (
		legacy = "2025-03-26"
		marker = "transport-test-invalid-frame"
	)
	batch := func(messages ...any) string { return encodeJSON(messages) + "\n" }
	whole := encodeJSON(sign(2, nil))
	for _, tc := range []struct {
		name, version, negotiated, frame string
		end                              bool // close stdin after the frame
	}{
		{"batch after 2025-06-18", "2025-06-18", "2025-06-18", batch(sign(3, nil), progress("never")), false},
		{"batch after the counteroffer of the server", "2024-01-01", "2025-11-25", batch(sign(3, nil), progress("never")), false},
		{"trailing data", legacy, legacy, whole + " " + marker + "\n", false},
		{"malformed batch member", legacy, legacy, batch(sign(2, nil), map[string]any{"jsonrpc": marker, "id": 3, "method": "ping"}), false},
		{"duplicate call IDs", legacy, legacy, batch(sign(2, nil), request(2, "ping", nil)), false},
		{"modern request in a legacy batch", legacy, legacy, batch(sign(2, map[string]any{
			"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
			"io.modelcontextprotocol/clientCapabilities": map[string]any{},
		})), false},
		{"no newline at the end of input", legacy, legacy, whole, true},
		// The first bytes are a complete call. The line reaches the limit of the SDK.
		{"line over the limit", legacy, legacy, whole + strings.Repeat(" ", mcp.DefaultMaxLineLength-len(whole)), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			log := filepath.Join(t.TempDir(), "audit.json")
			w := handshake(t, key, log, tc.version, tc.negotiated)
			w.send(encodeJSON(request(100, "ping", nil)) + "\n")
			var alive reply
			if w.read(&alive); !alive.answers(100) {
				t.Fatalf("ping: %+v", alive)
			}
			w.send(tc.frame)
			if tc.end {
				w.stdin.Close()
			}
			if code := w.exit(); code != 1 {
				t.Fatalf("exit %d: %s", code, &w.stderr)
			}
			absent(t, log)
			diagnostics := w.stderr.String()
			for _, hidden := range append(key.secrets, marker) {
				if strings.Contains(diagnostics, hidden) {
					t.Fatalf("stderr holds the rejected frame or the key:\n%s", diagnostics)
				}
			}
		})
	}
}
