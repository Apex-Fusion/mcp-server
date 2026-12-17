package outbound

import (
	"bytes"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"golang.org/x/net/idna"
)

// SafeURL checks an HTTPS URL without a lookup. For a refused IP literal it
// returns the normalized URL and ErrPrivateAddress. Do also checks DNS answers.
func SafeURL(raw string) (*url.URL, error) {
	u, err := requestURL(raw, false)
	if err != nil {
		return nil, err
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil && privateAddress(ip) {
		return u, ErrPrivateAddress
	}
	return u, nil
}

// URLHost returns an endpoint's normalized host and port for display only.
// It never includes credentials, a path or a query. An invalid or hostless URL
// returns an empty string. This is not an outbound-call check.
func URLHost(raw string) string {
	u, _, err := parseURL(raw)
	if err != nil {
		return ""
	}
	return u.Host
}

func requestURL(raw string, allowHTTP bool) (*url.URL, error) {
	u, credentials, err := parseURL(raw)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "https" && !(allowHTTP && u.Scheme == "http") {
		return nil, ErrScheme
	}
	if credentials {
		return nil, ErrCredentials
	}
	return u, nil
}

func redirectURL(base *url.URL, location string) (*url.URL, error) {
	ref, err := url.Parse(location)
	if err != nil {
		return nil, ErrRedirect
	}
	escaped := ref.EscapedPath()
	path := preservePathEscapes(escaped, ref.RawPath)
	if ref.Scheme == "" {
		if ref.Host == "" && ref.User == nil {
			if path == "" {
				// Let net/url inherit the path, query and fragment as applicable.
				return requestURL(base.ResolveReference(ref).String(), true)
			}
			ref.Host = base.Host
			if path[0] != '/' {
				parent := base.EscapedPath()
				path = parent[:strings.LastIndexByte(parent, '/')+1] + path
			}
		}
		ref.Scheme = base.Scheme
	}
	// Leave all dot segments for the same pass in requestURL. Resolving
	// literal dots first can remove an encoded parent segment in error.
	if path != escaped {
		setEscapedPath(ref, path)
	}
	return requestURL(ref.String(), true)
}

// Apply the browser host rules used by new URL for web endpoints. In
// particular, a numeric host is not a DNS name, even if it is not dotted quad.
func parseURL(raw string) (*url.URL, bool, error) {
	raw = strings.TrimFunc(raw, func(r rune) bool { return r <= ' ' })
	if strings.IndexAny(raw, "\t\n\r") >= 0 {
		raw = strings.NewReplacer("\t", "", "\n", "", "\r", "").Replace(raw)
	}
	scheme, rest, _ := strings.Cut(raw, ":")
	scheme = strings.ToLower(scheme)
	var defaultPort uint64
	switch scheme {
	case "https", "wss":
		defaultPort = 443
	case "http", "ws":
		defaultPort = 80
	case "ftp":
		defaultPort = 21
	default:
		u, err := url.Parse(raw)
		if err != nil || u.Scheme == "" {
			return nil, false, ErrMalformedURL
		}
		return u, u.User != nil, nil
	}

	rest = strings.TrimLeft(rest, `/\`)
	end := strings.IndexAny(rest, `/\?#`)
	if end < 0 {
		end = len(rest)
	}
	authority, suffix := rest[:end], rest[end:]
	credentials := false
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		user := authority[:at]
		credentials = user != "" && user != ":"
		authority = authority[at+1:]
	}
	host, port, ok := specialHost(authority)
	if !ok {
		return nil, false, ErrMalformedURL
	}
	if port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil {
			return nil, false, ErrMalformedURL
		}
		port = ""
		if n != defaultPort {
			port = strconv.FormatUint(n, 10)
		}
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}

	// In a web URL a backslash in the path, but not in the query, is a slash.
	pathEnd := strings.IndexAny(suffix, "?#")
	if pathEnd < 0 {
		pathEnd = len(suffix)
	}
	if path := suffix[:pathEnd]; strings.Contains(path, `\`) {
		suffix = strings.ReplaceAll(path, `\`, "/") + suffix[pathEnd:]
	}
	u, err := url.Parse(scheme + "://" + host + suffix)
	if err != nil {
		return nil, false, ErrMalformedURL
	}
	if u.Path == "" {
		u.Path = "/"
	} else {
		escaped := u.EscapedPath()
		if path := normalizeDotSegments(preservePathEscapes(escaped, u.RawPath)); path != escaped {
			setEscapedPath(u, path)
		}
	}
	return u, credentials, nil
}

func setEscapedPath(u *url.URL, path string) {
	u.Path, _ = url.PathUnescape(path) // already validated by url.Parse
	u.RawPath = path
}

// net/url can discard RawPath when it mixes escapes with unescaped bytes
// such as spaces. In that case escape only the parts between the escapes.
func preservePathEscapes(escaped, raw string) string {
	if escaped == raw || !strings.Contains(raw, "%") {
		return escaped
	}
	var path strings.Builder
	path.Grow(len(raw))
	for {
		i := strings.IndexByte(raw, '%')
		if i < 0 {
			path.WriteString((&url.URL{Path: raw}).EscapedPath())
			return path.String()
		}
		path.WriteString((&url.URL{Path: raw[:i]}).EscapedPath())
		path.WriteString(raw[i : i+3]) // url.Parse has validated the escape
		raw = raw[i+3:]
	}
}

// path starts with '/'. Only literal slashes delimit segments; an empty
// segment takes the same place as any other segment.
func normalizeDotSegments(path string) string {
	if !strings.ContainsAny(path, ".%") {
		return path
	}
	var dst []byte
	offset := 0
	for part := range strings.SplitSeq(path[1:], "/") {
		end := offset + len(part) + 1
		parent := part == ".." || strings.EqualFold(part, ".%2e") ||
			strings.EqualFold(part, "%2e.") || strings.EqualFold(part, "%2e%2e")
		if parent || part == "." || strings.EqualFold(part, "%2e") {
			if dst == nil {
				dst = append(make([]byte, 0, len(path)), path[:offset]...)
			}
			if parent && len(dst) > 0 {
				dst = dst[:bytes.LastIndexByte(dst, '/')]
			}
			if end == len(path) {
				dst = append(dst, '/')
			}
		} else if dst != nil {
			dst = append(dst, '/')
			dst = append(dst, part...)
		}
		offset = end
	}
	if dst == nil {
		return path
	}
	return string(dst)
}

// The URL Standard uses a non-transitional UTS #46 lookup without the DNS
// length, hyphen or STD3 checks. Check the URL's forbidden characters below.
var webIDNA = idna.New(idna.MapForLookup(), idna.BidiRule(), idna.CheckHyphens(false), idna.StrictDomainName(false))

func specialHost(authority string) (host, port string, ok bool) {
	if strings.HasPrefix(authority, "[") {
		literal, tail, found := strings.Cut(authority[1:], "]")
		ip, err := netip.ParseAddr(literal)
		if !found || err != nil || !ip.Is6() || ip.Zone() != "" || (tail != "" && tail[0] != ':') {
			return "", "", false
		}
		host = ip.String()
		if ip.Is4In6() {
			v4 := ip.Unmap().As4()
			host = fmt.Sprintf("::ffff:%x:%x", uint16(v4[0])<<8|uint16(v4[1]), uint16(v4[2])<<8|uint16(v4[3]))
		}
		return host, strings.TrimPrefix(tail, ":"), true
	}

	host, port, _ = strings.Cut(authority, ":")
	host, err := url.PathUnescape(host)
	if err != nil {
		return "", "", false
	}
	host, err = webIDNA.ToASCII(host)
	if err != nil || host == "" || strings.ContainsFunc(host, func(r rune) bool {
		return r <= ' ' || r == 127 || strings.ContainsRune(`#%/:<>?@[\]^|`, r)
	}) {
		return "", "", false
	}
	if ip, numeric := numericIPv4(host); numeric {
		if !ip.IsValid() {
			return "", "", false
		}
		host = ip.String()
	}
	return host, port, true
}

// An IPv4 URL can use one to four components, with a decimal, octal or
// hexadecimal value in each. Only the last component can hold several bytes.
func numericIPv4(host string) (netip.Addr, bool) {
	host = strings.TrimSuffix(host, ".")
	last := host[strings.LastIndexByte(host, '.')+1:]
	if last == "" {
		return netip.Addr{}, false
	}
	if _, ok := ipv4Part(last); !ok && strings.ContainsFunc(last, func(r rune) bool { return r < '0' || r > '9' }) {
		return netip.Addr{}, false
	}
	var number uint64
	for i := range 4 {
		part, rest, more := strings.Cut(host, ".")
		n, ok := ipv4Part(part)
		if !ok {
			break
		}
		if !more {
			if n < 1<<(32-8*i) {
				number |= n
				return netip.AddrFrom4([4]byte{byte(number >> 24), byte(number >> 16), byte(number >> 8), byte(number)}), true
			}
			break
		}
		if n > 255 {
			break
		}
		number |= n << (24 - 8*i)
		host = rest
	}
	return netip.Addr{}, true
}

func ipv4Part(part string) (uint64, bool) {
	if part == "" {
		return 0, false
	}
	base := 10
	if len(part) > 1 && part[0] == '0' {
		base = 8
		part = part[1:]
		if part[0] == 'x' || part[0] == 'X' {
			base = 16
			part = part[1:]
		}
	}
	if part == "" {
		return 0, true
	}
	n, err := strconv.ParseUint(part, base, 32)
	if e, ok := err.(*strconv.NumError); ok && e.Err == strconv.ErrRange {
		return 1 << 32, true
	}
	return n, err == nil
}

var (
	v4Compatible = netip.MustParsePrefix("::/96")
	nat64        = netip.MustParsePrefix("64:ff9b::/96")
	siteLocal    = netip.MustParsePrefix("fec0::/10")
)

func privateAddress(ip netip.Addr) bool {
	if !ip.IsValid() || ip.Zone() != "" {
		return true
	}
	ip = ip.Unmap()
	if ip.Is4() {
		return privateV4(ip.As4())
	}
	if nat64.Contains(ip) {
		a := ip.As16()
		return privateV4([4]byte(a[12:]))
	}
	return !ip.IsGlobalUnicast() || ip.IsPrivate() || v4Compatible.Contains(ip) || siteLocal.Contains(ip)
}

func privateV4(ip [4]byte) bool {
	a, b, c := ip[0], ip[1], ip[2]
	return a == 0 || a == 10 || a == 127 || a >= 224 ||
		a == 100 && b >= 64 && b <= 127 || a == 169 && b == 254 ||
		a == 172 && b >= 16 && b <= 31 || a == 192 && (b == 168 || b == 0 && c == 0) ||
		a == 198 && (b == 18 || b == 19)
}
