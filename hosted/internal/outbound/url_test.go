package outbound

import (
	"errors"
	"net/netip"
	"testing"
)

func TestSafeURL(t *testing.T) {
	for _, tc := range []struct {
		raw, host string
		want      error
	}{
		{raw: "gopher://supplier.example/a", want: ErrScheme},
		{raw: "https://client:secret@supplier.example/a", want: ErrCredentials},
		{raw: "https://[::1%25eth0]/a", want: ErrMalformedURL},
		{raw: "https://supplier.example:65536/a", want: ErrMalformedURL},
		{raw: "https://not-an-address.21/a", want: ErrMalformedURL},
		{raw: "https://0x7f000001/a", host: "127.0.0.1", want: ErrPrivateAddress},
		{raw: "https://0177.1./a", host: "127.0.0.1", want: ErrPrivateAddress},
		{raw: "https://%31%32%37.1/a", host: "127.0.0.1", want: ErrPrivateAddress},
		{raw: "https://[::ffff:169.254.169.254]/a", host: "[::ffff:a9fe:a9fe]", want: ErrPrivateAddress},
		{raw: "HTTPS://BÜCHER。example:00443/a", host: "xn--bcher-kva.example"},
		{raw: "https://[2001:0DB8::1]:00443/a", host: "[2001:db8::1]"},
		{raw: "https://010.16.1:00844/a", host: "8.16.0.1:844"},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			u, err := SafeURL(tc.raw)
			if !errors.Is(err, tc.want) {
				t.Fatalf("error %v, want %v", err, tc.want)
			}
			if tc.host != "" && (u == nil || u.Host != tc.host) {
				t.Fatalf("URL %v, want host %s", u, tc.host)
			}
		})
	}
	if host := URLHost("https://client:secret@BÜCHER.example:443/private?token=secret"); host != "xn--bcher-kva.example" {
		t.Fatalf("display host is not normalized or includes client data: %q", host)
	}
}

func TestSafeURLPath(t *testing.T) {
	for _, tc := range []struct{ path, want string }{
		{"/one/./two/%2e%2E/a%2fb//%5C", "/one/a%2fb//%5C"},
		{"/abc%2Fdef/%2e./.%2E//end/%252e?parent=/../", "//end/%252e?parent=/../"},
		{"/a b/%2F/./c/%5c", "/a%20b/%2F/c/%5c"},
		{"/prefix//parent/%2E%2e", "/prefix//"},
		{"/one/%2e", "/one/"},
		{"/%2e%2F..//", "/%2e%2F..//"},
	} {
		u, err := SafeURL("https://supplier.example" + tc.path)
		if err != nil {
			t.Fatalf("path %q: %v", tc.path, err)
		}
		if got := u.RequestURI(); got != tc.want {
			t.Errorf("path %q: got %q, want %q", tc.path, got, tc.want)
		}
	}
}

func TestPrivateAddressRanges(t *testing.T) {
	for _, set := range []struct {
		private bool
		ips     []string
	}{
		{true, []string{"0.1.2.3", "10.0.0.1", "100.127.1.1", "127.0.0.1", "169.254.1.1", "172.31.1.1", "192.0.0.255", "192.168.1.1", "198.19.255.255", "224.0.0.0", "239.255.255.255", "240.0.0.0", "255.255.255.255", "::1", "::8.8.8.8", "::ffff:c000:9", "64:ff9b::c613:ffff", "fd00::1", "fe80::1", "fec0::1", "ff02::1"}},
		{false, []string{"100.63.255.255", "172.32.0.0", "192.0.1.0", "198.20.0.0", "223.255.255.255", "::ffff:192.0.1.0", "64:ff9b::c614:0", "2606:4700::1111"}},
	} {
		for _, text := range set.ips {
			if got := privateAddress(netip.MustParseAddr(text)); got != set.private {
				t.Errorf("privateAddress(%s) = %t, want %t", text, got, set.private)
			}
		}
	}
}
