package server

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

type settings struct {
	tokens map[string]string
	rate   int
	cap    int
	idle   time.Duration
	sweep  time.Duration
}

func loadSettings(lookupEnv func(string) (string, bool)) (settings, error) {
	raw, _ := lookupEnv("MCP_AUTH_TOKENS")
	tokens, err := parseTokens(raw)
	if err != nil {
		return settings{}, err
	}
	const maxSafeInteger = 1<<53 - 1
	const maxDurationMS = math.MaxInt64 / int64(time.Millisecond)
	rate, err := intEnv(lookupEnv, "VECTOR_RATE_LIMIT_PER_MINUTE", 60, 1, maxSafeInteger)
	if err != nil {
		return settings{}, err
	}
	cap, err := intEnv(lookupEnv, "VECTOR_MCP_MAX_SESSIONS_PER_IDENTITY", 32, 1, maxSafeInteger)
	if err != nil {
		return settings{}, err
	}
	idle, err := intEnv(lookupEnv, "VECTOR_MCP_SESSION_IDLE_MS", 600_000, 100, maxDurationMS)
	if err != nil {
		return settings{}, err
	}
	sweep, err := intEnv(lookupEnv, "VECTOR_MCP_SESSION_SWEEP_MS", 60_000, 100, maxDurationMS)
	if err != nil {
		return settings{}, err
	}
	return settings{tokens, int(rate), int(cap), time.Duration(idle) * time.Millisecond, time.Duration(sweep) * time.Millisecond}, nil
}

func intEnv(lookupEnv func(string) (string, bool), name string, fallback, min, max int64) (int64, error) {
	raw, ok := lookupEnv(name)
	if !ok {
		return fallback, nil
	}
	value := strings.TrimFunc(raw, jsSpace)
	// Match Number() for decimal, scientific and base-prefixed integers.
	var n float64
	var err error
	lower := strings.ToLower(value)
	switch {
	case strings.ContainsAny(lower, "_p"):
		err = strconv.ErrSyntax
	case strings.HasPrefix(lower, "0x"), strings.HasPrefix(lower, "0o"), strings.HasPrefix(lower, "0b"):
		var u uint64
		u, err = strconv.ParseUint(value, 0, 64)
		n = float64(u)
	default:
		n, err = strconv.ParseFloat(value, 64)
	}
	if err != nil || n != math.Trunc(n) || n < float64(min) || n > float64(max) {
		return 0, fmt.Errorf("%s must be an integer >= %d, got %q.", name, min, raw)
	}
	return int64(n), nil
}

func jsSpace(r rune) bool {
	return r == '\ufeff' || (r != '\u0085' && unicode.IsSpace(r))
}

func parseTokens(raw string) (map[string]string, error) {
	raw = strings.TrimFunc(raw, jsSpace)
	if raw == "" {
		return nil, nil
	}
	tokens := make(map[string]string)
	for entry := range strings.SplitSeq(raw, ",") {
		entry = strings.TrimFunc(entry, jsSpace)
		if entry == "" {
			continue
		}
		label, token, ok := strings.Cut(entry, ":")
		if !ok {
			label, token = "", entry
		}
		label, token = strings.TrimFunc(label, jsSpace), strings.TrimFunc(token, jsSpace)
		switch {
		case token == "":
			return nil, errors.New(`MCP_AUTH_TOKENS contains an entry with an empty token. Use "label:token" or a bare token.`)
		case strings.ContainsFunc(token, jsSpace):
			return nil, errors.New("MCP_AUTH_TOKENS contains a token with embedded whitespace, which can never be presented in an Authorization header. Remove the whitespace from the token value.")
		case tokens[token] != "":
			return nil, errors.New("MCP_AUTH_TOKENS contains a duplicate token.")
		}
		if label == "" {
			sum := sha256.Sum256([]byte(token))
			label = fmt.Sprintf("client-%x", sum[:4])
		}
		tokens[token] = label
	}
	if len(tokens) == 0 {
		return nil, errors.New(`MCP_AUTH_TOKENS is set but contains no usable tokens (only empty/blank entries after parsing). Leave it unset to disable auth, or provide at least one "label:token" or bare token.`)
	}
	return tokens, nil
}

func (s settings) identity(r *http.Request) (identity, refusal string) {
	if s.tokens == nil {
		return "anon:" + clientIP(r), ""
	}
	header := r.Header.Get("Authorization")
	if header == "" {
		return "", "Missing Authorization header. Expected: Authorization: Bearer <token>"
	}
	scheme, token, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" || strings.ContainsFunc(token, jsSpace) {
		return "", "Malformed Authorization header. Expected: Authorization: Bearer <token>"
	}
	if identity = s.tokens[token]; identity == "" {
		return "", "Unrecognised bearer token."
	}
	return identity, ""
}

var (
	bracketedIP = regexp.MustCompile(`^\[(.+)\](?::\d+)?$`)
	ipv4Port    = regexp.MustCompile(`^(\d{1,3}(?:\.\d{1,3}){3}):\d+$`)
)

func clientIP(r *http.Request) string {
	// The one trusted proxy appends the true peer. Do not use entries to its left.
	if values := r.Header.Values("X-Forwarded-For"); len(values) != 0 {
		last := values[len(values)-1]
		ip := strings.TrimFunc(last[strings.LastIndexByte(last, ',')+1:], jsSpace)
		if ip != "" {
			if ip[0] == '[' {
				if parts := bracketedIP.FindStringSubmatch(ip); parts != nil {
					ip = parts[1]
				}
			} else if strings.Count(ip, ":") == 1 {
				if parts := ipv4Port.FindStringSubmatch(ip); parts != nil {
					ip = parts[1]
				}
			}
			return stripMappedPrefix(ip)
		}
	}
	if ip, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return stripMappedPrefix(ip)
	}
	if r.RemoteAddr != "" {
		return stripMappedPrefix(r.RemoteAddr)
	}
	return "unknown"
}

func stripMappedPrefix(ip string) string {
	const prefix = "::ffff:"
	if len(ip) >= len(prefix) && strings.EqualFold(ip[:len(prefix)], prefix) {
		return ip[len(prefix):]
	}
	return ip
}
