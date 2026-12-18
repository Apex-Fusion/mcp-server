package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
)

// KoiosFailure formats a provider failure for callers of the Koios list and
// tip endpoints. Wallet and reward reads use the service-error format instead.
func KoiosFailure(route string, err error) string {
	route, _, _ = strings.Cut(strings.TrimLeft(route, "/"), "?")
	op := "Koios " + route
	var status *HTTPStatusError
	if errors.As(err, &status) {
		return fmt.Sprintf("%s answered %d", op, status.StatusCode)
	}
	var tooLarge *responseSizeError
	if errors.As(err, &tooLarge) {
		return fmt.Sprintf("%s: the answer is over the %d byte limit", op, tooLarge.limit)
	}
	var req *requestError
	if errors.As(err, &req) {
		switch req.reason {
		case "null response":
			return koiosWrongShape(route, op)
		case "invalid response":
			var shape *json.UnmarshalTypeError
			if errors.As(err, &shape) && shape.Field == "" && shape.Type.Kind() == reflect.Slice {
				return koiosWrongShape(route, op)
			}
			return op + ": response was not valid JSON"
		case "could not read response":
			var timeout interface{ Timeout() bool }
			if route != "tip" && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
				errors.As(err, &timeout) && timeout.Timeout()) {
				if read, ok := req.cause.(*responseReadError); ok && read.koiosCapped {
					return fmt.Sprintf("%s: indexer list read timed out after %d bytes", op, read.bytesRead)
				}
				return op + ": the answer timed out before it was read in full"
			}
			return op + ": response was not valid JSON"
		}
	}
	return "Koios request failed (network error or timeout)"
}

func koiosWrongShape(route, op string) string {
	if route == "tip" {
		return op + ": the answer has no block height"
	}
	return op + ": Koios returned a non-list response"
}
