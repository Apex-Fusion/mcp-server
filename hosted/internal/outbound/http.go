// Package outbound controls HTTP calls made by hosted tools and verifies
// signatures made by other parties.
package outbound

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/observe"
)

// Errors never include a URL, response, credentials or the underlying cause.
var (
	ErrMalformedURL   = errors.New("malformed outbound URL")
	ErrScheme         = errors.New("outbound URL scheme refused")
	ErrCredentials    = errors.New("credentials in an outbound URL are refused")
	ErrPrivateAddress = errors.New("private or reserved outbound address refused")
	ErrNotResolved    = errors.New("outbound host has no addresses")
	ErrRedirect       = errors.New("outbound redirect refused")
	ErrTooLarge       = errors.New("outbound response exceeds the byte limit")
	ErrNetwork        = errors.New("outbound request failed (network error)")
	ErrDNS            = fmt.Errorf("outbound name lookup failed: %w", ErrNetwork)
	ErrIncompleteBody = errors.New("outbound response could not be read in full")
	ErrTimeout        = context.DeadlineExceeded
)

// Do sends a request to an untrusted URL, without redirects. Only HTTPS to
// public addresses is allowed. limit caps the response bytes; a zero timeout
// uses the 90 s budget. An error never returns partial bytes.
func Do(ctx context.Context, method, rawURL string, headers http.Header, body []byte, limit int64, timeout time.Duration) (status int, data []byte, err error) {
	status, _, data, err = DoWithContentType(ctx, method, rawURL, headers, body, limit, timeout)
	return
}

// DoWithContentType is Do with the response Content-Type on success.
func DoWithContentType(ctx context.Context, method, rawURL string, headers http.Header, body []byte, limit int64, timeout time.Duration) (status int, contentType string, data []byte, err error) {
	return requests.fetch(ctx, false, method, rawURL, headers, body, limit, timeout)
}

// Fetch sends a request to an operator-configured HTTP(S) endpoint. Only a
// bodyless GET or HEAD can follow redirects. A cross-origin target must be
// public HTTPS and receives none of the original request headers.
func Fetch(ctx context.Context, method, rawURL string, headers http.Header, body []byte, limit int64, timeout time.Duration) (status int, data []byte, err error) {
	status, _, data, err = requests.fetch(ctx, true, method, rawURL, headers, body, limit, timeout)
	return
}

type dialFunc func(context.Context, string, string) (net.Conn, error)

type transportSet struct {
	trusted, oneShot, guarded http.RoundTripper
	lookup                    func(context.Context, string, string) ([]netip.Addr, error)
}

var dialer = net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}

var requests = newTransportSet(dialer.DialContext)

func newTransportSet(dial dialFunc) transportSet {
	return transportSet{
		trusted: transport(dial, false),
		oneShot: transport(oneShotDial(dial), true),
		guarded: transport(publicDial(dial), true),
		lookup:  net.DefaultResolver.LookupNetIP,
	}
}

func transport(dial dialFunc, singleUse bool) *http.Transport {
	return &http.Transport{
		DialContext:            dial,
		TLSHandshakeTimeout:    10 * time.Second,
		DisableKeepAlives:      singleUse,
		DisableCompression:     true, // keep the declared length before decoding gzip
		IdleConnTimeout:        90 * time.Second,
		MaxIdleConns:           100,
		MaxResponseHeaderBytes: 1 << 20,
	}
}

const maxRedirects = 20

func (t transportSet) fetch(parent context.Context, trusted bool, method, rawURL string, headers http.Header, body []byte, limit int64, timeout time.Duration) (status int, contentType string, data []byte, err error) {
	start := time.Now()
	defer func() {
		observe.Upstream(parent, start)
		switch err {
		case ErrNetwork, ErrTimeout, ErrIncompleteBody:
			observe.Fail(parent)
		}
	}()
	u, err := requestURL(rawURL, trusted)
	if err != nil {
		return 0, "", nil, err
	}
	if limit < 0 {
		return 0, "", nil, ErrTooLarge
	}
	if timeout == 0 {
		timeout = 90 * time.Second
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	if method == "" {
		method = http.MethodGet
	}
	read := method == http.MethodGet || method == http.MethodHead
	follow := trusted && read && len(body) == 0
	guarded := !trusted
	for redirects := 0; ; redirects++ {
		res, err := t.roundTrip(ctx, guarded, read, method, u, headers, body)
		if err != nil {
			return 0, "", nil, err
		}
		status := res.StatusCode
		if status < 300 || status >= 400 {
			return readResponse(ctx, res, limit)
		}
		location := res.Header.Get("Location")
		res.Body.Close()
		if !follow || redirects >= maxRedirects || !redirectStatus(status) || location == "" {
			return status, "", nil, ErrRedirect
		}
		next, err := redirectURL(u, location)
		if err != nil {
			return status, "", nil, ErrRedirect
		}
		if next.Scheme != u.Scheme || next.Host != u.Host {
			if next.Scheme != "https" {
				return status, "", nil, ErrRedirect
			}
			guarded = true
			headers = nil
		}
		u = next
	}
}

func redirectStatus(status int) bool {
	switch status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	}
	return false
}

func (t transportSet) roundTrip(ctx context.Context, guarded, read bool, method string, u *url.URL, headers http.Header, body []byte) (*http.Response, error) {
	if failure := contextFailure(ctx, nil); failure != nil {
		return nil, failure
	}
	// The URL is already parsed. Do not give Transport a body it can replay.
	req, err := http.NewRequestWithContext(ctx, method, "", nil)
	if err != nil {
		return nil, ErrNetwork
	}
	req.URL, req.Host = u, u.Host
	if len(body) != 0 {
		req.Body = io.NopCloser(bytes.NewReader(body))
		req.ContentLength = int64(len(body))
	}
	req.Close = guarded || !read
	req.Header = headers
	if method != http.MethodHead && headers.Get("Accept-Encoding") == "" && headers.Get("Range") == "" {
		req.Header = headers.Clone()
		if req.Header == nil {
			req.Header = make(http.Header, 1)
		}
		req.Header.Set("Accept-Encoding", "gzip")
	}

	tr := t.trusted
	if guarded {
		host := u.Hostname()
		addrs, err := t.publicAddresses(ctx, host)
		if err != nil {
			return nil, err
		}
		if failure := contextFailure(ctx, nil); failure != nil {
			return nil, failure
		}
		req = req.WithContext(context.WithValue(ctx, targetKey{}, dialTarget{ctx, host, addrs}))
		tr = t.guarded
	} else if !read {
		// Use a fresh connection for a write, even with an idempotency header.
		req = req.WithContext(context.WithValue(ctx, targetKey{}, dialTarget{ctx: ctx}))
		tr = t.oneShot
	}
	res, err := tr.RoundTrip(req)
	if err != nil {
		return nil, networkFailure(ctx, err)
	}
	return res, nil
}

func (t transportSet) publicAddresses(ctx context.Context, host string) ([]netip.Addr, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		if privateAddress(ip) {
			return nil, ErrPrivateAddress
		}
		return []netip.Addr{ip}, nil
	}
	addrs, err := t.lookup(ctx, "ip", host)
	if err != nil {
		return nil, networkFailure(ctx, err)
	}
	if len(addrs) == 0 {
		return nil, ErrNotResolved
	}
	for _, addr := range addrs {
		if privateAddress(addr) {
			return nil, ErrPrivateAddress
		}
	}
	return addrs, nil
}

type targetKey struct{}

type dialTarget struct {
	ctx   context.Context
	host  string
	addrs []netip.Addr
}

func oneShotDial(dial dialFunc) dialFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		target, ok := ctx.Value(targetKey{}).(dialTarget)
		if !ok {
			return nil, ErrNetwork
		}
		conn, err := dial(target.ctx, network, addr)
		return bindCallConn(target.ctx, conn, err)
	}
}

// Dial only IPs from the checked answer. The URL (and thus the Host header and
// TLS verification name) stays unchanged. Never use an environment proxy.
func publicDial(dial dialFunc) dialFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		target, ok := ctx.Value(targetKey{}).(dialTarget)
		host, port, err := net.SplitHostPort(addr)
		if !ok || err != nil || target.host != host {
			return nil, ErrNetwork
		}
		// Transport detaches the dial context. Use the call's own budget.
		for i, ip := range target.addrs {
			attempt := target.ctx
			var cancel context.CancelFunc
			last := i == len(target.addrs)-1
			if !last {
				// Leave time for another checked address to answer.
				deadline, _ := target.ctx.Deadline()
				share := time.Until(deadline) / time.Duration(len(target.addrs)-i)
				attempt, cancel = context.WithTimeout(attempt, min(2*time.Second, share))
			}
			conn, err := dial(attempt, network, net.JoinHostPort(ip.String(), port))
			if cancel != nil {
				cancel()
			}
			if err == nil || last {
				return bindCallConn(target.ctx, conn, err)
			}
			if err := target.ctx.Err(); err != nil {
				return nil, err
			}
		}
		return nil, ErrNotResolved
	}
}

// Transport can finish a detached dial after RoundTrip returns. An unpooled
// connection cannot serve another request, so close it when its call ends.
func bindCallConn(ctx context.Context, conn net.Conn, err error) (net.Conn, error) {
	if err != nil {
		return nil, err
	}
	return &callConn{
		Conn: conn,
		stop: context.AfterFunc(ctx, func() { _ = conn.Close() }),
	}, nil
}

type callConn struct {
	net.Conn
	stop func() bool
}

func (c *callConn) Close() error {
	c.stop()
	return c.Conn.Close()
}

func networkFailure(ctx context.Context, err error) error {
	if failure := contextFailure(ctx, err); failure != nil {
		return failure
	}
	var dns *net.DNSError
	if errors.As(err, &dns) && (dns.IsNotFound || dns.IsTemporary) {
		if !dns.IsNotFound {
			observe.Fail(ctx)
		}
		return ErrDNS
	}
	return ErrNetwork
}

func contextFailure(ctx context.Context, err error) error {
	switch ctx.Err() {
	case context.Canceled:
		return context.Canceled
	case context.DeadlineExceeded:
		return ErrTimeout
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return ErrTimeout
	}
	return nil
}

func readResponse(ctx context.Context, res *http.Response, limit int64) (int, string, []byte, error) {
	defer res.Body.Close()
	status := res.StatusCode
	if status < 200 {
		return status, "", nil, ErrNetwork
	}
	if res.ContentLength > limit {
		return status, "", nil, ErrTooLarge
	}
	mediaType := res.Header.Get("Content-Type")
	if res.Body == http.NoBody {
		return status, mediaType, nil, nil
	}
	var decoder io.ReadCloser
	var err error
	switch strings.ToLower(res.Header.Get("Content-Encoding")) {
	case "", "identity":
	case "gzip", "x-gzip":
		decoder, err = gzip.NewReader(res.Body)
	case "deflate":
		decoder, err = zlib.NewReader(res.Body)
	default:
		return status, "", nil, ErrIncompleteBody
	}
	if err != nil {
		return status, "", nil, bodyFailure(ctx, err)
	}
	var reader io.Reader = res.Body
	if decoder != nil {
		defer decoder.Close()
		reader = decoder
	}
	data, err := readAtMost(reader, limit)
	if err != nil {
		return status, "", nil, bodyFailure(ctx, err)
	}
	return status, mediaType, data, nil
}

func bodyFailure(ctx context.Context, err error) error {
	if err == ErrTooLarge {
		return ErrTooLarge
	}
	if failure := contextFailure(ctx, err); failure != nil {
		return failure
	}
	return ErrIncompleteBody
}

// Stop at the first byte past the cap without keeping that byte in the result.
func readAtMost(body io.Reader, limit int64) ([]byte, error) {
	r := &io.LimitedReader{R: body, N: limit}
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	if r.N == 0 {
		var probe [1]byte
		if _, err := io.ReadFull(body, probe[:]); err != io.EOF {
			if err == nil {
				err = ErrTooLarge
			}
			return nil, err
		}
	}
	return data, nil
}
