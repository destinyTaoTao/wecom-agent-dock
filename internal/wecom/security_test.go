package wecom

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDownloadMediaRejectsInvalidSchemesAndTargets(t *testing.T) {
	cases := []struct {
		name string
		url  string
	}{
		{"empty", ""},
		{"whitespace", "   "},
		{"relative", "/media/1.png"},
		{"missing_host", "https:///media/1.png"},
		{"file_scheme", "file:///etc/passwd"},
		{"ftp_scheme", "ftp://example.invalid/media.png"},
		{"gopher_scheme", "gopher://127.0.0.1:6379/_INFO"},
		{"data_scheme", "data:text/plain;base64,aGVsbG8="},
		{"javascript_scheme", "javascript:alert(1)"},
		{"public_http", "http://example.invalid/media.png"},
		{"private_http", "http://10.0.0.1/media.png"},
		{"metadata_http", "http://169.254.169.254/latest/meta-data"},
		{"metadata_https", "https://169.254.169.254/latest/meta-data"},
		{"unspecified_https", "https://0.0.0.0/media.png"},
		{"link_local_v6_https", "https://[fe80::1]/media.png"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, _, err := DownloadMedia(context.Background(), tc.url, "", "a.bin"); err == nil {
				t.Fatalf("expected error for %q, got nil", tc.url)
			}
		})
	}

	// Valid loopback HTTP URLs (IPv4, IPv6, localhost) and public HTTPS URLs pass validation.
	for _, valid := range []string{
		"https://media.example.invalid/file.png",
		"http://127.0.0.1:18080/file.png",
		"http://[::1]:18080/file.png",
		"http://localhost:18080/file.png",
	} {
		if _, err := validateMediaURL(valid, false); err != nil {
			t.Fatalf("expected %q to pass URL validation, got %v", valid, err)
		}
	}
}

func TestDownloadMediaLoopbackSupportAndRedirectLimits(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.Header().Set("Content-Disposition", `attachment; filename="hello.txt"`)
			_, _ = w.Write([]byte("loopback payload"))
		case "/hop1":
			http.Redirect(w, r, "/ok", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		case "/ssrf-metadata":
			http.Redirect(w, r, "https://169.254.169.254/latest/meta-data", http.StatusFound)
		case "/ssrf-private":
			http.Redirect(w, r, "https://10.0.0.1/internal", http.StatusFound)
		case "/non-loopback-http":
			http.Redirect(w, r, "http://example.invalid/file.bin", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Direct loopback download (required by existing offline tests).
	data, name, mime, err := DownloadMedia(context.Background(), srv.URL+"/ok", "", "fallback.bin")
	if err != nil {
		t.Fatalf("loopback download failed: %v", err)
	}
	if string(data) != "loopback payload" || name != "hello.txt" || mime != "text/plain" {
		t.Fatalf("unexpected result: data=%q name=%q mime=%q", data, name, mime)
	}

	// Same-host loopback redirect within limit works.
	data, _, _, err = DownloadMedia(context.Background(), srv.URL+"/hop1", "", "fallback.bin")
	if err != nil || string(data) != "loopback payload" {
		t.Fatalf("loopback redirect failed: data=%q err=%v", data, err)
	}

	// Infinite redirect loop is stopped by maxMediaRedirects.
	if _, _, _, err := DownloadMedia(context.Background(), srv.URL+"/loop", "", "fallback.bin"); err == nil {
		t.Fatal("expected redirect loop error, got nil")
	}

	// Loopback server must not redirect to restricted non-loopback targets or plain public HTTP.
	for _, path := range []string{"/ssrf-metadata", "/ssrf-private", "/non-loopback-http"} {
		if _, _, _, err := DownloadMedia(context.Background(), srv.URL+path, "", "fallback.bin"); err == nil {
			t.Fatalf("expected redirect block for %s, got nil", path)
		}
	}
}

func TestDownloadMediaBlocksHTTPSDowngradeAndSSRFRedirects(t *testing.T) {
	// 1. Real TLS loopback server redirecting to plain HTTP loopback must be refused (HTTPS -> HTTP downgrade).
	plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("should never be fetched"))
	}))
	defer plainSrv.Close()

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plainSrv.URL+"/downgraded", http.StatusFound)
	}))
	defer tlsSrv.Close()

	_, _, _, err := downloadMedia(context.Background(), tlsSrv.URL+"/start", "", "a.bin", mediaDownloadOptions{
		transport: tlsSrv.Client().Transport,
		skipProxy: true,
	})
	if err == nil || !strings.Contains(err.Error(), "downgrade") {
		t.Fatalf("expected HTTPS->HTTP downgrade error, got %v", err)
	}

	// 2. Public HTTPS origin redirecting to restricted IPs / localhost / DNS-resolved private IPs / downgrade.
	blockedTargets := []struct {
		name     string
		location string
		lookup   map[string][]net.IPAddr
	}{
		{"cross_origin_downgrade", "http://other.example.invalid/file.bin", nil},
		{"same_origin_downgrade", "http://cdn.example.invalid/file.bin", nil},
		{"loopback_v4", "https://127.0.0.1/secret", nil},
		{"loopback_v6", "https://[::1]/secret", nil},
		{"localhost", "https://localhost/secret", nil},
		{"sub_localhost", "https://api.localhost/secret", nil},
		{"private_10", "https://10.0.0.1/secret", nil},
		{"private_172", "https://172.16.0.1/secret", nil},
		{"private_192", "https://192.168.1.1/secret", nil},
		{"link_local_metadata", "https://169.254.169.254/latest/meta-data", nil},
		{"link_local_v6", "https://[fe80::1]/secret", nil},
		{"ula_v6", "https://[fc00::1]/secret", nil},
		{"mapped_v4_loopback", "https://[::ffff:127.0.0.1]/secret", nil},
		{"mapped_v4_metadata", "https://[::ffff:169.254.169.254]/secret", nil},
		{"unspecified_v4", "https://0.0.0.0/secret", nil},
		{"cgnat", "https://100.64.0.1/secret", nil},
		{"dns_to_loopback", "https://internal.example.invalid/secret", map[string][]net.IPAddr{
			"internal.example.invalid": {{IP: net.ParseIP("127.0.0.1")}},
		}},
		{"dns_to_private", "https://corp.example.invalid/secret", map[string][]net.IPAddr{
			"corp.example.invalid": {{IP: net.ParseIP("10.20.30.40")}},
		}},
		{"dns_to_metadata", "https://meta.example.invalid/secret", map[string][]net.IPAddr{
			"meta.example.invalid": {{IP: net.ParseIP("169.254.169.254")}},
		}},
		{"dns_mixed_public_and_private", "https://dual.example.invalid/secret", map[string][]net.IPAddr{
			"dual.example.invalid": {{IP: net.ParseIP("203.0.113.10")}, {IP: net.ParseIP("192.168.1.5")}},
		}},
	}

	for _, tc := range blockedTargets {
		t.Run(tc.name, func(t *testing.T) {
			var hops atomic.Int32
			tr := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if hops.Add(1) == 1 {
					return &http.Response{
						StatusCode: http.StatusFound,
						Header:     http.Header{"Location": []string{tc.location}},
						Body:       io.NopCloser(strings.NewReader("")),
						Request:    r,
					}, nil
				}
				t.Errorf("blocked redirect target %q was unexpectedly requested", r.URL.String())
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("leaked")),
					Request:    r,
				}, nil
			})
			lookup := func(_ context.Context, host string) ([]net.IPAddr, error) {
				if ips, ok := tc.lookup[host]; ok {
					return ips, nil
				}
				return []net.IPAddr{{IP: net.ParseIP("203.0.113.10")}}, nil
			}
			_, _, _, err := downloadMedia(context.Background(), "https://cdn.example.invalid/start", "", "a.bin", mediaDownloadOptions{
				transport: tr,
				lookupIP:  lookup,
				skipProxy: true,
			})
			if err == nil {
				t.Fatalf("expected redirect to %q to be blocked", tc.location)
			}
			if hops.Load() != 1 {
				t.Fatalf("expected only initial hop, got %d", hops.Load())
			}
		})
	}

	// 3. Public HTTPS -> public HTTPS redirect succeeds within maxMediaRedirects.
	var okHops atomic.Int32
	trOK := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if okHops.Add(1) == 1 {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://cdn2.example.invalid/final.txt"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    r,
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Disposition": []string{`attachment; filename="final.txt"`}},
			Body:       io.NopCloser(strings.NewReader("public payload")),
			Request:    r,
		}, nil
	})
	data, name, _, err := downloadMedia(context.Background(), "https://cdn1.example.invalid/start", "", "fallback.bin", mediaDownloadOptions{
		transport: trOK,
		lookupIP: func(_ context.Context, host string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP("203.0.113.20")}}, nil
		},
		skipProxy: true,
	})
	if err != nil || string(data) != "public payload" || name != "final.txt" {
		t.Fatalf("expected public HTTPS redirect to succeed: data=%q name=%q err=%v", data, name, err)
	}
}

func TestDownloadMediaProxyAddrNormalization(t *testing.T) {
	cases := []struct {
		name     string
		proxyURL string
		dialAddr string
		want     string
	}{
		{"uppercase_domain_with_port", "http://PROXY.CORP:8080", "proxy.corp:8080", "proxy.corp:8080"},
		{"uppercase_domain_http_default", "http://PROXY.CORP", "proxy.corp:80", "proxy.corp:80"},
		{"uppercase_domain_https_default", "https://PROXY.CORP", "proxy.corp:443", "proxy.corp:443"},
		{"uppercase_domain_socks5_default", "socks5://PROXY.CORP", "proxy.corp:1080", "proxy.corp:1080"},
		{"uppercase_domain_socks5h_default", "socks5h://PROXY.CORP", "proxy.corp:1080", "proxy.corp:1080"},
		{"portless_ipv6_http", "http://[::1]", "[::1]:80", "[::1]:80"},
		{"portless_ipv6_https", "https://[::1]", "[::1]:443", "[::1]:443"},
		{"portless_ipv6_socks5", "socks5://[::1]", "[::1]:1080", "[::1]:1080"},
		{"portless_ipv6_socks5h", "socks5h://[::1]", "[::1]:1080", "[::1]:1080"},
		{"ipv6_with_port", "http://[::1]:7890", "[::1]:7890", "[::1]:7890"},
		{"ipv6_uppercase_hex_portless", "http://[2001:DB8::1]", "[2001:db8::1]:80", "[2001:db8::1]:80"},
		{"ipv6_expanded_loopback", "http://[0:0:0:0:0:0:0:1]:8080", "[::1]:8080", "[::1]:8080"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u, err := url.Parse(tc.proxyURL)
			if err != nil {
				t.Fatalf("parse %q: %v", tc.proxyURL, err)
			}
			got := canonicalProxyAddr(u)
			if got != tc.want {
				t.Fatalf("canonicalProxyAddr(%q) = %q, want %q", tc.proxyURL, got, tc.want)
			}
			if norm := normalizeDialAddr(tc.dialAddr); norm != got {
				t.Fatalf("normalizeDialAddr(%q) = %q != canonicalProxyAddr %q", tc.dialAddr, norm, got)
			}
		})
	}

	// End-to-end check: uppercase proxy host ("LOCALHOST:<port>") must still match
	// net/http's lowercased DialContext address after a public redirect (even when
	// the proxy closes the first connection so DialContext runs again on hop 2).
	var hits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close")
		if hits.Add(1) == 1 {
			http.Redirect(w, r, "http://cdn2.example.invalid/final.txt", http.StatusFound)
			return
		}
		w.Header().Set("Content-Disposition", `attachment; filename="via-proxy.txt"`)
		_, _ = w.Write([]byte("proxied payload"))
	}))
	defer proxySrv.Close()

	parsedProxy, err := url.Parse(proxySrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	upperProxy := &url.URL{
		Scheme: "http",
		Host:   "LOCALHOST:" + parsedProxy.Port(),
	}

	data, name, _, err := downloadMedia(context.Background(), "http://cdn1.example.invalid/start", "", "fallback.bin", mediaDownloadOptions{
		allowHTTP: true,
		proxyFunc: func(*http.Request) (*url.URL, error) { return upperProxy, nil },
		lookupIP: func(_ context.Context, _ string) ([]net.IPAddr, error) {
			return nil, errors.New("offline dns behind corporate proxy")
		},
	})
	if err != nil {
		t.Fatalf("redirected download via uppercase proxy failed: %v", err)
	}
	if string(data) != "proxied payload" || name != "via-proxy.txt" || hits.Load() != 2 {
		t.Fatalf("unexpected proxied download result: data=%q name=%q hits=%d", data, name, hits.Load())
	}
}

func TestRedactSecretsHardening(t *testing.T) {
	// Construct synthetic token patterns dynamically so static scanners do not mistake test fixtures for real keys.
	awsFixture := "AKIA" + "0123456789ABCDEF"
	ghpFixture := "ghp_" + "AbCdEf0123456789GhIjKlMnOp"
	ghoFixture := "gho_" + "ZyXwVu9876543210TsRqPoNmLk"
	ghPatFixture := "github_pat_" + "11AAAAAA0123456789_AbCdEfGhIjKlMnOpQrSt"

	redactCases := []struct {
		name     string
		in       string
		want     string
		mustHide []string
		mustKeep []string
	}{
		{
			name:     "single_quoted_password_keeps_closing_quote",
			in:       "password='secret123'",
			want:     "password='[REDACTED]'",
			mustHide: []string{"secret123"},
		},
		{
			name:     "single_quoted_kv_pair_with_neighbor",
			in:       "'password': 'secret123', 'user': 'alice'",
			want:     "'password': '[REDACTED]', 'user': 'alice'",
			mustHide: []string{"secret123"},
			mustKeep: []string{"'user': 'alice'"},
		},
		{
			name:     "double_quoted_json_token",
			in:       `{"token":"12345678","ok":true}`,
			want:     `{"token":"[REDACTED]","ok":true}`,
			mustHide: []string{"12345678"},
		},
		{
			name:     "single_quote_inside_double_quoted_password",
			in:       `password="my'secret123" next=ok`,
			want:     `password="[REDACTED]" next=ok`,
			mustHide: []string{"my'secret123"},
			mustKeep: []string{"next=ok"},
		},
		{
			name:     "double_quote_inside_single_quoted_password",
			in:       `password='my"secret123' next=ok`,
			want:     `password='[REDACTED]' next=ok`,
			mustHide: []string{`my"secret123`},
			mustKeep: []string{"next=ok"},
		},
		{
			name:     "inline_code_and_chinese_suffix",
			in:       "`password=secret123`，以及 secret=mysecret99（已轮换）",
			want:     "`password=[REDACTED]`，以及 secret=[REDACTED]（已轮换）",
			mustHide: []string{"secret123", "mysecret99"},
			mustKeep: []string{"（已轮换）"},
		},
		{
			name:     "query_param_preserves_following_params",
			in:       "https://api.example.invalid/v1?api_key=abcdef123456&page=2",
			want:     "https://api.example.invalid/v1?api_key=[REDACTED]&page=2",
			mustHide: []string{"abcdef123456"},
			mustKeep: []string{"&page=2"},
		},
		{
			name:     "generic_secret_variants",
			in:       "secret=topVal123 jwt_secret='jwtVal999' db_password=\"dbPass888\" clientSecret=cliSec777",
			want:     "secret=[REDACTED] jwt_secret='[REDACTED]' db_password=\"[REDACTED]\" clientSecret=[REDACTED]",
			mustHide: []string{"topVal123", "jwtVal999", "dbPass888", "cliSec777"},
		},
		{
			name:     "uri_mysql",
			in:       "dsn=mysql://root:s3cr3tPass@10.0.0.1:3306/orders",
			want:     "dsn=mysql://root:[REDACTED]@10.0.0.1:3306/orders",
			mustHide: []string{"s3cr3tPass"},
			mustKeep: []string{"mysql://root:", "@10.0.0.1:3306/orders"},
		},
		{
			name:     "uri_postgres_and_postgresql",
			in:       "postgres://app:pgPass1@db.invalid:5432/a postgresql://app:pgPass2@db.invalid:5432/b",
			want:     "postgres://app:[REDACTED]@db.invalid:5432/a postgresql://app:[REDACTED]@db.invalid:5432/b",
			mustHide: []string{"pgPass1", "pgPass2"},
		},
		{
			name:     "uri_redis_empty_user_and_rediss",
			in:       "redis://:redisPass1@127.0.0.1:6379/0 rediss://default:redisPass2@cache.invalid:6380/1",
			want:     "redis://:[REDACTED]@127.0.0.1:6379/0 rediss://default:[REDACTED]@cache.invalid:6380/1",
			mustHide: []string{"redisPass1", "redisPass2"},
		},
		{
			name:     "uri_mongodb_and_amqp",
			in:       "mongodb://u:mongoPass@m.invalid:27017/db amqp://guest:mqPass123@mq.invalid:5672/",
			want:     "mongodb://u:[REDACTED]@m.invalid:27017/db amqp://guest:[REDACTED]@mq.invalid:5672/",
			mustHide: []string{"mongoPass", "mqPass123"},
		},
		{
			name:     "uri_http_and_https",
			in:       "http://proxyu:proxyPass@proxy.invalid:8080 https://gitu:gitPass99@git.invalid/org/repo.git",
			want:     "http://proxyu:[REDACTED]@proxy.invalid:8080 https://gitu:[REDACTED]@git.invalid/org/repo.git",
			mustHide: []string{"proxyPass", "gitPass99"},
		},
		{
			name:     "aws_access_key",
			in:       "aws_access_key_id=" + awsFixture,
			want:     "aws_access_key_id=[REDACTED_AWS_KEY]",
			mustHide: []string{awsFixture},
		},
		{
			name:     "github_tokens",
			in:       ghpFixture + " " + ghoFixture + " " + ghPatFixture,
			want:     "[REDACTED_GITHUB_TOKEN] [REDACTED_GITHUB_TOKEN] [REDACTED_GITHUB_TOKEN]",
			mustHide: []string{ghpFixture, ghoFixture, ghPatFixture},
		},
		{
			name:     "markdown_backtick_and_bold_kv",
			in:       "api_key: `secret123456` `password`: `db_pass_123456` **password**: db_pass_654321 **password:** db_pass_999999",
			want:     "api_key: `[REDACTED]` `password`: `[REDACTED]` **password**: [REDACTED] **password:** [REDACTED]",
			mustHide: []string{"secret123456", "db_pass_123456", "db_pass_654321", "db_pass_999999"},
		},
		{
			name:     "quoted_secret_with_spaces",
			in:       `password: "ab cd efgh1234" secret: 'xy zw 987654' next=ok`,
			want:     `password: "[REDACTED]" secret: '[REDACTED]' next=ok`,
			mustHide: []string{"ab cd efgh1234", "xy zw 987654"},
			mustKeep: []string{"next=ok"},
		},
		{
			name:     "authorization_basic_header",
			in:       `Authorization: Basic dXNlcjpwYXNzMTIz`,
			want:     `Authorization: Basic [REDACTED]`,
			mustHide: []string{"dXNlcjpwYXNzMTIz"},
		},
		{
			name:     "multi_pair_cookie_headers",
			in:       "发现 Cookie: a=1; JSESSIONID=supersecret，以及 Set-Cookie: s=1; sid=tok987654; Path=/; HttpOnly",
			want:     "发现 Cookie: [REDACTED]，以及 Set-Cookie: [REDACTED]",
			mustHide: []string{"JSESSIONID", "supersecret", "tok987654"},
			mustKeep: []string{"发现 ", "，以及 "},
		},
	}

	for _, tc := range redactCases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactSecrets(tc.in)
			if tc.want != "" && got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			for _, h := range tc.mustHide {
				if strings.Contains(got, h) {
					t.Fatalf("secret %q leaked in %q", h, got)
				}
			}
			for _, k := range tc.mustKeep {
				if !strings.Contains(got, k) {
					t.Fatalf("expected %q preserved in %q", k, got)
				}
			}
			// Idempotency check.
			if again := RedactSecrets(got); again != got {
				t.Fatalf("RedactSecrets not idempotent: first=%q second=%q", got, again)
			}
		})
	}

	// Non-sensitive prose, paths, counters, schema types and passwordless URLs must remain untouched.
	safeSamples := []string{
		`pwd: C:\samples\orders`,
		"token: 1200",
		"input_tokens: 123456 output_tokens: 654321",
		"secret: 请在环境变量中配置",
		"token: 令牌已过期，请重新登录",
		"secret: string",
		"password: boolean",
		"token: optional",
		"Basic authentication is disabled",
		"cookie: enabled",
		"bearer_token_env_var: DOCS_MCP_TOKEN",
		"https://example.invalid:8443/path?email=user@example.invalid",
		"redis://127.0.0.1:6379/0",
		"https://user@example.invalid/repo",
	}
	for _, sample := range safeSamples {
		if got := RedactSecrets(sample); got != sample {
			t.Errorf("non-secret sample was altered:\n in: %q\ngot: %q", sample, got)
		}
	}
}

func TestMaskBusinessMobileBoundaries(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		// Positive cases: must mask mobile numbers.
		{"plain_mobile", "13812345678", "138****5678"},
		{"dashed_mobile", "138-1234-5678", "138****5678"},
		{"spaced_mobile", "138 1234 5678", "138****5678"},
		{"attached_plus86", "+8613812345678", "+86138****5678"},
		{"attached_86", "8613812345678", "86138****5678"},
		{"spaced_plus86", "+86 138 1234 5678", "+86 138****5678"},
		{"dashed_plus86", "+86-138-1234-5678", "+86-138****5678"},
		{"underscore_prefix", "phone_13812345678", "phone_138****5678"},
		{"underscore_prefix_and_suffix", "user_phone_13812345678_ext", "user_phone_138****5678_ext"},
		{"underscore_86_prefix", "phone_8613812345678", "phone_86138****5678"},
		{"underscore_plus86_prefix", "phone_+8613812345678", "phone_+86138****5678"},
		{"chinese_adjacent", "联系电话13812345678和+8613912345678请核对", "联系电话138****5678和+86139****5678请核对"},
		{"comma_adjacent_pair", "13812345678,13912345678", "138****5678,139****5678"},
		{"underscore_adjacent_pair", "13812345678_13912345678", "138****5678_139****5678"},
		{"prefix_digits_then_mobile", "138 13812345678", "138 138****5678"},
		{"code86_dash_mobile", "code86-13812345678", "code86-138****5678"},
		{"mobile_email", "13812345678@example.org", "***@example.org"},

		// Negative cases: order IDs, trace IDs, and non-mobile numbers must stay intact.
		{"order_id_attached_13_digits", "ORD1381234567890", "ORD1381234567890"},
		{"order_id_dashed_13_digits", "ORD-1381234567890", "ORD-1381234567890"},
		{"order_id_underscored_13_digits", "ORD_1381234567890", "ORD_1381234567890"},
		{"order_id_attached_11_digits", "ORD13812345678", "ORD13812345678"},
		{"order_id_attached_86", "ORD8613812345678", "ORD8613812345678"},
		{"trace_id_long", "trace_id=138123456789012345", "trace_id=138123456789012345"},
		{"digits_12", "138123456789", "138123456789"},
		{"digits_86_plus_12", "86138123456789", "86138123456789"},
		{"digits_186_prefix_14", "18613812345678", "18613812345678"},
		{"digits_986_prefix_14", "98613812345678", "98613812345678"},
		{"digits_15_order", "202613812345678", "202613812345678"},
		{"alnum_suffix", "13812345678abc", "13812345678abc"},
		{"alnum_prefix", "a13812345678", "a13812345678"},
		{"too_short_10", "1381234567", "1381234567"},
		{"invalid_prefix_12", "12812345678", "12812345678"},

		// Mixed realistic message.
		{
			name: "mixed_order_and_mobiles",
			in:   "订单 ORD1381234567890 异常，联系人 phone_13812345678 / +8613912345678 / 8615012345678",
			want: "订单 ORD1381234567890 异常，联系人 phone_138****5678 / +86139****5678 / 86150****5678",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := MaskBusiness(tc.in)
			if got != tc.want {
				t.Fatalf("MaskBusiness(%q) = %q, want %q", tc.in, got, tc.want)
			}
			if again := MaskBusiness(got); again != got {
				t.Fatalf("MaskBusiness not idempotent: first=%q second=%q", got, again)
			}
		})
	}
}

func TestOutboundPacerPrunesExpiredChats(t *testing.T) {
	p := NewOutboundPacer(20, 900)
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	// Populate more than pacerPruneThreshold distinct chats at t0.
	const staleCount = 300
	for i := 0; i < staleCount; i++ {
		chat := fmt.Sprintf("stale-chat-%d", i)
		if d := p.reserveOrDelay(chat, t0, false); d != 0 {
			t.Fatalf("unexpected delay for %s: %v", chat, d)
		}
	}
	// Add 2 active chats 30s later.
	tActive := t0.Add(30 * time.Second)
	for _, chat := range []string{"active-1", "active-2"} {
		if d := p.reserveOrDelay(chat, tActive, false); d != 0 {
			t.Fatalf("unexpected delay for %s: %v", chat, d)
		}
	}

	// At t0+70s: stale chats expired from the 1-minute window, active chats are still within 1 minute.
	// Triggering reserveOrDelay should prune stale minHits while retaining active chats and hourly hits.
	tMinPrune := t0.Add(70 * time.Second)
	if d := p.reserveOrDelay("fresh-min", tMinPrune, false); d != 0 {
		t.Fatalf("unexpected delay for fresh-min: %v", d)
	}
	p.mu.Lock()
	minLen := len(p.minHits)
	hrLen := len(p.hrHits)
	_, hasActive1 := p.minHits["active-1"]
	_, hasActive2 := p.minHits["active-2"]
	_, hasStale0 := p.minHits["stale-chat-0"]
	p.mu.Unlock()
	if minLen != 3 || !hasActive1 || !hasActive2 || hasStale0 {
		t.Fatalf("expected stale minHits pruned leaving 3 active keys, got len=%d active1=%v active2=%v stale0=%v", minLen, hasActive1, hasActive2, hasStale0)
	}
	if hrLen != staleCount+3 {
		t.Fatalf("expected hrHits preserved within 1-hour window, got len=%d want %d", hrLen, staleCount+3)
	}

	// At t0+62m: all earlier entries expired from the 1-hour window too.
	tHrPrune := t0.Add(62 * time.Minute)
	if d := p.reserveOrDelay("fresh-hr", tHrPrune, false); d != 0 {
		t.Fatalf("unexpected delay for fresh-hr: %v", d)
	}
	p.mu.Lock()
	hrLenAfter := len(p.hrHits)
	_, hasFreshHr := p.hrHits["fresh-hr"]
	p.mu.Unlock()
	if hrLenAfter != 1 || !hasFreshHr {
		t.Fatalf("expected stale hrHits pruned leaving only fresh-hr, got len=%d hasFresh=%v", hrLenAfter, hasFreshHr)
	}
}

func TestStripLeadingMentionPreservesProseAndInteriorMentions(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"wecom_slash_path", "@研发助手\u2005请排查 /api/v1/orders 报错", "请排查 /api/v1/orders 报错"},
		{"wecom_slash_cmd_in_prose", "@研发助手\u2005有人问 /off 会不会影响别的人群", "有人问 /off 会不会影响别的人群"},
		{"wecom_faq_in_prose", "@研发助手\u2005什么是 /faq clear", "什么是 /faq clear"},
		{"ascii_space_slash_in_prose", "@研发助手 有人问 /off 会不会影响别的人群", "有人问 /off 会不会影响别的人群"},
		{"wecom_spaced_bot_name_cmd", "@Claude Code\u2005/init orders main", "/init orders main"},
		{"wecom_spaced_bot_name_only", "@Claude Code\u2005", ""},
		{"wecom_preserves_interior_mention", "@研发助手\u2005请问 @同事\u2005在吗", "请问 @同事\u2005在吗"},
		{"ascii_preserves_interior_wecom_mention", "@研发助手 请问 @同事\u2005在吗", "请问 @同事\u2005在吗"},
		{"ascii_slash_cmd", "@研发助手 /init orders feat/v1", "/init orders feat/v1"},
		{"tight_bot_id_cmd", "@bot123/on", "/on"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := StripLeadingMention(tc.raw, "bot123", ""); got != tc.want {
				t.Fatalf("StripLeadingMention(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestMaskBusinessIdentityBoundaries(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"id_110101199001011234", "id_[证件号已隐藏]"},
		{"110101199001011234_bak", "[证件号已隐藏]_bak"},
		{"身份证11010119900101123X核对", "身份证[证件号已隐藏]核对"},
		{"ORD110101199001011234", "ORD110101199001011234"},
		{"11010119900101123456", "11010119900101123456"},
	}
	for _, tc := range cases {
		if got := MaskBusiness(tc.in); got != tc.want {
			t.Fatalf("MaskBusiness(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestParseContentDispositionAndHop1MetadataBlock(t *testing.T) {
	cdCases := []struct {
		header string
		want   string
	}{
		{`attachment; filename="c++_report+v2.pdf"`, "c++_report+v2.pdf"},
		{`attachment; filename*=UTF-8'zh-CN'%E6%B5%8B%E8%AF%95+1.txt`, "测试+1.txt"},
		{`attachment; filename*=UTF-8''foo%20bar+baz.txt`, "foo bar+baz.txt"},
		{`attachment; filename="a;b+c.txt"; size=12`, "a;b+c.txt"},
	}
	for _, tc := range cdCases {
		if got := ParseContentDispositionFilename(tc.header); got != tc.want {
			t.Fatalf("ParseContentDispositionFilename(%q) = %q, want %q", tc.header, got, tc.want)
		}
	}

	for _, badIP := range []string{"169.254.169.254", "fe80::1", "0.0.0.0"} {
		_, _, _, err := downloadMedia(context.Background(), "https://meta.example.invalid/file.bin", "", "a.bin", mediaDownloadOptions{
			skipProxy: true,
			lookupIP: func(_ context.Context, _ string) ([]net.IPAddr, error) {
				return []net.IPAddr{{IP: net.ParseIP(badIP)}}, nil
			},
		})
		if err == nil || !strings.Contains(err.Error(), "restricted IP") {
			t.Fatalf("hop-1 DNS to %s should be blocked, got %v", badIP, err)
		}
	}
}
