package switchyard

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// Built-in defaults used when a setting is left unset at every scope. They match
// the tuned transport Switchyard has always installed.
const (
	defaultMaxIdleConns        = 512
	defaultMaxIdleConnsPerHost = 256
	defaultIdleConnTimeout     = 90 * time.Second
	defaultTLSHandshakeTimeout = 10 * time.Second
	defaultDialTimeout         = 5 * time.Second
	defaultReadHeaderTimeout   = 10 * time.Second
	defaultServerIdleTimeout   = 60 * time.Second
	defaultOverflowStatus      = http.StatusServiceUnavailable
	defaultOverflowBody        = "switchyard: capacity reached"
	defaultRetryBackoffBaseMs  = 50
	defaultRetryBackoffMaxMs   = 2000
	defaultRetryMaxBodyBytes   = 1 << 20 // 1 MiB
	defaultRetryExhaustedBody  = "switchyard: retries exhausted"

	// Health-check defaults.
	defaultHealthPassiveCount    = 3
	defaultHealthPassiveWindow   = 60 * time.Second
	defaultHealthPassiveCooldown = 30 * time.Second
	defaultHealthActiveMethod    = http.MethodGet
	defaultHealthActiveInterval  = 10 * time.Second
	defaultHealthActiveTimeout   = 2 * time.Second
	defaultHealthActiveStatus    = http.StatusOK
	defaultHealthActiveRetries   = 1
	defaultHealthUnhealthyThresh = 3
	defaultHealthHealthyThresh   = 2
)

// defaultHealthPassiveStatuses is the failure-status set used when a passive
// health block is enabled but omits `statuses`.
var defaultHealthPassiveStatuses = []int{500, 502, 503, 504}

// Rate-limit defaults.
const (
	defaultRateLimitPeriod  = 1 // seconds
	defaultRateLimitStatus  = http.StatusTooManyRequests
	defaultRateLimitBody    = "switchyard: rate limit exceeded"
	defaultRateLimitHeaders = "on-reject"
)

// defaultRateLimitKey is the key used when `rate_limit` omits `key`.
var defaultRateLimitKey = []string{"ip"}

// Duration is a timeout expressed in JSON as a plain integer number of seconds
// (e.g. 30). null/0 means 0 ("no limit"). Internally it is a time.Duration, so
// every consumer keeps sub-second precision when constructed from Go.
type Duration time.Duration

func (d Duration) std() time.Duration { return time.Duration(d) }

func (d *Duration) UnmarshalJSON(b []byte) error {
	var secs int64
	if err := json.Unmarshal(b, &secs); err != nil {
		return fmt.Errorf("duration must be an integer number of seconds: %w", err)
	}
	*d = Duration(time.Duration(secs) * time.Second)
	return nil
}

func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(int64(time.Duration(d) / time.Second))
}

// TimeoutsConfig holds upstream (backend-facing) timeouts. Request is the whole
// per-request deadline (0 = none); it is a single value today but modelled as a
// struct so it can later split into send/receive halves.
type TimeoutsConfig struct {
	Request      *Duration `json:"request"`
	TLSHandshake *Duration `json:"tls_handshake"`
}

// TransportConfig holds keep-alive connection-pool tuning.
type TransportConfig struct {
	MaxIdleConns        *int      `json:"max_idle_conns"`
	MaxIdleConnsPerHost *int      `json:"max_idle_conns_per_host"`
	IdleConnTimeout     *Duration `json:"idle_conn_timeout"`
}

// ServerConfig holds the client-facing http.Server timeouts. Project-wide only
// (there is a single server accepting client connections).
type ServerConfig struct {
	ReadHeaderTimeout *Duration `json:"read_header_timeout"`
	ReadTimeout       *Duration `json:"read_timeout"`
	WriteTimeout      *Duration `json:"write_timeout"`
	IdleTimeout       *Duration `json:"idle_timeout"`
}

// OverflowConfig controls what happens when a max_connections cap is reached.
// Strategy is "reject" (default), "queue", or "reroute"; the reject response is
// configurable (status, headers, and a body that may contain $variables).
type OverflowConfig struct {
	Strategy     string            `json:"strategy"`
	QueueTimeout *Duration         `json:"queue_timeout"`
	Status       *int              `json:"status"`
	Headers      map[string]string `json:"headers"`
	Body         *string           `json:"body"`
}

// RetryConfig controls when a failed or bad-status forward is retried on another
// backend. It exists at the top level and per-location; a location's fields merge
// over the global ones (each set field wins, unset inherits — see resolveRetry).
// All fields are pointers/nil-able so "unset" is distinguishable from a zero value.
type RetryConfig struct {
	// Attempts is the number of retries beyond the first try (0/absent disables retry).
	Attempts *int `json:"attempts"`
	// OnConnectionError retries when the backend is unreachable/resets (default true).
	// Applies to any HTTP method.
	OnConnectionError *bool `json:"on_connection_error"`
	// OnStatus lists upstream status codes that trigger a retry. Only idempotent
	// methods are retried on status unless RetryNonIdempotent is set. nil/absent = none.
	OnStatus []int `json:"on_status"`
	// RetryNonIdempotent allows status-based retry of non-idempotent methods
	// (POST/PATCH). Default false.
	RetryNonIdempotent *bool `json:"retry_non_idempotent"`
	// RetrySameBackend, when true (default), lets normal selection reselect a
	// just-tried backend; when false, already-tried backends are excluded.
	RetrySameBackend *bool `json:"retry_same_backend"`
	// SkipUnhealthy excludes backends flagged unhealthy (Backend.SetHealthy(false))
	// from selection (default true). Falls back to the full set if all are unhealthy.
	SkipUnhealthy *bool `json:"skip_unhealthy"`
	// MaxBodyBytes caps request-body buffering for replay; a larger body makes the
	// request single-attempt. Default 1 MiB.
	MaxBodyBytes *int `json:"max_body_bytes"`
	// Backoff is the inter-attempt delay policy.
	Backoff *BackoffConfig `json:"backoff"`
	// Response optionally replaces the client response when retries are exhausted.
	// When nil, an exhausted status retry passes the real upstream response through
	// and an exhausted connection retry renders backend_error (502).
	Response *ResponseConfig `json:"response"`
}

// BackoffConfig is the inter-attempt delay policy for RetryConfig. Strategy is
// "none", "constant", or "exponential" (default). BaseMs/MaxMs are milliseconds.
type BackoffConfig struct {
	Strategy *string `json:"strategy"`
	BaseMs   *int    `json:"base_ms"`
	MaxMs    *int    `json:"max_ms"`
	Jitter   *bool   `json:"jitter"`
}

// HealthConfig controls automatic backend health detection. It exists at the top
// level (defaults) and per-backend; a backend's block field-merges over the
// top-level one (each set field wins, unset inherits — see resolveHealth). A
// backend flagged unhealthy is excluded from selection by retry's skip_unhealthy.
type HealthConfig struct {
	Passive *PassiveConfig `json:"passive"`
	Active  *ActiveConfig  `json:"active"`
}

// PassiveConfig marks a backend unhealthy from real traffic: when at least Count
// failures (a response whose status is in Statuses, or a connection error) occur
// within Window, the backend is ejected. Enabled when Count > 0 and Window > 0.
type PassiveConfig struct {
	Statuses []int     `json:"statuses"` // nil ⇒ default 5xx set; connection errors always count
	Count    *int      `json:"count"`
	Window   *Duration `json:"window"`
	// Cooldown is how long the backend stays unhealthy before auto-recovering.
	// Used ONLY when no active check is configured (otherwise the prober recovers).
	Cooldown *Duration `json:"cooldown"`
}

// ActiveConfig probes a health endpoint on an interval. A cycle passes iff the
// probe returns ExpectedStatus (after Retries immediate retries); UnhealthyThresh
// consecutive failed cycles eject the backend and HealthyThresh consecutive passed
// cycles restore it. Enabled when Path is non-empty.
type ActiveConfig struct {
	Path               string    `json:"path"`
	Method             string    `json:"method"`
	Interval           *Duration `json:"interval"`
	Timeout            *Duration `json:"timeout"`
	ExpectedStatus     *int      `json:"expected_status"`
	Retries            *int      `json:"retries"`
	UnhealthyThreshold *int      `json:"unhealthy_threshold"`
	HealthyThreshold   *int      `json:"healthy_threshold"`
	Host               string    `json:"host"`
}

// RateLimitConfig throttles requests by a composite key using a token bucket. It
// exists at the top level (global tier) and per-location; both tiers are enforced
// (a request must pass each). Enabled when Rate > 0.
type RateLimitConfig struct {
	// Key lists the dimensions joined into the bucket key. Each entry is "ip",
	// "method", "path", or "header:<NAME>". Empty ⇒ ["ip"].
	Key []string `json:"key"`
	// Rate is the number of requests allowed per Period; Burst is the bucket
	// capacity (max instantaneous burst, default = Rate).
	Rate   *int `json:"rate"`
	Period *int `json:"period"` // seconds; default 1
	Burst  *int `json:"burst"`
	// Methods optionally restricts the rule to these HTTP methods (empty = all).
	Methods []string `json:"methods"`
	// Headers controls RateLimit-* emission: "off", "on-reject" (default), or "always".
	Headers string `json:"headers"`
	// Status/ResponseHeaders/Body configure the 429 reject response (a
	// ResponseGenerator; body/headers may contain $variables).
	Status          *int              `json:"status"`
	ResponseHeaders map[string]string `json:"response_headers"`
	Body            *string           `json:"body"`
}

// ResponseConfig describes a Switchyard-generated HTTP response: a status code,
// a set of headers, and a body. Header values and the body may contain
// $variables (see vars.go), so responses can embed request data or the current
// time. It backs the "response" location type and the built-in error responses
// (backend_error, not_found), each of which supplies its own defaults when a
// field is left unset.
type ResponseConfig struct {
	Status  *int              `json:"status"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
}

// Config is Switchyard's external configuration, loaded from a JSON file.
type Config struct {
	Listen   string          `json:"listen"`
	Backends []BackendConfig `json:"backends"`
	// Logging is optional. When nil, Switchyard uses its built-in operational
	// log line; when set, each request is logged using the user-defined format.
	Logging *LogConfig `json:"logging"`
	// SetHeaders maps header names to value templates applied to requests
	// forwarded to backends, like nginx's proxy_set_header. Values may contain
	// $variables (see vars.go), e.g. {"X-Real-IP": "$remote_addr"}.
	SetHeaders map[string]string `json:"set_headers"`
	// SetResponseHeaders is the response-side mirror of SetHeaders: header names
	// to value templates set on the response returned to the client. Values may
	// contain the same $variables, e.g. {"X-Served-By": "switchyard"}.
	SetResponseHeaders map[string]string `json:"set_response_headers"`
	// Locations is an optional ordered list of nginx-style location blocks.
	Locations []LocationConfig `json:"locations"`

	// MaxConnections is the project-wide ceiling on concurrent in-flight
	// requests (0 = unlimited). It wires to Proxy.MaxInFlight.
	MaxConnections *int `json:"max_connections"`
	// Timeouts / Transport are the project-wide defaults for every backend,
	// overridable per backend.
	Timeouts  *TimeoutsConfig  `json:"timeouts"`
	Transport *TransportConfig `json:"transport"`
	// Server tunes the client-facing HTTP server (project-wide).
	Server *ServerConfig `json:"server"`
	// Overflow controls behavior when a max_connections cap is hit.
	Overflow *OverflowConfig `json:"overflow"`
	// Retry controls when a failed or bad-status forward is retried on another
	// backend. Project-wide default; overridable per location (field-merged).
	Retry *RetryConfig `json:"retry"`
	// Health is the project-wide default backend health-check config; each backend
	// field-merges its own `health` over it (see resolveHealth).
	Health *HealthConfig `json:"health"`
	// RateLimit is the project-wide (global tier) throughput limit; a matched
	// location may add its own tier (both are enforced).
	RateLimit *RateLimitConfig `json:"rate_limit"`
	// BackendError / NotFound / MethodNotAllowed override Switchyard's built-in
	// error responses (502 when an upstream is unreachable or a pool is empty;
	// 404 when no location matched; 405 when a location matched but no backend
	// accepts the request method). When nil, sensible defaults are used. See
	// response.go.
	BackendError     *ResponseConfig `json:"backend_error"`
	NotFound         *ResponseConfig `json:"not_found"`
	MethodNotAllowed *ResponseConfig `json:"method_not_allowed"`
	// Forbidden overrides the built-in 403 response returned when a location's
	// access control denies the client. When nil, a sensible default is used.
	Forbidden *ResponseConfig `json:"forbidden"`

	// Whitelist / Blacklist restrict access to the whole proxy by client IP, the
	// project-wide tier of the per-location lists (see LocationConfig). Each entry
	// is a single IP or a CIDR range (IPv4 or IPv6). A blacklisted IP is denied;
	// when a whitelist is set, only listed IPs are allowed. Empty = no global
	// restriction. Enforced before location matching by the global
	// AccessController (Proxy.Access); it stacks with a location's own lists, so a
	// request must pass both tiers.
	Whitelist []string `json:"whitelist"`
	Blacklist []string `json:"blacklist"`
}

// LocationConfig describes one location block. Path is matched as a prefix
// (the default) or as a Go regexp when Regex is true. Type selects the
// behavior: "proxy" (default) forwards to one of the Backends (referenced by
// id), "static" serves files from Root, "response" returns the canned Response.
// Logging and SetHeaders are optional and stack with the global ones rather than
// replacing them.
type LocationConfig struct {
	Path               string            `json:"path"`
	Regex              bool              `json:"regex"`
	Type               string            `json:"type"`         // "proxy" (default), "static", or "response"
	Backends           []string          `json:"backends"`     // backend ids, for type "proxy"
	Rewrite            []PathRewriteRule `json:"rewrite"`      // upstream path rules, for type "proxy"
	Root               string            `json:"root"`         // directory, for type "static"
	StripPrefix        *string           `json:"strip_prefix"` // nil distinguishes unset from ""
	Response           *ResponseConfig   `json:"response"`     // generated response, for type "response"
	Logging            *LogConfig        `json:"logging"`
	SetHeaders         map[string]string `json:"set_headers"`
	SetResponseHeaders map[string]string `json:"set_response_headers"`
	// Whitelist / Blacklist restrict access to this location by client IP. Each
	// entry is a single IP or a CIDR range (IPv4 or IPv6). A blacklisted IP is
	// denied; when a whitelist is set, only listed IPs are allowed. Empty = no
	// restriction. Enforced by the location's AccessController (see access.go).
	Whitelist []string `json:"whitelist"`
	Blacklist []string `json:"blacklist"`
	// MaxConnections caps concurrent in-flight requests routed through this
	// location (0 = unlimited). Independent of backend/project caps.
	MaxConnections *int `json:"max_connections"`
	// Retry overrides the global retry policy for this location. Fields set here
	// win; unset fields inherit the global retry policy (see resolveRetry).
	Retry *RetryConfig `json:"retry"`
	// RateLimit is this location's throughput-limit tier (independent of the
	// global tier; both are enforced).
	RateLimit *RateLimitConfig `json:"rate_limit"`
}

// BackendConfig describes one configured upstream. URL is required; ID is
// optional and defaults to URL. IDs and URLs must each be unique across
// backends (enforced in New).
type BackendConfig struct {
	ID  string `json:"id"`
	URL string `json:"url"`
	// Methods restricts which HTTP methods this backend accepts. Empty/omitted
	// means it accepts any method. When set, a location routes a request to this
	// backend only if the request method is listed (matched case-insensitively).
	Methods []string `json:"methods"`
	// MaxConnections caps concurrent in-flight requests to this backend
	// (0 = unlimited). Exposed to custom selectors via Backend.MaxConns.
	MaxConnections *int `json:"max_connections"`
	// Timeouts / Transport override the project defaults for this backend.
	Timeouts         *TimeoutsConfig  `json:"timeouts"`
	Transport        *TransportConfig `json:"transport"`
	DisableKeepAlive *bool            `json:"disable_keep_alive"`
	// Health overrides the top-level health config for this backend (field-merged).
	Health *HealthConfig `json:"health"`
}

// LoadConfig reads a single JSON configuration from path and rejects unknown
// fields. It uses the same format for the SDK and the turnkey binary.
func LoadConfig(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}

	var c Config
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&c); err != nil {
		return Config{}, fmt.Errorf("parse config: %w", err)
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		if err != nil {
			return Config{}, fmt.Errorf("parse config: %w", err)
		}
		return Config{}, fmt.Errorf("parse config: expected a single JSON value")
	}
	return c, nil
}

// ValidateConfig checks the listen address, compiles the proxy configuration,
// and inspects static roots and log paths. It does not bind a listener, resolve
// the listen hostname, open log files, or start health checks.
func ValidateConfig(cfg Config) error {
	if cfg.Listen != "" {
		_, port, err := net.SplitHostPort(cfg.Listen)
		if err != nil {
			return fmt.Errorf("listen %q: %w", cfg.Listen, err)
		}
		if _, err := net.LookupPort("tcp", port); err != nil {
			return fmt.Errorf("listen %q: %w", cfg.Listen, err)
		}
	}
	_, err := newProxy(cfg, checkLogFile)
	return err
}

// --- resolved (merged) settings ---------------------------------------------

// backendSettings is the effective per-backend configuration after merging
// backend overrides over project defaults over built-in defaults.
type backendSettings struct {
	maxConns            int           // 0 = unlimited
	requestTimeout      time.Duration // 0 = none
	tlsHandshake        time.Duration
	maxIdleConns        int
	maxIdleConnsPerHost int
	idleConnTimeout     time.Duration
	disableKeepAlive    bool
}

func (c Config) resolveBackend(bc BackendConfig) backendSettings {
	return backendSettings{
		maxConns:            ptrInt(bc.MaxConnections, 0),
		requestTimeout:      pickDur(reqTimeout(bc.Timeouts), reqTimeout(c.Timeouts), 0),
		tlsHandshake:        pickDur(tlsTimeout(bc.Timeouts), tlsTimeout(c.Timeouts), defaultTLSHandshakeTimeout),
		maxIdleConns:        pickInt(trIdle(bc.Transport), trIdle(c.Transport), defaultMaxIdleConns),
		maxIdleConnsPerHost: pickInt(trPerHost(bc.Transport), trPerHost(c.Transport), defaultMaxIdleConnsPerHost),
		idleConnTimeout:     pickDur(trIdleTO(bc.Transport), trIdleTO(c.Transport), defaultIdleConnTimeout),
		disableKeepAlive:    ptrBool(bc.DisableKeepAlive, false),
	}
}

// serverTimeouts returns the client-facing http.Server timeouts (project-wide),
// falling back to Switchyard's long-standing defaults.
func (c Config) serverTimeouts() (readHeader, read, write, idle time.Duration) {
	readHeader, idle = defaultReadHeaderTimeout, defaultServerIdleTimeout
	if c.Server != nil {
		readHeader = pickDur(c.Server.ReadHeaderTimeout, nil, readHeader)
		read = pickDur(c.Server.ReadTimeout, nil, 0)
		write = pickDur(c.Server.WriteTimeout, nil, 0)
		idle = pickDur(c.Server.IdleTimeout, nil, idle)
	}
	return
}

// --- pointer/optional helpers -----------------------------------------------

func ptrInt(p *int, def int) int {
	if p != nil {
		return *p
	}
	return def
}
func ptrBool(p *bool, def bool) bool {
	if p != nil {
		return *p
	}
	return def
}
func pickInt(b, p *int, def int) int {
	if b != nil {
		return *b
	}
	if p != nil {
		return *p
	}
	return def
}
func pickDur(b, p *Duration, def time.Duration) time.Duration {
	if b != nil {
		return b.std()
	}
	if p != nil {
		return p.std()
	}
	return def
}

func reqTimeout(t *TimeoutsConfig) *Duration {
	if t == nil {
		return nil
	}
	return t.Request
}
func tlsTimeout(t *TimeoutsConfig) *Duration {
	if t == nil {
		return nil
	}
	return t.TLSHandshake
}
func trIdle(t *TransportConfig) *int {
	if t == nil {
		return nil
	}
	return t.MaxIdleConns
}
func trPerHost(t *TransportConfig) *int {
	if t == nil {
		return nil
	}
	return t.MaxIdleConnsPerHost
}
func trIdleTO(t *TransportConfig) *Duration {
	if t == nil {
		return nil
	}
	return t.IdleConnTimeout
}

// --- validation (fail-fast at startup) --------------------------------------

func (c Config) validate() error {
	if err := checkNonNegInt("max_connections", c.MaxConnections); err != nil {
		return err
	}
	if err := checkTimeouts("timeouts", c.Timeouts); err != nil {
		return err
	}
	if err := checkTransport("transport", c.Transport); err != nil {
		return err
	}
	if err := checkServer(c.Server); err != nil {
		return err
	}
	if err := checkOverflow(c.Overflow); err != nil {
		return err
	}
	if err := checkRetry("retry", c.Retry); err != nil {
		return err
	}
	if err := checkHealth("health", c.Health); err != nil {
		return err
	}
	if err := checkRateLimit("rate_limit", c.RateLimit); err != nil {
		return err
	}
	if err := checkResponse("backend_error", c.BackendError); err != nil {
		return err
	}
	if err := checkResponse("not_found", c.NotFound); err != nil {
		return err
	}
	if err := checkResponse("method_not_allowed", c.MethodNotAllowed); err != nil {
		return err
	}
	if err := checkResponse("forbidden", c.Forbidden); err != nil {
		return err
	}
	for _, bc := range c.Backends {
		who := "backend " + bc.URL
		if err := checkNonNegInt(who+" max_connections", bc.MaxConnections); err != nil {
			return err
		}
		if err := checkTimeouts(who+" timeouts", bc.Timeouts); err != nil {
			return err
		}
		if err := checkTransport(who+" transport", bc.Transport); err != nil {
			return err
		}
		if err := checkHealth(who+" health", bc.Health); err != nil {
			return err
		}
	}
	for _, lc := range c.Locations {
		if err := checkNonNegInt("location "+lc.Path+" max_connections", lc.MaxConnections); err != nil {
			return err
		}
		if err := checkResponse("location "+lc.Path+" response", lc.Response); err != nil {
			return err
		}
		if err := checkRetry("location "+lc.Path+" retry", lc.Retry); err != nil {
			return err
		}
		if err := checkRateLimit("location "+lc.Path+" rate_limit", lc.RateLimit); err != nil {
			return err
		}
	}
	return nil
}

// checkRateLimit validates a rate-limit config's key dimensions, non-negative
// numeric fields, headers enum, and reject-status range. Fails fast at startup.
func checkRateLimit(name string, rc *RateLimitConfig) error {
	if rc == nil {
		return nil
	}
	for _, d := range rc.Key {
		if d == "ip" || d == "method" || d == "path" {
			continue
		}
		if h, ok := strings.CutPrefix(d, "header:"); ok && strings.TrimSpace(h) != "" {
			continue
		}
		return fmt.Errorf("%s.key %q is not a valid dimension (want \"ip\", \"method\", \"path\", or \"header:<NAME>\")", name, d)
	}
	if err := checkNonNegInt(name+".rate", rc.Rate); err != nil {
		return err
	}
	if err := checkNonNegInt(name+".period", rc.Period); err != nil {
		return err
	}
	if err := checkNonNegInt(name+".burst", rc.Burst); err != nil {
		return err
	}
	switch rc.Headers {
	case "", "off", "on-reject", "always":
	default:
		return fmt.Errorf("%s.headers %q is not supported (want \"off\", \"on-reject\", or \"always\")", name, rc.Headers)
	}
	for _, m := range rc.Methods {
		if strings.TrimSpace(m) == "" {
			return fmt.Errorf("%s.methods: entries must not be empty", name)
		}
	}
	if rc.Status != nil && (*rc.Status < 100 || *rc.Status > 599) {
		return fmt.Errorf("%s.status %d out of range (100-599)", name, *rc.Status)
	}
	return nil
}

// checkHealth validates a health config's status ranges, non-negative
// durations/counts, and that an active block declares a path. Fails fast at
// startup.
func checkHealth(name string, hc *HealthConfig) error {
	if hc == nil {
		return nil
	}
	if p := hc.Passive; p != nil {
		for _, s := range p.Statuses {
			if s < 100 || s > 599 {
				return fmt.Errorf("%s.passive.statuses %d out of range (100-599)", name, s)
			}
		}
		if err := checkNonNegInt(name+".passive.count", p.Count); err != nil {
			return err
		}
		if err := checkNonNegDur(name+".passive.window", p.Window); err != nil {
			return err
		}
		if err := checkNonNegDur(name+".passive.cooldown", p.Cooldown); err != nil {
			return err
		}
	}
	if a := hc.Active; a != nil {
		if a.Path == "" {
			return fmt.Errorf("%s.active requires a non-empty path", name)
		}
		if a.ExpectedStatus != nil && (*a.ExpectedStatus < 100 || *a.ExpectedStatus > 599) {
			return fmt.Errorf("%s.active.expected_status %d out of range (100-599)", name, *a.ExpectedStatus)
		}
		if err := checkNonNegDur(name+".active.interval", a.Interval); err != nil {
			return err
		}
		if err := checkNonNegDur(name+".active.timeout", a.Timeout); err != nil {
			return err
		}
		if err := checkNonNegInt(name+".active.retries", a.Retries); err != nil {
			return err
		}
		if err := checkNonNegInt(name+".active.unhealthy_threshold", a.UnhealthyThreshold); err != nil {
			return err
		}
		if err := checkNonNegInt(name+".active.healthy_threshold", a.HealthyThreshold); err != nil {
			return err
		}
	}
	return nil
}

// checkRetry validates a retry config's enum, ranges, and non-negative counts.
// Body/header templates in retry.response are compiled (and their $variables
// validated) in resolveRetry via newResponder, so only numeric ranges are here.
func checkRetry(name string, rc *RetryConfig) error {
	if rc == nil {
		return nil
	}
	if err := checkNonNegInt(name+".attempts", rc.Attempts); err != nil {
		return err
	}
	if err := checkNonNegInt(name+".max_body_bytes", rc.MaxBodyBytes); err != nil {
		return err
	}
	for _, s := range rc.OnStatus {
		if s < 100 || s > 599 {
			return fmt.Errorf("%s.on_status %d out of range (100-599)", name, s)
		}
	}
	if b := rc.Backoff; b != nil {
		if b.Strategy != nil {
			switch *b.Strategy {
			case "", "none", "constant", "exponential":
			default:
				return fmt.Errorf("%s.backoff.strategy %q is not supported (want \"none\", \"constant\", or \"exponential\")", name, *b.Strategy)
			}
		}
		if err := checkNonNegInt(name+".backoff.base_ms", b.BaseMs); err != nil {
			return err
		}
		if err := checkNonNegInt(name+".backoff.max_ms", b.MaxMs); err != nil {
			return err
		}
	}
	if err := checkResponse(name+".response", rc.Response); err != nil {
		return err
	}
	return nil
}

// checkResponse validates a generated-response config's status range. Body and
// header templates are compiled (and their $variables validated) in New via
// newResponder, so only the numeric range is checked here.
func checkResponse(name string, r *ResponseConfig) error {
	if r == nil || r.Status == nil {
		return nil
	}
	if *r.Status < 100 || *r.Status > 599 {
		return fmt.Errorf("%s.status %d out of range (100-599)", name, *r.Status)
	}
	return nil
}

func checkNonNegInt(name string, p *int) error {
	if p != nil && *p < 0 {
		return fmt.Errorf("%s must be >= 0", name)
	}
	return nil
}
func checkNonNegDur(name string, p *Duration) error {
	if p != nil && p.std() < 0 {
		return fmt.Errorf("%s must not be negative", name)
	}
	return nil
}
func checkTimeouts(name string, t *TimeoutsConfig) error {
	if t == nil {
		return nil
	}
	if err := checkNonNegDur(name+".request", t.Request); err != nil {
		return err
	}
	return checkNonNegDur(name+".tls_handshake", t.TLSHandshake)
}
func checkTransport(name string, t *TransportConfig) error {
	if t == nil {
		return nil
	}
	if err := checkNonNegInt(name+".max_idle_conns", t.MaxIdleConns); err != nil {
		return err
	}
	if err := checkNonNegInt(name+".max_idle_conns_per_host", t.MaxIdleConnsPerHost); err != nil {
		return err
	}
	return checkNonNegDur(name+".idle_conn_timeout", t.IdleConnTimeout)
}
func checkServer(s *ServerConfig) error {
	if s == nil {
		return nil
	}
	for name, d := range map[string]*Duration{
		"server.read_header_timeout": s.ReadHeaderTimeout,
		"server.read_timeout":        s.ReadTimeout,
		"server.write_timeout":       s.WriteTimeout,
		"server.idle_timeout":        s.IdleTimeout,
	} {
		if err := checkNonNegDur(name, d); err != nil {
			return err
		}
	}
	return nil
}
func checkOverflow(o *OverflowConfig) error {
	if o == nil {
		return nil
	}
	switch o.Strategy {
	case "", "reject", "queue", "reroute":
	default:
		return fmt.Errorf("overflow.strategy %q is not supported (want \"reject\", \"queue\", or \"reroute\")", o.Strategy)
	}
	if err := checkNonNegDur("overflow.queue_timeout", o.QueueTimeout); err != nil {
		return err
	}
	if o.Status != nil && (*o.Status < 100 || *o.Status > 599) {
		return fmt.Errorf("overflow.status %d out of range (100-599)", *o.Status)
	}
	return nil
}
