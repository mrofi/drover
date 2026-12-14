package main

import (
	"encoding/base64"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// send makes a request through the load balancer with the given headers and returns the response, body read.
func (h *harness) send(method, path string, body string, hdr map[string]string) (*http.Response, string) {
	h.t.Helper()
	var rd *strings.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	var req *http.Request
	if rd != nil {
		req, _ = http.NewRequest(method, h.app+path, rd)
	} else {
		req, _ = http.NewRequest(method, h.app+path, nil)
	}
	for k, v := range hdr {
		if k == "Host" {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	var sb strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		sb.Write(buf[:n])
		if err != nil {
			break
		}
	}
	return resp, strings.TrimSpace(sb.String())
}

func basicAuth(user, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
}

func TestSecurityAuth(t *testing.T) {
	t.Setenv("TEST_API_KEY", "key-from-env")
	h := startDrover(t, func(c *Config) {
		c.Apps[0].Security = &SecurityConfig{Auth: &AuthConfig{
			Headers: []HeaderAuth{{Name: "x-api-key", Values: []string{"k1", "env:TEST_API_KEY"}}},
			Bearer:  []string{"tok"},
			Exempt:  []string{"/health", "/public/*"},
		}}
	})
	cases := []struct {
		name string
		hdr  map[string]string
		path string
		code int
	}{
		{"nothing", nil, "/", 401},
		{"header key", map[string]string{"X-Api-Key": "k1"}, "/", 200},
		{"header key from env", map[string]string{"X-Api-Key": "key-from-env"}, "/", 200},
		{"wrong key", map[string]string{"X-Api-Key": "k2"}, "/", 401},
		{"bearer", map[string]string{"Authorization": "Bearer tok"}, "/", 200},
		{"bearer lowercase scheme", map[string]string{"Authorization": "bearer tok"}, "/", 200},
		{"wrong bearer", map[string]string{"Authorization": "Bearer nope"}, "/", 401},
		{"exempt exact", nil, "/health", 200},
		{"exempt prefix", nil, "/public/x", 200},
		{"not exempt: only the exact path", nil, "/health/x", 401},
	}
	for _, c := range cases {
		resp, body := h.send("GET", c.path, "", c.hdr)
		if resp.StatusCode != c.code {
			t.Errorf("%s: %s -> %d %q, want %d", c.name, c.path, resp.StatusCode, body, c.code)
		}
		if c.code == 401 && !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), "Bearer") {
			t.Errorf("%s: WWW-Authenticate %q", c.name, resp.Header.Get("WWW-Authenticate"))
		}
	}
	// The credentials are removed before the request reaches the app.
	if _, body := h.send("GET", "/header?name=X-Api-Key", "", map[string]string{"X-Api-Key": "k1"}); body != "" {
		t.Fatalf("the app received X-Api-Key %q", body)
	}
	_, metrics := h.do("GET", "/metrics", nil)
	if !strings.Contains(metrics, `drover_security_rejections_total{app="web",reason="auth"}`) {
		t.Fatalf("no auth rejections in the metrics:\n%s", metrics)
	}
}

func TestSecurityAuthModeAllAndBasic(t *testing.T) {
	h := startDrover(t, func(c *Config) {
		c.Apps[0].Security = &SecurityConfig{Auth: &AuthConfig{Mode: "all", PassCredentials: true, Realm: "admin area",
			Headers: []HeaderAuth{{Name: "X-Tenant-Key", Values: []string{"t1"}}},
			Basic:   []BasicUser{{User: "admin", Password: "s3cret"}},
		}}
	})
	both := map[string]string{"X-Tenant-Key": "t1", "Authorization": basicAuth("admin", "s3cret")}
	if resp, body := h.send("GET", "/header?name=X-Tenant-Key", "", both); resp.StatusCode != 200 || body != "t1" {
		t.Fatalf("both credentials, pass_credentials: %d %q", resp.StatusCode, body)
	}
	for name, hdr := range map[string]map[string]string{
		"only the header":  {"X-Tenant-Key": "t1"},
		"only basic":       {"Authorization": basicAuth("admin", "s3cret")},
		"wrong password":   {"X-Tenant-Key": "t1", "Authorization": basicAuth("admin", "nope")},
		"unknown user":     {"X-Tenant-Key": "t1", "Authorization": basicAuth("root", "s3cret")},
		"basic not base64": {"X-Tenant-Key": "t1", "Authorization": "Basic %%%"},
	} {
		resp, _ := h.send("GET", "/", "", hdr)
		if resp.StatusCode != 401 {
			t.Errorf("%s: %d, want 401", name, resp.StatusCode)
		}
		if got := resp.Header.Get("WWW-Authenticate"); got != `Basic realm="admin area", charset="UTF-8"` {
			t.Errorf("%s: WWW-Authenticate %q", name, got)
		}
	}
}

func TestSecurityIPAndProxies(t *testing.T) {
	h := startDrover(t, func(c *Config) {
		c.Apps[0].Security = &SecurityConfig{TrustedProxies: []string{"127.0.0.1"},
			Allow: []string{"10.0.0.0/8", "127.0.0.1"}, Deny: []string{"10.6.6.6"}}
	})
	for xff, want := range map[string]int{
		"":                    200, // the test itself, 127.0.0.1
		"10.1.2.3":            200,
		"10.6.6.6":            403, // denied wins over allowed
		"192.0.2.1":           403, // not allowed
		"192.0.2.1, 10.1.2.3": 200, // the rightmost untrusted hop counts; what a client wrote left of it does not
		"10.1.2.3, 192.0.2.1": 403,
		"garbage, 10.1.2.3":   200,
	} {
		hdr := map[string]string{}
		if xff != "" {
			hdr["X-Forwarded-For"] = xff
		}
		if resp, body := h.send("GET", "/", "", hdr); resp.StatusCode != want {
			t.Errorf("X-Forwarded-For %q: %d %q, want %d", xff, resp.StatusCode, body, want)
		}
	}
}

func TestClientIP(t *testing.T) {
	g, err := compileSecurity("x", &SecurityConfig{TrustedProxies: []string{"10.0.0.0/8"}})
	if err != nil {
		t.Fatal(err)
	}
	cf, _ := compileSecurity("x", &SecurityConfig{TrustedProxies: []string{"10.0.0.1"}, ClientIPHeader: "cf-connecting-ip"})
	for _, c := range []struct {
		g      *guard
		remote string
		hdr    http.Header
		want   string
	}{
		{g, "192.0.2.9:1", http.Header{"X-Forwarded-For": {"1.1.1.1"}}, "192.0.2.9"}, // not a trusted proxy: header ignored
		{g, "10.0.0.1:1", http.Header{"X-Forwarded-For": {"1.1.1.1"}}, "1.1.1.1"},
		{g, "10.0.0.1:1", http.Header{"X-Forwarded-For": {"1.1.1.1, 10.2.2.2"}}, "1.1.1.1"}, // two proxies deep
		{g, "10.0.0.1:1", http.Header{"X-Forwarded-For": {"1.1.1.1", "2.2.2.2"}}, "2.2.2.2"},
		{g, "10.0.0.1:1", nil, "10.0.0.1"},
		{g, "[::ffff:10.0.0.1]:1", http.Header{"X-Forwarded-For": {"1.1.1.1"}}, "1.1.1.1"},
		{cf, "10.0.0.1:1", http.Header{"Cf-Connecting-Ip": {"3.3.3.3"}, "X-Forwarded-For": {"1.1.1.1"}}, "3.3.3.3"},
		{cf, "10.0.0.2:1", http.Header{"Cf-Connecting-Ip": {"3.3.3.3"}}, "10.0.0.2"},
	} {
		r := &http.Request{RemoteAddr: c.remote, Header: c.hdr}
		if got := c.g.clientIP(r); got != netip.MustParseAddr(c.want) {
			t.Errorf("%s %v: %s, want %s", c.remote, c.hdr, got, c.want)
		}
	}
}

func TestSecurityRateLimitBodyAndConcurrency(t *testing.T) {
	h := startDrover(t, func(c *Config) {
		c.Apps[0].Security = &SecurityConfig{
			RateLimit: &RateLimitConfig{Requests: 3, Per: Duration(time.Hour), By: "header:X-Client"},
			MaxBody:   100,
		}
	})
	for i := 0; i < 3; i++ {
		if resp, _ := h.send("GET", "/", "", map[string]string{"X-Client": "a"}); resp.StatusCode != 200 {
			t.Fatalf("request %d of client a: %d", i, resp.StatusCode)
		}
	}
	resp, _ := h.send("GET", "/", "", map[string]string{"X-Client": "a"})
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("4th request of client a: %d Retry-After %q, want 429 with Retry-After", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if resp, _ := h.send("GET", "/", "", map[string]string{"X-Client": "b"}); resp.StatusCode != 200 {
		t.Fatalf("client b is limited by a's requests: %d", resp.StatusCode)
	}

	if resp, body := h.send("POST", "/body", strings.Repeat("x", 100), map[string]string{"X-Client": "c"}); resp.StatusCode != 200 || body != "100" {
		t.Fatalf("a body of exactly max_body: %d %q", resp.StatusCode, body)
	}
	if resp, _ := h.send("POST", "/body", strings.Repeat("x", 101), map[string]string{"X-Client": "c"}); resp.StatusCode != 413 {
		t.Fatalf("a body over max_body: %d, want 413", resp.StatusCode)
	}

	// max_concurrent, set live: of 6 slow requests at once with a cap of 2, some get 503.
	if code, body := h.do("PUT", "/apps/web/security", strings.NewReader(`{"max_concurrent":2}`)); code != 200 {
		t.Fatalf("PUT security: %d %s", code, body)
	}
	var mu sync.Mutex
	codes := map[int]int{}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, _ := h.send("GET", "/slow", "", nil)
			mu.Lock()
			codes[r.StatusCode]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if codes[200] < 2 || codes[503] == 0 || codes[200]+codes[503] != 6 {
		t.Fatalf("6 slow requests with max_concurrent 2: %v", codes)
	}
}

func TestLimiter(t *testing.T) {
	l := newLimiter(1, 2) // 1 per second, bursts of 2
	now := time.Now()
	for i, want := range []bool{true, true, false} {
		if ok, _ := l.allow("k", now); ok != want {
			t.Fatalf("request %d: %v", i, ok)
		}
	}
	if ok, wait := l.allow("k", now.Add(500*time.Millisecond)); ok || wait <= 0 || wait > time.Second {
		t.Fatalf("half a second later: ok %v, wait %s", ok, wait)
	}
	if ok, _ := l.allow("k", now.Add(1500*time.Millisecond)); !ok {
		t.Fatal("a token should be back after a second")
	}
	l.allow("idle", now)
	l.sweep(now.Add(10 * time.Second))
	if len(l.buckets) != 0 {
		t.Fatalf("buckets that would be full again were kept: %d", len(l.buckets))
	}
}

func TestSecurityHeadersAndCORS(t *testing.T) {
	h := startDrover(t, func(c *Config) {
		c.Apps[0].Security = &SecurityConfig{SecureHeaders: true, Headers: map[string]string{"strict-transport-security": "max-age=600"},
			Auth: &AuthConfig{Bearer: []string{"tok"}},
			CORS: &CORSConfig{Origins: []string{"https://app.example"}, Credentials: true, MaxAge: Duration(10 * time.Minute), Expose: []string{"X-Total"}}}
	})
	ok := map[string]string{"Authorization": "Bearer tok", "Origin": "https://app.example"}
	resp, _ := h.send("GET", "/frame", "", ok)
	if resp.StatusCode != 200 || resp.Header.Values("X-Frame-Options")[0] != "SAMEORIGIN" || len(resp.Header.Values("X-Frame-Options")) != 1 {
		t.Fatalf("X-Frame-Options: %d %v, want only drover's SAMEORIGIN", resp.StatusCode, resp.Header.Values("X-Frame-Options"))
	}
	if v := resp.Header.Values("Access-Control-Allow-Origin"); len(v) != 1 || v[0] != "https://app.example" {
		t.Fatalf("Access-Control-Allow-Origin %v: want only the allowed origin, not the app's", v)
	}
	if resp.Header.Get("Strict-Transport-Security") != "max-age=600" || resp.Header.Get("X-Content-Type-Options") != "nosniff" ||
		resp.Header.Get("Access-Control-Allow-Credentials") != "true" || resp.Header.Get("Access-Control-Expose-Headers") != "X-Total" {
		t.Fatalf("headers: %v", resp.Header)
	}
	// A preflight is answered without credentials; one from another origin is refused.
	resp, _ = h.send("OPTIONS", "/", "", map[string]string{"Origin": "https://app.example",
		"Access-Control-Request-Method": "PUT", "Access-Control-Request-Headers": "authorization, content-type"})
	if resp.StatusCode != 204 || !strings.Contains(resp.Header.Get("Access-Control-Allow-Methods"), "PUT") ||
		resp.Header.Get("Access-Control-Allow-Headers") != "authorization, content-type" || resp.Header.Get("Access-Control-Max-Age") != "600" {
		t.Fatalf("preflight: %d %v", resp.StatusCode, resp.Header)
	}
	resp, _ = h.send("OPTIONS", "/", "", map[string]string{"Origin": "https://evil.example", "Access-Control-Request-Method": "GET"})
	if resp.StatusCode != 403 {
		t.Fatalf("preflight from another origin: %d", resp.StatusCode)
	}
	// A 401 carries the CORS and security headers too, so a page can read why it failed.
	resp, _ = h.send("GET", "/", "", map[string]string{"Origin": "https://app.example"})
	if resp.StatusCode != 401 || resp.Header.Get("Access-Control-Allow-Origin") != "https://app.example" || resp.Header.Get("X-Frame-Options") != "SAMEORIGIN" {
		t.Fatalf("401: %d %v", resp.StatusCode, resp.Header)
	}
}

func TestSecurityThroughTheAPI(t *testing.T) {
	h := startDrover(t, nil)
	get := func() string {
		_, body := h.do("GET", "/apps/web/security", nil)
		return body
	}
	if b := get(); !strings.Contains(b, `"source":"config"`) {
		t.Fatalf("GET with nothing set: %s", b)
	}
	code, body := h.do("PUT", "/apps/web/security", strings.NewReader(`{"auth":{"bearer":["tok","env:HOME"]},"deny":["192.0.2.1"]}`))
	if code != 200 || !strings.Contains(body, `"source":"api"`) || !strings.Contains(body, `["***","env:HOME"]`) || strings.Contains(body, `"tok"`) {
		t.Fatalf("PUT: %d %s; want source api and the literal token hidden", code, body)
	}
	if resp, _ := h.send("GET", "/", "", nil); resp.StatusCode != 401 {
		t.Fatalf("right after PUT, no token: %d", resp.StatusCode)
	}
	// A patch keeps what it does not name, the secrets included.
	if code, body := h.do("PATCH", "/apps/web/security", strings.NewReader(`{"rate_limit":{"requests":100,"per":"1m"}}`)); code != 200 {
		t.Fatalf("PATCH: %d %s", code, body)
	}
	if resp, _ := h.send("GET", "/", "", map[string]string{"Authorization": "Bearer tok"}); resp.StatusCode != 200 {
		t.Fatalf("after a patch the token no longer works: %d", resp.StatusCode)
	}
	saved, err := os.ReadFile(filepath.Join(h.d.cfg.Data, "web", "security.json"))
	if err != nil || !strings.Contains(string(saved), `"per": "1m0s"`) {
		t.Fatalf("saved: %v %s", err, saved)
	}
	if fi, _ := os.Stat(filepath.Join(h.d.cfg.Data, "web", "security.json")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("security.json mode %v, want 0600", fi.Mode().Perm())
	}
	// Refused: unknown keys, the *** placeholder sent back, a variable that is not set, nonsense.
	for _, bad := range []string{`{"nope":1}`, `{"auth":{"bearer":["***"]}}`, `{"auth":{"bearer":["env:DROVER_NOT_SET_X"]}}`,
		`{"allow":["300.1.1.1"]}`, `{"auth":{"mode":"all","bearer":["a"],"basic":[{"user":"u","password":"p"}]}}`,
		`{"rate_limit":{"requests":0}}`, `{"cors":{"origins":["https://x.example/path"]}}`, `{"max_body":"lots"}`} {
		if code, body := h.do("PUT", "/apps/web/security", strings.NewReader(bad)); code != 400 {
			t.Errorf("PUT %s: %d %s, want 400", bad, code, body)
		}
	}
	if resp, _ := h.send("GET", "/", "", map[string]string{"Authorization": "Bearer tok"}); resp.StatusCode != 200 {
		t.Fatalf("a refused change changed the security: %d", resp.StatusCode)
	}
	// A new App on the same data directory (drover restarting) picks the saved security up.
	a2, err := newApp(h.d.apps[0].cfg, h.d.cfg.Data, h.d.cfg.Cache, 10)
	if err != nil || !a2.secOverride || a2.guard.Load().limiter == nil {
		t.Fatalf("after a restart: err %v, override %v", err, a2 != nil && a2.secOverride)
	}
	if code, body := h.do("DELETE", "/apps/web/security", nil); code != 200 || !strings.Contains(body, `"source":"config"`) {
		t.Fatalf("DELETE: %d %s", code, body)
	}
	if resp, _ := h.send("GET", "/", "", nil); resp.StatusCode != 200 {
		t.Fatalf("after DELETE: %d", resp.StatusCode)
	}
}

func TestSecurityConfigParsing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "drover.yaml")
	os.WriteFile(path, []byte(`
apps:
  - name: web
    command: ./app --port {port}
    listen: ":8080"
    security:
      trusted_proxies: [10.0.0.0/8]
      allow: [192.0.2.0/24]
      auth:
        mode: any
        headers:
          - name: X-Api-Key
            values: [k1]
        basic:
          - {user: admin, password: "env:ADMIN_PW"}
        exempt: [/health]
      rate_limit: {requests: 100, per: 1m, burst: 20, by: ip}
      max_body: 10MB
      max_concurrent: 50
      secure_headers: true
      cors: {origins: ["*"], max_age: 10m}
`), 0o644)
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	s := cfg.Apps[0].Security
	if s.MaxBody != 10<<20 || time.Duration(s.RateLimit.Per) != time.Minute || s.Auth.Basic[0].Password != "env:ADMIN_PW" || s.MaxConcurrent != 50 {
		t.Fatalf("parsed: %+v %+v", s, s.RateLimit)
	}
	if _, err := compileSecurity("web", s); err == nil || !strings.Contains(err.Error(), "ADMIN_PW") {
		t.Fatalf("a missing env: secret must be refused, got %v", err)
	}
	t.Setenv("ADMIN_PW", "pw")
	if _, err := compileSecurity("web", s); err != nil {
		t.Fatal(err)
	}
	for in, want := range map[string]int64{"512": 512, "1k": 1024, "10MB": 10 << 20, "2MiB": 2 << 20, "1G": 1 << 30} {
		var b ByteSize
		if err := b.parse(in); err != nil || int64(b) != want {
			t.Errorf("%s: %d %v, want %d", in, b, err, want)
		}
	}
	// The redacted copy hides secrets and leaves the original alone.
	r := s.redacted()
	if r.Auth.Headers[0].Values[0] != "***" || r.Auth.Basic[0].Password != "env:ADMIN_PW" || s.Auth.Headers[0].Values[0] != "k1" {
		t.Fatalf("redacted %+v, original %+v", r.Auth, s.Auth)
	}
}
