package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gopkg.in/yaml.v3"
)

// SecurityConfig is what an app's load balancer checks before a request reaches an instance, and what it adds
// to responses. Every part is optional; an empty one lets every request through as before. In order:
// client IP (deny, then allow), CORS preflight, auth, rate limit, body size, concurrency.
type SecurityConfig struct {
	// TrustedProxies are the addresses (CIDR or single IP) whose client IP header is believed. A request
	// from anywhere else is judged by the address it connects from.
	TrustedProxies []string `yaml:"trusted_proxies" json:"trusted_proxies,omitempty"`
	// ClientIPHeader holds the client IP when a trusted proxy sends the request. Default X-Forwarded-For,
	// read from the right, skipping trusted proxies. Another header (CF-Connecting-IP, X-Real-IP) is taken as is.
	ClientIPHeader string `yaml:"client_ip_header" json:"client_ip_header,omitempty"`
	// Allow, when not empty, lets only these client addresses in. Deny is checked first and always wins.
	Allow []string `yaml:"allow" json:"allow,omitempty"`
	Deny  []string `yaml:"deny" json:"deny,omitempty"`

	Auth      *AuthConfig      `yaml:"auth" json:"auth,omitempty"`
	RateLimit *RateLimitConfig `yaml:"rate_limit" json:"rate_limit,omitempty"`
	// MaxBody is the largest request body: 10MB, 512KiB or a number of bytes. Larger ones get 413.
	MaxBody ByteSize `yaml:"max_body" json:"max_body,omitempty"`
	// MaxConcurrent caps the requests open on the app at once (WebSockets included); more get 503.
	MaxConcurrent int `yaml:"max_concurrent" json:"max_concurrent,omitempty"`
	// SecureHeaders adds X-Content-Type-Options, X-Frame-Options and Referrer-Policy to every response.
	SecureHeaders bool `yaml:"secure_headers" json:"secure_headers,omitempty"`
	// Headers are set on every response, replacing the app's own header of the same name.
	Headers map[string]string `yaml:"headers" json:"headers,omitempty"`
	CORS    *CORSConfig       `yaml:"cors" json:"cors,omitempty"`
}

// AuthConfig lists the credentials a request may carry. Secret values may be written as env:NAME to read them
// from drover's environment.
type AuthConfig struct {
	// Mode "any" (default): one of the methods below is enough. "all": every one is needed.
	// Each entry of headers counts as one method, bearer as one, basic as one.
	Mode    string       `yaml:"mode" json:"mode,omitempty"`
	Headers []HeaderAuth `yaml:"headers" json:"headers,omitempty"`
	// Bearer tokens, for Authorization: Bearer <token>.
	Bearer []string `yaml:"bearer" json:"bearer,omitempty"`
	// Basic users, for Authorization: Basic. A browser asks for them.
	Basic []BasicUser `yaml:"basic" json:"basic,omitempty"`
	// Realm shown by the browser's login prompt. Default: the app's name.
	Realm string `yaml:"realm" json:"realm,omitempty"`
	// PassCredentials sends the checked headers on to the app. Default: they are removed first.
	PassCredentials bool `yaml:"pass_credentials" json:"pass_credentials,omitempty"`
	// Exempt paths need no credentials: /health exactly, or /public/* for everything under /public/.
	Exempt []string `yaml:"exempt" json:"exempt,omitempty"`
}

type HeaderAuth struct {
	Name   string   `yaml:"name" json:"name"`
	Values []string `yaml:"values" json:"values"`
}

type BasicUser struct {
	User     string `yaml:"user" json:"user"`
	Password string `yaml:"password" json:"password"`
}

// RateLimitConfig is a token bucket per client: Requests per Per on average, with bursts up to Burst.
type RateLimitConfig struct {
	Requests int      `yaml:"requests" json:"requests"`
	Per      Duration `yaml:"per" json:"per,omitempty"` // default 1s
	// Burst defaults to Requests.
	Burst int `yaml:"burst" json:"burst,omitempty"`
	// By "ip" (default) or "header:Name", e.g. header:X-Api-Key; a request without the header counts by IP.
	By string `yaml:"by" json:"by,omitempty"`
}

type CORSConfig struct {
	// Origins allowed, like https://app.example.com, or "*" for any.
	Origins []string `yaml:"origins" json:"origins"`
	// Methods allowed in a preflight. Default GET, HEAD, POST, PUT, PATCH, DELETE.
	Methods []string `yaml:"methods" json:"methods,omitempty"`
	// Headers allowed in a preflight. Default: whatever the browser asks for.
	Headers []string `yaml:"headers" json:"headers,omitempty"`
	// Expose lists response headers the page's script may read.
	Expose      []string `yaml:"expose" json:"expose,omitempty"`
	Credentials bool     `yaml:"credentials" json:"credentials,omitempty"`
	MaxAge      Duration `yaml:"max_age" json:"max_age,omitempty"`
}

// Duration reads "30s" from YAML and JSON alike, and writes it back that way.
type Duration time.Duration

func (d *Duration) parse(s string) error {
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("%q is not a duration like 30s", s)
	}
	*d = Duration(v)
	return nil
}

func (d *Duration) UnmarshalYAML(n *yaml.Node) error { return d.parse(n.Value) }
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return errors.New("a duration must be a string like 30s")
	}
	return d.parse(s)
}
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

// ByteSize reads 10MB, 512KiB, 1G or a plain number of bytes.
type ByteSize int64

var sizeRe = regexp.MustCompile(`^(?i)\s*(\d+)\s*([kmgt]?)(i?b?)\s*$`)

func (b *ByteSize) parse(s string) error {
	m := sizeRe.FindStringSubmatch(s)
	if m == nil {
		return fmt.Errorf("%q is not a size like 10MB", s)
	}
	n, _ := strconv.ParseInt(m[1], 10, 64)
	shift := 0
	if m[2] != "" {
		shift = strings.Index("kmgt", strings.ToLower(m[2])) + 1
	}
	*b = ByteSize(n << (10 * shift))
	return nil
}

func (b *ByteSize) UnmarshalYAML(n *yaml.Node) error { return b.parse(n.Value) }
func (b *ByteSize) UnmarshalJSON(raw []byte) error {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return b.parse(s)
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err != nil || n < 0 {
		return errors.New("max_body must be a size like \"10MB\" or a number of bytes")
	}
	*b = ByteSize(n)
	return nil
}

// redacted is what the API shows: secrets written in the clear become "***"; env:NAME stays as it is.
const redactedSecret = "***"

func redact(v string) string {
	if strings.HasPrefix(v, "env:") {
		return v
	}
	return redactedSecret
}

func (s *SecurityConfig) redacted() *SecurityConfig {
	if s == nil {
		return nil
	}
	c := s.clone()
	if c.Auth != nil {
		for i := range c.Auth.Headers {
			for j, v := range c.Auth.Headers[i].Values {
				c.Auth.Headers[i].Values[j] = redact(v)
			}
		}
		for i, v := range c.Auth.Bearer {
			c.Auth.Bearer[i] = redact(v)
		}
		for i := range c.Auth.Basic {
			c.Auth.Basic[i].Password = redact(c.Auth.Basic[i].Password)
		}
	}
	return c
}

// clone copies the configuration deeply, through JSON, so a change to the copy never reaches the original.
func (s *SecurityConfig) clone() *SecurityConfig {
	if s == nil {
		return nil
	}
	raw, _ := json.Marshal(s)
	c := &SecurityConfig{}
	_ = json.Unmarshal(raw, c)
	return c
}

// guard is a SecurityConfig checked and ready to judge requests.
type guard struct {
	cfg     *SecurityConfig
	app     string
	trusted []netip.Prefix
	allow   []netip.Prefix
	deny    []netip.Prefix
	ipHdr   string

	authAll   bool
	hdrAuth   []hdrAuth
	bearer    [][32]byte
	basic     map[string][32]byte
	realm     string
	strip     []string // headers removed before forwarding
	exempt    []string
	exemptPre []string

	limiter *limiter
	limitBy string // header name, or "" for the client IP

	maxBody int64
	maxConc int64
	headers map[string]string
	cors    *corsPolicy
}

type hdrAuth struct {
	name   string
	values [][32]byte
}

type corsPolicy struct {
	any         bool
	origins     map[string]bool
	methods     string
	headers     string
	expose      string
	credentials bool
	maxAge      string
}

var originRe = regexp.MustCompile(`^https?://[^/\s]+$`)

var headerNameRe = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

// secret resolves env:NAME from drover's environment. A missing variable is an error: a guard that quietly
// accepted an empty key would let anyone in.
func secret(v string) ([32]byte, error) {
	if name, ok := strings.CutPrefix(v, "env:"); ok {
		val, set := os.LookupEnv(name)
		if !set || val == "" {
			return [32]byte{}, fmt.Errorf("environment variable %s is not set", name)
		}
		v = val
	}
	if v == "" {
		return [32]byte{}, errors.New("a secret may not be empty")
	}
	if v == redactedSecret {
		return [32]byte{}, errors.New(`"***" is how the API hides a secret: send the value itself or env:NAME`)
	}
	return sha256.Sum256([]byte(v)), nil
}

func prefixes(field string, in []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, s := range in {
		s = strings.TrimSpace(s)
		if p, err := netip.ParsePrefix(s); err == nil {
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(s)
		if err != nil {
			return nil, fmt.Errorf("%s: %q is not an IP address or CIDR", field, s)
		}
		out = append(out, netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()))
	}
	return out, nil
}

// compileSecurity checks a configuration and turns it into a guard. nil (or an empty one) gives a guard that
// lets everything through.
func compileSecurity(app string, s *SecurityConfig) (*guard, error) {
	g := &guard{app: app, cfg: s, ipHdr: "X-Forwarded-For"}
	if s == nil {
		return g, nil
	}
	var err error
	if g.trusted, err = prefixes("trusted_proxies", s.TrustedProxies); err != nil {
		return nil, err
	}
	if g.allow, err = prefixes("allow", s.Allow); err != nil {
		return nil, err
	}
	if g.deny, err = prefixes("deny", s.Deny); err != nil {
		return nil, err
	}
	if s.ClientIPHeader != "" {
		if !headerNameRe.MatchString(s.ClientIPHeader) {
			return nil, fmt.Errorf("client_ip_header %q is not a header name", s.ClientIPHeader)
		}
		g.ipHdr = http.CanonicalHeaderKey(s.ClientIPHeader)
	}
	if a := s.Auth; a != nil {
		if err := g.compileAuth(a); err != nil {
			return nil, fmt.Errorf("auth: %w", err)
		}
	}
	if r := s.RateLimit; r != nil {
		if r.Requests <= 0 {
			return nil, errors.New("rate_limit.requests must be more than 0")
		}
		per := time.Duration(r.Per)
		if per <= 0 {
			per = time.Second
		}
		burst := r.Burst
		if burst <= 0 {
			burst = r.Requests
		}
		switch by := r.By; {
		case by == "" || by == "ip":
		case strings.HasPrefix(by, "header:") && headerNameRe.MatchString(by[7:]):
			g.limitBy = http.CanonicalHeaderKey(by[7:])
		default:
			return nil, fmt.Errorf(`rate_limit.by %q: "ip" or "header:Name"`, by)
		}
		g.limiter = newLimiter(float64(r.Requests)/per.Seconds(), float64(burst))
	}
	if s.MaxBody < 0 || s.MaxConcurrent < 0 {
		return nil, errors.New("max_body and max_concurrent may not be negative")
	}
	g.maxBody, g.maxConc = int64(s.MaxBody), int64(s.MaxConcurrent)
	g.headers = map[string]string{}
	if s.SecureHeaders {
		g.headers["X-Content-Type-Options"] = "nosniff"
		g.headers["X-Frame-Options"] = "SAMEORIGIN"
		g.headers["Referrer-Policy"] = "strict-origin-when-cross-origin"
	}
	for k, v := range s.Headers {
		if !headerNameRe.MatchString(k) || strings.ContainsAny(v, "\r\n") {
			return nil, fmt.Errorf("headers: %q is not a valid header", k)
		}
		g.headers[http.CanonicalHeaderKey(k)] = v
	}
	if c := s.CORS; c != nil {
		if g.cors, err = compileCORS(c); err != nil {
			return nil, fmt.Errorf("cors: %w", err)
		}
	}
	return g, nil
}

func (g *guard) compileAuth(a *AuthConfig) error {
	switch a.Mode {
	case "", "any":
	case "all":
		g.authAll = true
	default:
		return fmt.Errorf(`mode %q: "any" or "all"`, a.Mode)
	}
	if len(a.Headers) == 0 && len(a.Bearer) == 0 && len(a.Basic) == 0 {
		return errors.New("give at least one of headers, bearer or basic (or leave auth out)")
	}
	if g.authAll && len(a.Bearer) > 0 && len(a.Basic) > 0 {
		return errors.New(`mode "all" cannot need both bearer and basic: they share the Authorization header`)
	}
	strip := map[string]bool{}
	for _, h := range a.Headers {
		if !headerNameRe.MatchString(h.Name) {
			return fmt.Errorf("headers: %q is not a header name", h.Name)
		}
		name := http.CanonicalHeaderKey(h.Name)
		if name == "Authorization" && (len(a.Bearer) > 0 || len(a.Basic) > 0) {
			return errors.New("headers: use bearer or basic for Authorization, not both")
		}
		if len(h.Values) == 0 {
			return fmt.Errorf("headers: %s has no values", name)
		}
		ha := hdrAuth{name: name}
		for _, v := range h.Values {
			sum, err := secret(v)
			if err != nil {
				return fmt.Errorf("headers: %s: %w", name, err)
			}
			ha.values = append(ha.values, sum)
		}
		g.hdrAuth = append(g.hdrAuth, ha)
		strip[name] = true
	}
	for _, v := range a.Bearer {
		sum, err := secret(v)
		if err != nil {
			return fmt.Errorf("bearer: %w", err)
		}
		g.bearer = append(g.bearer, sum)
		strip["Authorization"] = true
	}
	if len(a.Basic) > 0 {
		g.basic = map[string][32]byte{}
		for _, u := range a.Basic {
			if u.User == "" || strings.Contains(u.User, ":") {
				return fmt.Errorf("basic: user %q may not be empty or contain ':'", u.User)
			}
			sum, err := secret(u.Password)
			if err != nil {
				return fmt.Errorf("basic: %s: %w", u.User, err)
			}
			g.basic[u.User] = sum
		}
		strip["Authorization"] = true
	}
	g.realm = a.Realm
	if g.realm == "" {
		g.realm = g.app
	}
	if strings.ContainsAny(g.realm, "\"\r\n") {
		return errors.New("realm may not contain quotes or line breaks")
	}
	if !a.PassCredentials {
		for k := range strip {
			g.strip = append(g.strip, k)
		}
		sort.Strings(g.strip)
	}
	for _, p := range a.Exempt {
		if !strings.HasPrefix(p, "/") {
			return fmt.Errorf("exempt: %q must start with /", p)
		}
		if pre, ok := strings.CutSuffix(p, "*"); ok {
			g.exemptPre = append(g.exemptPre, pre)
		} else {
			g.exempt = append(g.exempt, p)
		}
	}
	return nil
}

func compileCORS(c *CORSConfig) (*corsPolicy, error) {
	p := &corsPolicy{origins: map[string]bool{}, credentials: c.Credentials}
	if len(c.Origins) == 0 {
		return nil, errors.New("origins is required")
	}
	for _, o := range c.Origins {
		if o == "*" {
			p.any = true
			continue
		}
		if !originRe.MatchString(o) {
			return nil, fmt.Errorf("origin %q: like https://app.example.com, without a path", o)
		}
		p.origins[strings.ToLower(o)] = true
	}
	methods := c.Methods
	if len(methods) == 0 {
		methods = []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE"}
	}
	p.methods = strings.ToUpper(strings.Join(methods, ", "))
	p.headers, p.expose = strings.Join(c.Headers, ", "), strings.Join(c.Expose, ", ")
	if c.MaxAge > 0 {
		p.maxAge = strconv.Itoa(int(time.Duration(c.MaxAge).Seconds()))
	}
	return p, nil
}

func (p *corsPolicy) allowed(origin string) bool {
	return origin != "" && (p.any || p.origins[strings.ToLower(origin)])
}

// clientIP is the address the request comes from, or the one a trusted proxy says it forwards for.
func (g *guard) clientIP(r *http.Request) netip.Addr {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}
	}
	peer = peer.Unmap()
	if !contains(g.trusted, peer) {
		return peer
	}
	values := r.Header.Values(g.ipHdr)
	if g.ipHdr != "X-Forwarded-For" {
		if len(values) > 0 {
			if a, err := netip.ParseAddr(strings.TrimSpace(values[len(values)-1])); err == nil {
				return a.Unmap()
			}
		}
		return peer
	}
	// From the right: the last address a trusted proxy added that is not itself a trusted proxy.
	var hops []string
	for _, v := range values {
		hops = append(hops, strings.Split(v, ",")...)
	}
	for i := len(hops) - 1; i >= 0; i-- {
		a, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			return peer // a hop that is not an address: nothing left of it can be believed
		}
		if a = a.Unmap(); !contains(g.trusted, a) {
			return a
		}
		peer = a
	}
	return peer
}

func contains(ps []netip.Prefix, a netip.Addr) bool {
	for _, p := range ps {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

func equalSum(got string, sum [32]byte) bool {
	h := sha256.Sum256([]byte(got))
	return subtle.ConstantTimeCompare(h[:], sum[:]) == 1
}

func anySum(got string, sums [][32]byte) bool {
	ok := false
	for _, s := range sums {
		ok = equalSum(got, s) || ok // no early exit: every value is compared
	}
	return ok
}

// authorized checks the request's credentials against every configured method.
func (g *guard) authorized(r *http.Request) bool {
	var results []bool
	for _, h := range g.hdrAuth {
		v := r.Header.Get(h.name)
		results = append(results, v != "" && anySum(v, h.values))
	}
	authz := r.Header.Get("Authorization")
	scheme, cred, _ := strings.Cut(authz, " ")
	if len(g.bearer) > 0 {
		results = append(results, strings.EqualFold(scheme, "Bearer") && cred != "" && anySum(strings.TrimSpace(cred), g.bearer))
	}
	if g.basic != nil {
		ok := false
		if strings.EqualFold(scheme, "Basic") {
			if raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(cred)); err == nil {
				user, pass, _ := strings.Cut(string(raw), ":")
				sum, known := g.basic[user]
				ok = equalSum(pass, sum) && known
			}
		}
		results = append(results, ok)
	}
	if len(results) == 0 {
		return true
	}
	all, some := true, false
	for _, ok := range results {
		all, some = all && ok, some || ok
	}
	if g.authAll {
		return all
	}
	return some
}

func (g *guard) exemptPath(path string) bool {
	for _, p := range g.exempt {
		if path == p {
			return true
		}
	}
	for _, p := range g.exemptPre {
		if strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

type guardKey struct{}

// Reasons a request is turned away, as drover_security_rejections_total gives them.
const (
	rejectIP          = "ip"
	rejectCORS        = "cors"
	rejectAuth        = "auth"
	rejectRate        = "rate_limit"
	rejectBody        = "max_body"
	rejectConcurrency = "max_concurrent"
)

// serve judges one request and passes it to next when it may go through. open counts the app's open
// requests for max_concurrent; it belongs to the app, so a change of configuration does not reset it.
func (g *guard) serve(w http.ResponseWriter, r *http.Request, open *atomic.Int64, reject func(string), next http.Handler) {
	if g.cfg == nil {
		next.ServeHTTP(w, r)
		return
	}
	for k, v := range g.headers {
		w.Header().Set(k, v)
	}
	ip := g.clientIP(r)
	if contains(g.deny, ip) || (len(g.allow) > 0 && !contains(g.allow, ip)) {
		reject(rejectIP)
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if g.cors != nil {
		origin := r.Header.Get("Origin")
		allowed := g.cors.allowed(origin)
		if allowed {
			g.cors.set(w.Header(), origin)
		}
		if r.Method == http.MethodOptions && origin != "" && r.Header.Get("Access-Control-Request-Method") != "" {
			if !allowed {
				reject(rejectCORS)
				http.Error(w, "origin not allowed", http.StatusForbidden)
				return
			}
			g.cors.preflight(w.Header(), r)
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	if (g.hdrAuth != nil || g.bearer != nil || g.basic != nil) && !g.exemptPath(r.URL.Path) {
		if !g.authorized(r) {
			reject(rejectAuth)
			if g.basic != nil {
				w.Header().Set("WWW-Authenticate", `Basic realm="`+g.realm+`", charset="UTF-8"`)
			} else if g.bearer != nil {
				w.Header().Set("WWW-Authenticate", `Bearer realm="`+g.realm+`"`)
			}
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		for _, h := range g.strip {
			r.Header.Del(h)
		}
	}
	if g.limiter != nil {
		key := ""
		if g.limitBy != "" {
			if v := r.Header.Get(g.limitBy); v != "" {
				key = "h:" + v
			}
		}
		if key == "" {
			key = "ip:" + ip.String()
		}
		if ok, wait := g.limiter.allow(key, time.Now()); !ok {
			reject(rejectRate)
			w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		}
	}
	if g.maxBody > 0 {
		if r.ContentLength > g.maxBody {
			reject(rejectBody)
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		if r.Body != nil && r.Body != http.NoBody {
			r.Body = http.MaxBytesReader(w, r.Body, g.maxBody)
		}
	}
	if g.maxConc > 0 {
		if open.Add(1) > g.maxConc {
			open.Add(-1)
			reject(rejectConcurrency)
			w.Header().Set("Retry-After", "1")
			http.Error(w, "too many requests in progress", http.StatusServiceUnavailable)
			return
		}
		defer open.Add(-1)
	}
	next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), guardKey{}, g)))
}

// fixResponse removes from an instance's response the headers drover sets itself, so they are not doubled
// when the proxy copies the response's headers onto drover's.
func fixResponse(resp *http.Response) {
	g, _ := resp.Request.Context().Value(guardKey{}).(*guard)
	if g == nil {
		return
	}
	for k := range g.headers {
		resp.Header.Del(k)
	}
	if g.cors != nil {
		for k := range resp.Header {
			if strings.HasPrefix(k, "Access-Control-") {
				resp.Header.Del(k)
			}
		}
	}
}

func (p *corsPolicy) set(h http.Header, origin string) {
	if p.any && !p.credentials {
		h.Set("Access-Control-Allow-Origin", "*")
	} else {
		h.Set("Access-Control-Allow-Origin", origin)
		h.Add("Vary", "Origin")
	}
	if p.credentials {
		h.Set("Access-Control-Allow-Credentials", "true")
	}
	if p.expose != "" {
		h.Set("Access-Control-Expose-Headers", p.expose)
	}
}

func (p *corsPolicy) preflight(h http.Header, r *http.Request) {
	h.Set("Access-Control-Allow-Methods", p.methods)
	if p.headers != "" {
		h.Set("Access-Control-Allow-Headers", p.headers)
	} else if want := r.Header.Get("Access-Control-Request-Headers"); want != "" {
		h.Set("Access-Control-Allow-Headers", want)
	}
	if p.maxAge != "" {
		h.Set("Access-Control-Max-Age", p.maxAge)
	}
}

// limiter is a token bucket per key. Buckets that would be full again are dropped now and then, so clients
// that went away do not use memory.
type limiter struct {
	mu        sync.Mutex
	rate      float64 // tokens per second
	burst     float64
	buckets   map[string]*bucket
	lastSweep time.Time
}

type bucket struct {
	tokens float64
	last   time.Time
}

const maxBuckets = 100_000

func newLimiter(rate, burst float64) *limiter {
	return &limiter{rate: rate, burst: burst, buckets: map[string]*bucket{}, lastSweep: time.Now()}
}

// allow takes a token for key. When there is none it returns false and how long until there is.
func (l *limiter) allow(key string, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.lastSweep) > time.Minute || len(l.buckets) >= maxBuckets {
		l.sweep(now)
	}
	b := l.buckets[key]
	if b == nil {
		if len(l.buckets) >= maxBuckets {
			// Every bucket is in use: rather than forget a limited client, count the newcomer with the rest.
			key = "overflow"
			if b = l.buckets[key]; b == nil {
				b = &bucket{tokens: l.burst, last: now}
				l.buckets[key] = b
			}
		} else {
			b = &bucket{tokens: l.burst, last: now}
			l.buckets[key] = b
		}
	}
	b.tokens = math.Min(l.burst, b.tokens+now.Sub(b.last).Seconds()*l.rate)
	b.last = now
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	return false, time.Duration((1 - b.tokens) / l.rate * float64(time.Second))
}

func (l *limiter) sweep(now time.Time) {
	l.lastSweep = now
	full := time.Duration(l.burst / l.rate * float64(time.Second))
	for k, b := range l.buckets {
		if now.Sub(b.last) >= full {
			delete(l.buckets, k)
		}
	}
}

// securityFile holds a configuration set through the API. It wins over the config file (or the definition the
// app was added with) until it is deleted, and survives a restart of drover.
func (a *App) securityFile() string { return filepath.Join(a.store.dir, "security.json") }

// loadSecurity sets the app's guard from the saved override, or else from its configuration.
func (a *App) loadSecurity() error {
	cfg := a.cfg.Security
	raw, err := os.ReadFile(a.securityFile())
	switch {
	case err == nil:
		over := &SecurityConfig{}
		if err := json.Unmarshal(raw, over); err != nil {
			return fmt.Errorf("%s: %w", a.securityFile(), err)
		}
		cfg, a.secOverride = over, true
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	g, err := compileSecurity(a.cfg.Name, cfg)
	if err != nil {
		// Not a fallback to a weaker configuration: an app whose security cannot be read does not start.
		if a.secOverride {
			return fmt.Errorf("security set through the API (%s): %w", a.securityFile(), err)
		}
		return fmt.Errorf("security: %w", err)
	}
	a.guard.Store(g)
	return nil
}

// SecurityStatus is what GET /apps/<app>/security answers: secrets written in the clear show as "***".
type SecurityStatus struct {
	// Source is "config" (the config file, or the definition the app was added with) or "api" (set through
	// the API, saved in the data directory, winning until it is deleted).
	Source   string          `json:"source"`
	Security *SecurityConfig `json:"security"`
}

func (a *App) securityStatus() SecurityStatus {
	a.secMu.Lock()
	defer a.secMu.Unlock()
	st := SecurityStatus{Source: "config", Security: a.guard.Load().cfg.redacted()}
	if a.secOverride {
		st.Source = "api"
	}
	if st.Security == nil {
		st.Security = &SecurityConfig{}
	}
	return st
}

// setSecurity replaces the app's security with cfg, saved so it survives a restart. With patch, cfg is
// instead a JSON object merged into the current configuration: keys it has replace those there (null
// removes a section), the others are kept, secrets included.
func (a *App) setSecurity(body []byte, patch bool) error {
	a.secMu.Lock()
	defer a.secMu.Unlock()
	next := &SecurityConfig{}
	if patch {
		if cur := a.guard.Load().cfg; cur != nil {
			next = cur.clone()
		}
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(next); err != nil {
		return fmt.Errorf("the body must be a JSON security configuration: %w", err)
	}
	g, err := compileSecurity(a.cfg.Name, next)
	if err != nil {
		return err
	}
	raw, _ := json.MarshalIndent(next, "", "  ")
	if err := writeFileAtomic(a.securityFile(), append(raw, '\n'), 0o600); err != nil {
		return fmt.Errorf("saving it: %w", err)
	}
	a.secOverride = true
	a.guard.Store(g)
	a.logf("security changed through the API")
	return nil
}

// resetSecurity drops the configuration set through the API: the config file's applies again.
func (a *App) resetSecurity() error {
	a.secMu.Lock()
	defer a.secMu.Unlock()
	g, err := compileSecurity(a.cfg.Name, a.cfg.Security)
	if err != nil {
		return err
	}
	if err := os.Remove(a.securityFile()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	a.secOverride = false
	a.guard.Store(g)
	a.logf("security set through the API removed, back to the configuration")
	return nil
}
