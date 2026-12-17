package outbound

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"
)

type tripFunc func(*http.Request) (*http.Response, error)

func (f tripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type trackedBody struct {
	io.Reader
	read   int
	closed bool
}

func (b *trackedBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	b.read += n
	return n, err
}

func (b *trackedBody) Close() error { b.closed = true; return nil }

type readFunc func([]byte) (int, error)

func (f readFunc) Read(p []byte) (int, error) { return f(p) }

func answer(status int, declared int64, body io.ReadCloser, headers http.Header) *http.Response {
	return &http.Response{StatusCode: status, Header: headers, ContentLength: declared, Body: body}
}

func TestGuardedAddresses(t *testing.T) {
	const endpoint = "https://private-url.example/secret-path"
	v4, v6, private := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("2001:db8::1"), netip.MustParseAddr("64:ff9b::a00:1")
	for _, tc := range []struct {
		name string
		ips  []netip.Addr
		err  error
		want error
	}{
		{name: "public", ips: []netip.Addr{v6, v4}},
		{name: "one private answer", ips: []netip.Addr{v4, private}, want: ErrPrivateAddress},
		{name: "no addresses", want: ErrNotResolved},
		{name: "resolver failure", err: &net.DNSError{Err: "secret-resolver-error", Name: "private-url.example", IsNotFound: true}, want: ErrDNS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var deadline time.Time
			n := transportSet{
				lookup: func(ctx context.Context, _, host string) ([]netip.Addr, error) {
					var ok bool
					if deadline, ok = ctx.Deadline(); !ok || host != "private-url.example" {
						t.Fatalf("lookup budget or host missing: %v, %s", deadline, host)
					}
					return tc.ips, tc.err
				},
				guarded: tripFunc(func(req *http.Request) (*http.Response, error) {
					if tc.want != nil {
						t.Fatal("request reached transport after address refusal")
					}
					if got, _ := req.Context().Deadline(); !got.Equal(deadline) {
						t.Fatalf("lookup and request have different deadlines: %v != %v", got, deadline)
					}
					if req.Host != "private-url.example" {
						t.Fatalf("TLS/HTTP host changed to %q", req.Host)
					}
					sent, err := io.ReadAll(req.Body)
					if err != nil || req.Method != "POST" || string(sent) != "request document" {
						t.Fatal("method or body did not reach the guarded request intact")
					}
					var dialed []string
					dial := publicDial(func(_ context.Context, _, addr string) (net.Conn, error) {
						dialed = append(dialed, addr)
						return nil, io.EOF
					})
					_, _ = dial(context.WithoutCancel(req.Context()), "tcp", "private-url.example:443")
					if strings.Join(dialed, ",") != "[2001:db8::1]:443,192.0.2.1:443" {
						t.Fatalf("dial did not use checked addresses: %v", dialed)
					}
					return answer(http.StatusNoContent, 0, http.NoBody, nil), nil
				}),
			}
			status, _, body, err := n.fetch(context.Background(), false, http.MethodPost, endpoint, nil, []byte("request document"), 10, time.Minute)
			if !errors.Is(err, tc.want) || err != nil && (strings.Contains(err.Error(), "private-url") || strings.Contains(err.Error(), "secret-")) {
				t.Fatalf("unexpected or unsafe error: %v", err)
			}
			if tc.want == nil && (status != http.StatusNoContent || len(body) != 0) {
				t.Fatalf("unexpected response: %d %q", status, body)
			}
		})
	}
}

func TestReadResponseLimits(t *testing.T) {
	var compressed bytes.Buffer
	zip := gzip.NewWriter(&compressed)
	_, _ = io.WriteString(zip, strings.Repeat("x", 200))
	if err := zip.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, body, encoding string
		limit, declared      int64
		wantRead             int
		want                 error
	}{
		{name: "at limit", body: "$\xff€", limit: 5, declared: 5, wantRead: 5},
		{name: "declared over", body: "secret-response", limit: 2, declared: 15, want: ErrTooLarge},
		{name: "streamed over", body: "secret-response", limit: 2, declared: -1, wantRead: 3, want: ErrTooLarge},
		{name: "gzip declared over", body: compressed.String(), encoding: "gzip", limit: 2, declared: int64(compressed.Len()), want: ErrTooLarge},
		{name: "gzip expands over", body: compressed.String(), encoding: "gzip", limit: 32, declared: int64(compressed.Len()), wantRead: compressed.Len(), want: ErrTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &trackedBody{Reader: strings.NewReader(tc.body)}
			res := answer(422, tc.declared, body, http.Header{"Content-Type": {"application/octet-stream"}, "Content-Encoding": {tc.encoding}})
			status, media, data, err := readResponse(context.Background(), res, tc.limit)
			if status != 422 || !errors.Is(err, tc.want) || body.read != tc.wantRead || !body.closed {
				t.Fatalf("status %d, error %v, read %d, closed %t", status, err, body.read, body.closed)
			}
			if tc.want == nil && (media != "application/octet-stream" || string(data) != tc.body) {
				t.Fatalf("media %q, body %q", media, data)
			}
			if err != nil && (data != nil || media != "" || strings.Contains(err.Error(), "secret")) {
				t.Fatal("response data escaped an error")
			}
		})
	}
}

func TestRedirectPolicy(t *testing.T) {
	const origin = "https://operator.example/root/index"
	for _, tc := range []struct {
		name, method, location, wantPath string
		trusted                          bool
		want                             error
	}{
		{name: "untrusted", method: "GET", location: "/next", want: ErrRedirect},
		{name: "write", method: "POST", location: "/next", trusted: true, want: ErrRedirect},
		{name: "malformed location", method: "GET", location: "https://origin.example/%secret/../next", trusted: true, want: ErrRedirect},
		{name: "downgrade", method: "GET", location: "http://operator.example/next", trusted: true, want: ErrRedirect},
		{name: "cross-origin private", method: "GET", location: "https://127.0.0.1/next", trusted: true, want: ErrPrivateAddress},
		{name: "same-origin read", method: "GET", location: "/next", trusted: true},
		{name: "relative path with mixed dot segments", method: "GET", location: "a/b/%2E%2e/..//a%2Fb", wantPath: "/root//a%2Fb", trusted: true},
		{name: "cross-origin read", method: "GET", location: "https://public.example/next", trusted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			redirectBody := &trackedBody{Reader: strings.NewReader("secret-response")}
			secret := http.Header{"Authorization": {"secret-token"}, "Cookie": {"secret-cookie"}, "X-Api-Key": {"secret-key"}}
			calls := 0
			trip := tripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return answer(307, -1, redirectBody, http.Header{"Location": {tc.location}}), nil
				}
				path := tc.wantPath
				if path == "" {
					path = "/next"
				}
				if tc.want != nil || req.URL.EscapedPath() != path || req.Method != "GET" {
					t.Fatalf("request followed a refused redirect or used the wrong target: %q", req.URL.EscapedPath())
				}
				for key := range secret {
					want := ""
					if req.URL.Host == "operator.example" {
						want = secret.Get(key)
					}
					if req.Header.Get(key) != want {
						t.Fatalf("incorrect credential forwarding for %s", key)
					}
				}
				return answer(200, 2, io.NopCloser(strings.NewReader("ok")), nil), nil
			})
			n := transportSet{trusted: trip, oneShot: trip, guarded: trip, lookup: func(_ context.Context, _, _ string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("192.0.2.1")}, nil
			}}
			status, _, data, err := n.fetch(context.Background(), tc.trusted, tc.method, origin, secret, nil, 100, time.Minute)
			if !errors.Is(err, tc.want) || !redirectBody.closed || redirectBody.read != 0 {
				t.Fatalf("error %v, read %d, closed %t", err, redirectBody.read, redirectBody.closed)
			}
			if err != nil && strings.Contains(err.Error(), "secret") {
				t.Fatal("redirect error exposed response data")
			}
			if tc.want == nil && (calls != 2 || status != 200 || string(data) != "ok") {
				t.Fatalf("calls %d, status %d, data %q", calls, status, data)
			}
		})
	}
}

func TestFetchRedirectBudget(t *testing.T) {
	calls := 0
	n := transportSet{trusted: tripFunc(func(_ *http.Request) (*http.Response, error) {
		calls++
		return answer(302, 0, http.NoBody, http.Header{"Location": {"/repeat"}}), nil
	})}
	status, _, _, err := n.fetch(context.Background(), true, http.MethodGet, "https://operator.example", nil, nil, 10, time.Minute)
	if status != 302 || !errors.Is(err, ErrRedirect) || calls != 21 {
		t.Fatalf("redirect loop: status %d, error %v, calls %d", status, err, calls)
	}
}

func TestOutboundFailureStage(t *testing.T) {
	const endpoint = "http://127.0.0.1/private-url"
	cause := errors.New("secret body, URL or token")
	for _, tc := range []struct {
		name      string
		timeout   time.Duration
		tripError bool
		cancel    bool
		want      error
		status    int
	}{
		{name: "network before headers", tripError: true, want: ErrNetwork},
		{name: "truncated after headers", want: ErrIncompleteBody, status: 200},
		{name: "canceled body", cancel: true, want: context.Canceled, status: 200},
		{name: "expired call", timeout: -time.Nanosecond, want: ErrTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			n := transportSet{trusted: tripFunc(func(_ *http.Request) (*http.Response, error) {
				if tc.timeout < 0 {
					t.Fatal("started an expired request")
				}
				if tc.tripError {
					return nil, cause
				}
				body := readFunc(func(p []byte) (int, error) {
					if tc.cancel {
						cancel(cause)
					}
					return copy(p, "secret"), cause
				})
				return answer(200, -1, io.NopCloser(body), nil), nil
			})}
			status, media, data, err := n.fetch(ctx, true, http.MethodGet, endpoint, nil, nil, 10, tc.timeout)
			if status != tc.status || !errors.Is(err, tc.want) || media != "" || data != nil || strings.Contains(err.Error(), "secret") {
				t.Fatalf("unsafe or incorrect failure: status %d, media %q, body %q, error %v", status, media, data, err)
			}
		})
	}
}

func TestTLSHandshakeLifetime(t *testing.T) {
	for _, tc := range []struct {
		name, method string
		trusted      bool
		cancel       bool
	}{
		{name: "pooled timeout", method: "GET", trusted: true},
		{name: "one-shot timeout", method: "POST", trusted: true},
		{name: "guarded timeout", method: "POST"},
		{name: "one-shot cancellation", method: "POST", trusted: true, cancel: true},
		{name: "guarded cancellation", method: "POST", cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, peer := net.Pipe()
			defer client.Close()
			defer peer.Close()
			if err := peer.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
				t.Fatal(err)
			}
			n := newTransportSet(func(_ context.Context, _, _ string) (net.Conn, error) {
				return client, nil
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			want := ErrNetwork
			if tc.cancel {
				want = context.Canceled
			} else {
				for _, rt := range []http.RoundTripper{n.trusted, n.oneShot, n.guarded} {
					tr := rt.(*http.Transport)
					// Scale the configured cap down, but leave a missing cap disabled.
					tr.TLSHandshakeTimeout = min(tr.TLSHandshakeTimeout, 50*time.Millisecond)
				}
			}
			result := make(chan error, 1)
			go func() {
				_, _, _, err := n.fetch(ctx, tc.trusted, tc.method, "https://192.0.2.1/", nil, nil, 10, 3*time.Second)
				result <- err
			}()
			if tc.cancel {
				var first [1]byte
				if _, err := io.ReadFull(peer, first[:]); err != nil {
					t.Fatalf("handshake did not start: %v", err)
				}
				cancel()
			}
			if _, err := io.Copy(io.Discard, peer); err != nil {
				t.Fatalf("handshake socket did not close: %v", err)
			}
			if err := <-result; !errors.Is(err, want) {
				t.Fatalf("handshake failure %v, want %v", err, want)
			}
		})
	}
}
