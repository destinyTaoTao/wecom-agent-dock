package wecom

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	MaxMediaBytes     = 20 << 20 // 20 MiB
	maxMediaRedirects = 5
)

var cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

type mediaDownloadOptions struct {
	transport http.RoundTripper
	lookupIP  func(ctx context.Context, host string) ([]net.IPAddr, error)
	proxyFunc func(*http.Request) (*url.URL, error)
	allowHTTP bool
	timeout   time.Duration
	skipProxy bool
}

// DecodeAESKey decodes a WeCom WS media AES key (standard/URL-safe Base64 with
// optional padding, or 64-char hex) into a 32-byte AES-256 key.
func DecodeAESKey(aesKey string) ([]byte, error) {
	s := strings.TrimSpace(aesKey)
	if s == "" {
		return nil, fmt.Errorf("wecom: empty aeskey")
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\r', '\n':
			continue
		default:
			b.WriteByte(s[i])
		}
	}
	s = b.String()

	if len(s) == 64 && isHex(s) {
		key, err := hex.DecodeString(s)
		if err != nil {
			return nil, fmt.Errorf("wecom: decode hex aeskey: %w", err)
		}
		if len(key) != 32 {
			return nil, fmt.Errorf("wecom: hex aeskey length %d, want 32", len(key))
		}
		return key, nil
	}

	s = strings.ReplaceAll(s, "-", "+")
	s = strings.ReplaceAll(s, "_", "/")
	switch len(s) % 4 {
	case 0:
	case 2:
		s += "=="
	case 3:
		s += "="
	default:
		return nil, fmt.Errorf("wecom: invalid base64 aeskey length")
	}
	key, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("wecom: decode base64 aeskey: %w", err)
	}
	if len(key) < 32 {
		return nil, fmt.Errorf("wecom: aeskey decoded length %d, need >= 32", len(key))
	}
	return key[:32], nil
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// DecryptMedia decrypts WeCom WS media bytes using AES-256-CBC (IV = key[:16])
// and PKCS#7 unpadding (32-byte block size used by WeCom).
func DecryptMedia(ciphertext []byte, aesKey string) ([]byte, error) {
	if len(ciphertext) == 0 {
		return nil, fmt.Errorf("wecom: empty ciphertext")
	}
	if len(ciphertext)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("wecom: ciphertext length %d not aligned to AES block size", len(ciphertext))
	}
	key, err := DecodeAESKey(aesKey)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	plain := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, key[:aes.BlockSize]).CryptBlocks(plain, ciphertext)
	return unpadPKCS7WeCom(plain)
}

func unpadPKCS7WeCom(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("wecom: empty padded plaintext")
	}
	pad := int(data[len(data)-1])
	if pad < 1 || pad > 32 || pad > len(data) {
		return nil, fmt.Errorf("wecom: invalid pkcs7 pad %d", pad)
	}
	for i := len(data) - pad; i < len(data); i++ {
		if int(data[i]) != pad {
			return nil, fmt.Errorf("wecom: corrupted pkcs7 padding")
		}
	}
	return data[:len(data)-pad], nil
}

func ParseContentDispositionFilename(h string) string {
	h = strings.TrimSpace(h)
	if h == "" {
		return ""
	}
	lower := strings.ToLower(h)
	if idx := strings.Index(lower, "filename*="); idx >= 0 {
		val := extractCDParamValue(h[idx+len("filename*="):])
		if q1 := strings.IndexByte(val, '\''); q1 >= 0 {
			if q2 := strings.IndexByte(val[q1+1:], '\''); q2 >= 0 {
				charset := strings.TrimSpace(val[:q1])
				encoded := val[q1+1+q2+1:]
				if strings.EqualFold(charset, "utf-8") || strings.EqualFold(charset, "utf8") {
					if dec, err := url.PathUnescape(encoded); err == nil {
						return sanitizeFilename(dec)
					}
					return sanitizeFilename(encoded)
				}
			}
		}
	}
	if idx := strings.Index(lower, "filename="); idx >= 0 {
		val := extractCDParamValue(h[idx+len("filename="):])
		if dec, err := url.PathUnescape(val); err == nil {
			return sanitizeFilename(dec)
		}
		return sanitizeFilename(val)
	}
	return ""
}

func extractCDParamValue(rest string) string {
	val := strings.TrimSpace(rest)
	if strings.HasPrefix(val, `"`) {
		if end := strings.IndexByte(val[1:], '"'); end >= 0 {
			return val[1 : 1+end]
		}
		return strings.Trim(val, `"`)
	}
	if semi := strings.IndexByte(val, ';'); semi >= 0 {
		val = strings.TrimSpace(val[:semi])
	}
	return strings.Trim(val, `"`)
}

func sanitizeFilename(name string) string {
	name = strings.ReplaceAll(name, `\`, "/")
	base := filepath.Base(strings.TrimSpace(name))
	if base == "" || base == "." || base == "/" || base == ".." {
		return ""
	}
	var out strings.Builder
	for _, r := range base {
		switch r {
		case '<', '>', ':', '"', '/', '\\', '|', '?', '*':
			out.WriteByte('_')
		default:
			if r >= 0x20 {
				out.WriteRune(r)
			}
		}
	}
	return strings.TrimSpace(out.String())
}

func DownloadMedia(ctx context.Context, mediaURL, aesKey, fallbackName string) ([]byte, string, string, error) {
	return downloadMedia(ctx, mediaURL, aesKey, fallbackName, mediaDownloadOptions{})
}

func downloadMedia(ctx context.Context, mediaURL, aesKey, fallbackName string, opts mediaDownloadOptions) ([]byte, string, string, error) {
	parsedURL, err := validateMediaURL(mediaURL, opts.allowHTTP)
	if err != nil {
		return nil, "", "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsedURL.String(), nil)
	if err != nil {
		return nil, "", "", err
	}
	timeout := opts.timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	lookup := opts.lookupIP
	if lookup == nil {
		lookup = net.DefaultResolver.LookupIPAddr
	}
	resolveProxy := opts.proxyFunc
	if resolveProxy == nil && !opts.skipProxy {
		resolveProxy = http.ProxyFromEnvironment
	}

	var redirectedFromPublic atomic.Bool
	transport := opts.transport
	if transport == nil {
		base, ok := http.DefaultTransport.(*http.Transport)
		if !ok {
			return nil, "", "", fmt.Errorf("wecom: unexpected default HTTP transport")
		}
		tr := base.Clone()
		defer tr.CloseIdleConnections()

		var proxyMu sync.RWMutex
		proxyAddrs := make(map[string]struct{})
		if resolveProxy == nil {
			tr.Proxy = nil
		} else {
			tr.Proxy = func(r *http.Request) (*url.URL, error) {
				p, err := resolveProxy(r)
				if err == nil && p != nil {
					if key := canonicalProxyAddr(p); key != "" {
						proxyMu.Lock()
						proxyAddrs[key] = struct{}{}
						proxyMu.Unlock()
					}
				}
				return p, err
			}
		}
		isProxyAddr := func(addr string) bool {
			proxyMu.RLock()
			_, ok := proxyAddrs[normalizeDialAddr(addr)]
			proxyMu.RUnlock()
			return ok
		}

		dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
		tr.DialContext = func(dialCtx context.Context, network, addr string) (net.Conn, error) {
			if isProxyAddr(addr) {
				return dialer.DialContext(dialCtx, network, addr)
			}
			strictRedirect := redirectedFromPublic.Load()
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if strictRedirect && isLocalhostName(host) {
				return nil, fmt.Errorf("wecom: refusing media dial to restricted host %q", host)
			}
			blockedAddr := isAlwaysBlockedMediaAddr
			if strictRedirect {
				blockedAddr = isRestrictedAddr
			}
			if parsed, err := netip.ParseAddr(host); err == nil {
				if blockedAddr(parsed) {
					return nil, fmt.Errorf("wecom: refusing media dial to restricted IP %q", host)
				}
				return dialer.DialContext(dialCtx, network, addr)
			}
			ips, err := lookup(dialCtx, host)
			if err != nil {
				return nil, err
			}
			var allowed []netip.Addr
			for _, ip := range ips {
				a, ok := netip.AddrFromSlice(ip.IP)
				if !ok || blockedAddr(a) {
					return nil, fmt.Errorf("wecom: refusing media dial to restricted IP %s for host %q", ip.IP.String(), host)
				}
				allowed = append(allowed, a.Unmap())
			}
			if len(allowed) == 0 {
				return nil, fmt.Errorf("wecom: no allowed addresses for host %q", host)
			}
			var lastErr error
			for _, ip := range allowed {
				conn, err := dialer.DialContext(dialCtx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			return nil, lastErr
		}
		transport = tr
	}

	client := &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxMediaRedirects {
				return fmt.Errorf("wecom: media redirect limit exceeded (%d)", maxMediaRedirects)
			}
			if req.URL == nil {
				return fmt.Errorf("wecom: empty media redirect URL")
			}
			if _, err := validateMediaURL(req.URL.String(), opts.allowHTTP); err != nil {
				return fmt.Errorf("wecom: unsafe media redirect: %w", err)
			}
			anyPublic := false
			for _, prev := range via {
				if prev.URL == nil {
					continue
				}
				if strings.EqualFold(prev.URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
					return fmt.Errorf("wecom: refusing media redirect downgrade from %s to %s", prev.URL.Scheme, req.URL.Scheme)
				}
				if isOriginPublic(prev.URL) {
					anyPublic = true
				}
			}
			targetHost := req.URL.Hostname()
			if anyPublic || (isLoopbackHost(parsedURL.Hostname()) && !isLoopbackHost(targetHost)) {
				viaProxy := false
				if opts.transport == nil && resolveProxy != nil {
					if p, err := resolveProxy(req); err == nil && p != nil {
						viaProxy = true
					}
				}
				restricted, err := hostTargetsRestrictedIP(req.Context(), targetHost, lookup, viaProxy)
				if err != nil {
					return err
				}
				if restricted {
					return fmt.Errorf("wecom: refusing media redirect to restricted host %q", targetHost)
				}
				if anyPublic {
					redirectedFromPublic.Store(true)
				}
			}
			return nil
		},
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, "", "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", "", fmt.Errorf("wecom: media download HTTP %s", resp.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxMediaBytes+1))
	if err != nil {
		return nil, "", "", err
	}
	if len(raw) > MaxMediaBytes {
		return nil, "", "", fmt.Errorf("wecom: media exceeds %d bytes", MaxMediaBytes)
	}
	if strings.TrimSpace(aesKey) != "" {
		raw, err = DecryptMedia(raw, aesKey)
		if err != nil {
			return nil, "", "", err
		}
	}
	fileName := ParseContentDispositionFilename(resp.Header.Get("Content-Disposition"))
	if fileName == "" {
		fileName = sanitizeFilename(fallbackName)
	}
	mimeType := detectMime(fileName, raw)
	return raw, fileName, mimeType, nil
}

func validateMediaURL(rawURL string, allowAnyHTTP bool) (*url.URL, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil, fmt.Errorf("wecom: empty media URL")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("wecom: invalid media URL: %w", err)
	}
	host := u.Hostname()
	if u.Host == "" || host == "" {
		return nil, fmt.Errorf("wecom: invalid media URL: missing host")
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
	case "http":
		if !allowAnyHTTP && !isLoopbackHost(host) {
			return nil, fmt.Errorf("wecom: media URL must use https (got %q)", u.Scheme)
		}
	default:
		return nil, fmt.Errorf("wecom: unsupported media URL scheme %q", u.Scheme)
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if isAlwaysBlockedMediaAddr(addr) {
			return nil, fmt.Errorf("wecom: refusing media URL targeting restricted IP %q", host)
		}
	}
	return u, nil
}

func isAlwaysBlockedMediaAddr(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return true
	}
	a := addr.Unmap()
	return a.IsLinkLocalUnicast() ||
		a.IsLinkLocalMulticast() ||
		a.IsInterfaceLocalMulticast() ||
		a.IsMulticast() ||
		a.IsUnspecified()
}

func canonicalProxyAddr(u *url.URL) string {
	if u == nil {
		return ""
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return ""
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		host = ip.String()
	}
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "https":
			port = "443"
		case "socks5", "socks5h":
			port = "1080"
		default:
			port = "80"
		}
	}
	return net.JoinHostPort(host, port)
}

func normalizeDialAddr(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return strings.ToLower(strings.TrimSpace(addr))
	}
	host = strings.ToLower(strings.TrimSpace(host))
	if ip, err := netip.ParseAddr(host); err == nil {
		host = ip.String()
	}
	return net.JoinHostPort(host, port)
}

func isLocalhostName(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	return h == "localhost" || strings.HasSuffix(h, ".localhost")
}

func isLoopbackHost(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "localhost" {
		return true
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		return addr.Zone() == "" && addr.Unmap().IsLoopback()
	}
	return false
}

func isRestrictedAddr(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return true
	}
	a := addr.Unmap()
	return a.IsLoopback() ||
		a.IsPrivate() ||
		a.IsLinkLocalUnicast() ||
		a.IsLinkLocalMulticast() ||
		a.IsInterfaceLocalMulticast() ||
		a.IsMulticast() ||
		a.IsUnspecified() ||
		!a.IsGlobalUnicast() ||
		cgnatPrefix.Contains(a)
}

func isOriginPublic(u *url.URL) bool {
	if u == nil {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(u.Hostname())), ".")
	if host == "" || isLocalhostName(host) {
		return false
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return !isRestrictedAddr(addr)
	}
	return true
}

func hostTargetsRestrictedIP(ctx context.Context, host string, lookup func(context.Context, string) ([]net.IPAddr, error), viaProxy bool) (bool, error) {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "" || isLocalhostName(h) {
		return true, nil
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		return isRestrictedAddr(addr), nil
	}
	ips, err := lookup(ctx, h)
	if err != nil {
		if viaProxy {
			return false, nil
		}
		return false, fmt.Errorf("wecom: resolve redirect host %q: %w", host, err)
	}
	if len(ips) == 0 {
		return true, fmt.Errorf("wecom: redirect host %q resolved to no addresses", host)
	}
	for _, ip := range ips {
		a, ok := netip.AddrFromSlice(ip.IP)
		if !ok || isRestrictedAddr(a) {
			return true, nil
		}
	}
	return false, nil
}

func detectMime(fileName string, data []byte) string {
	ext := strings.ToLower(filepath.Ext(fileName))
	switch ext {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".pdf":
		return "application/pdf"
	case ".json":
		return "application/json"
	case ".md", ".markdown":
		return "text/markdown"
	case ".txt", ".log", ".yaml", ".yml", ".xml", ".csv", ".sql":
		return "text/plain"
	}
	if len(data) > 0 {
		return http.DetectContentType(data)
	}
	return "application/octet-stream"
}

func ImageExtForMime(mimeType string) string {
	switch strings.ToLower(mimeType) {
	case "image/png":
		return ".png"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	default:
		return ".jpg"
	}
}
