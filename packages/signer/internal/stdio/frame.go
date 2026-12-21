package stdio

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var (
	errFrame     = errors.New("invalid MCP stdio frame")
	errFrameSize = errors.New("MCP stdio frame exceeds the line limit")
	errRead      = errors.New("could not read MCP stdio")
	errWrite     = errors.New("could not write MCP stdio")
	errEncode    = errors.New("could not encode MCP stdio response")
)

type frame struct {
	single jsonrpc.Message
	batch  []jsonrpc.Message
	err    error
}

func readFrame(r *bufio.Reader) frame {
	for {
		line, err := readLine(r)
		if err != nil {
			return frame{err: err}
		}
		line = bytes.Trim(bytes.TrimSuffix(line, []byte{'\r'}), " \t")
		if len(line) == 0 {
			continue
		}
		return decodeFrame(line)
	}
}

// Require the full line, even if an earlier prefix is a valid JSON object.
// The SDK's stream decoder checks only the first trailing byte.
func readLine(r *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		part, err := r.ReadSlice('\n')
		size := len(line) + len(part)
		if size > mcp.DefaultMaxLineLength || (size == mcp.DefaultMaxLineLength && err == bufio.ErrBufferFull) {
			return nil, errFrameSize
		}
		switch err {
		case nil:
			part = part[:len(part)-1]
			if line == nil {
				return part, nil
			}
			return append(line, part...), nil
		case bufio.ErrBufferFull:
			line = append(line, part...)
		case io.EOF:
			if size != 0 {
				return nil, errFrame
			}
			return nil, io.EOF
		default:
			return nil, errRead
		}
	}
}

func decodeFrame(line []byte) frame {
	if bytes.IndexByte(line, '\r') >= 0 || !utf8.Valid(line) {
		return frame{err: errFrame}
	}
	if line[0] != '[' {
		// DecodeMessage alone accepts a valid prefix followed by other data.
		if !json.Valid(line) {
			return frame{err: errFrame}
		}
		msg, err := decodeMessage(line)
		if err != nil {
			return frame{err: err}
		}
		return frame{single: msg}
	}
	var parts []json.RawMessage
	if err := json.Unmarshal(line, &parts); err != nil || len(parts) == 0 {
		return frame{err: errFrame}
	}
	batch := make([]jsonrpc.Message, len(parts))
	for i, part := range parts {
		msg, err := decodeMessage(part)
		if err != nil {
			return frame{err: err}
		}
		if req, ok := msg.(*jsonrpc.Request); ok && req.IsCall() && !batchable(req) {
			return frame{err: errBatchVersion}
		}
		batch[i] = msg
	}
	return frame{batch: batch}
}

func decodeMessage(data []byte) (jsonrpc.Message, error) {
	msg, err := jsonrpc.DecodeMessage(data)
	if err != nil {
		return nil, errFrame
	}
	if reply, ok := msg.(*jsonrpc.Response); ok && (len(reply.Result) != 0) == (reply.Error != nil) {
		return nil, errFrame
	}
	return msg, nil
}
