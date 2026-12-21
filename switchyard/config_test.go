package switchyard

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func dptr(d time.Duration) *Duration { x := Duration(d); return &x }
func iptr(i int) *int                { return &i }

func TestLoadConfig(t *testing.T) {
	tests := []struct {
		name    string
		data    string
		wantErr string
	}{
		{name: "valid with a custom header and trailing whitespace", data: "{\"set_headers\":{\"X-Custom-Header\":\"value\"}}\n\t"},
		{name: "valid with both comment forms and trailing commas", data: `{
			// Header settings
			"set_headers": {"X-Custom-Header": "value",}, /* end header settings */
		}`},
		{name: "unknown top-level field", data: `{"litsen":":8080"}`, wantErr: `unknown field "litsen"`},
		{name: "unknown nested field", data: `{"server":{"write_timout":5}}`, wantErr: `unknown field "write_timout"`},
		{name: "unknown nested field in JSONC", data: `{"server":{/* typo */"write_timout":5,}}`, wantErr: `unknown field "write_timout"`},
		{name: "malformed JSON", data: `{`, wantErr: "parse config"},
		{name: "unterminated block comment", data: `{} /* unfinished`, wantErr: "parse config"},
		{name: "comment between number tokens", data: `{"max_connections":1/* separator */2}`, wantErr: "parse config"},
		{name: "trailing junk", data: `{} garbage`, wantErr: "parse config"},
		{name: "second JSON value", data: `{} /* separator */ {}`, wantErr: "parse config"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "switchyard.json")
			if err := os.WriteFile(path, []byte(tt.data), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig(path)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("LoadConfig() error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || cfg.SetHeaders["X-Custom-Header"] != "value" {
				t.Fatalf("LoadConfig() headers = %v, error = %v", cfg.SetHeaders, err)
			}
		})
	}
}

func TestLoadConfigPreservesCommentMarkersInStrings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "switchyard.jsonc")
	data := `{
		// Comment markers within strings are part of the values.
		"backends": [{"id":"app","url":"http://localhost:9000"},],
		"set_headers":{"X-Example":"say \"/* intact */\" // intact"},
	}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Backends) != 1 || cfg.Backends[0].URL != "http://localhost:9000" ||
		cfg.SetHeaders["X-Example"] != `say "/* intact */" // intact` {
		t.Fatalf("loaded backends = %v, headers = %v", cfg.Backends, cfg.SetHeaders)
	}
}

func TestValidateConfig(t *testing.T) {
	dir := t.TempDir()
	accessLog := filepath.Join(dir, "existing.log")
	if err := os.WriteFile(accessLog, []byte("existing data\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	newLog := filepath.Join(dir, "new.log")
	fileLogging := func(path string) *LogConfig {
		return &LogConfig{Format: "{method}", Outputs: []string{"file"}, File: path}
	}
	staticLocation := func(root string, logging *LogConfig) LocationConfig {
		return LocationConfig{Path: "/media/", Type: "static", Root: root, Logging: logging}
	}
	cfg := Config{
		Listen:    "[::1]:0",
		Logging:   fileLogging(accessLog),
		Locations: []LocationConfig{staticLocation(dir, fileLogging(newLog))},
	}
	if err := ValidateConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(accessLog); err != nil || string(data) != "existing data\n" {
		t.Errorf("existing log content = %q, error = %v", data, err)
	}
	if _, err := os.Stat(newLog); !os.IsNotExist(err) {
		t.Errorf("log should be absent after validation, stat error = %v", err)
	}

	tests := []struct {
		name string
		cfg  Config
		want string
	}{
		{"missing port", Config{Listen: "localhost"}, "missing port"},
		{"out of range port", Config{Listen: ":65536"}, "invalid port"},
		{"unknown service", Config{Listen: ":switchyard-invalid-port"}, "unknown port"},
		{"missing static root", Config{Locations: []LocationConfig{staticLocation(filepath.Join(dir, "missing"), nil)}}, `location "/media/": root`},
		{"log file is directory", Config{Logging: fileLogging(dir)}, "is a directory"},
		{"log parent is file", Config{Logging: fileLogging(filepath.Join(accessLog, "child.log"))}, "log file"},
		{"missing log parent", Config{Locations: []LocationConfig{staticLocation(dir, fileLogging(filepath.Join(dir, "missing", "child.log")))}}, `location "/media/": logging: log file`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := ValidateConfig(tt.cfg); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("ValidateConfig() error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestDurationUnmarshal(t *testing.T) {
	var s struct {
		D Duration `json:"d"`
	}
	if err := json.Unmarshal([]byte(`{"d":30}`), &s); err != nil || s.D.std() != 30*time.Second {
		t.Errorf("parse 30 = (%v, %v), want 30s", s.D.std(), err)
	}
	if err := json.Unmarshal([]byte(`{"d":0}`), &s); err != nil || s.D.std() != 0 {
		t.Errorf("0 duration should parse to 0, got (%v, %v)", s.D.std(), err)
	}
	if err := json.Unmarshal([]byte(`{"d":"30s"}`), &s); err == nil {
		t.Error("a duration string should be rejected now (integer seconds only)")
	}
	if err := json.Unmarshal([]byte(`{"d":2.5}`), &s); err == nil {
		t.Error("a fractional-second duration should be rejected")
	}
}

func TestResolveBackendMergePrecedence(t *testing.T) {
	// Defaults when nothing is set.
	def := Config{}.resolveBackend(BackendConfig{})
	if def.tlsHandshake != defaultTLSHandshakeTimeout {
		t.Errorf("default tls = %v, want %v", def.tlsHandshake, defaultTLSHandshakeTimeout)
	}
	if def.maxIdleConnsPerHost != defaultMaxIdleConnsPerHost {
		t.Errorf("default idle/host = %d, want %d", def.maxIdleConnsPerHost, defaultMaxIdleConnsPerHost)
	}
	if def.maxConns != 0 || def.requestTimeout != 0 {
		t.Errorf("defaults: maxConns=%d requestTimeout=%v, want 0/0", def.maxConns, def.requestTimeout)
	}

	// Project default is used when the backend doesn't override.
	proj := Config{Timeouts: &TimeoutsConfig{TLSHandshake: dptr(5 * time.Second)}}
	if got := proj.resolveBackend(BackendConfig{}).tlsHandshake; got != 5*time.Second {
		t.Errorf("project tls inherited = %v, want 5s", got)
	}

	// Backend overrides project.
	bc := BackendConfig{
		MaxConnections: iptr(3),
		Timeouts:       &TimeoutsConfig{TLSHandshake: dptr(2 * time.Second), Request: dptr(time.Minute)},
		Transport:      &TransportConfig{MaxIdleConnsPerHost: iptr(10)},
	}
	got := proj.resolveBackend(bc)
	if got.tlsHandshake != 2*time.Second {
		t.Errorf("backend tls override = %v, want 2s", got.tlsHandshake)
	}
	if got.requestTimeout != time.Minute {
		t.Errorf("backend request timeout = %v, want 1m", got.requestTimeout)
	}
	if got.maxIdleConnsPerHost != 10 {
		t.Errorf("backend idle/host override = %d, want 10", got.maxIdleConnsPerHost)
	}
	if got.maxConns != 3 {
		t.Errorf("backend maxConns = %d, want 3", got.maxConns)
	}
}

func TestServerTimeoutDefaults(t *testing.T) {
	rh, rd, wr, id := Config{}.serverTimeouts()
	if rh != defaultReadHeaderTimeout || id != defaultServerIdleTimeout || rd != 0 || wr != 0 {
		t.Errorf("server defaults = %v/%v/%v/%v", rh, rd, wr, id)
	}
	cfg := Config{Server: &ServerConfig{WriteTimeout: dptr(15 * time.Second)}}
	if _, _, wr, _ := cfg.serverTimeouts(); wr != 15*time.Second {
		t.Errorf("write timeout = %v, want 15s", wr)
	}
}

func TestOverflowPolicyDefaults(t *testing.T) {
	o, err := Config{}.overflowPolicy()
	if err != nil {
		t.Fatal(err)
	}
	if o.strategy != "reject" {
		t.Errorf("overflow default strategy = %q, want reject", o.strategy)
	}
	if st, body := renderResponder(o.resp); st != defaultOverflowStatus || body != defaultOverflowBody {
		t.Errorf("overflow default response = %d %q, want %d %q", st, body, defaultOverflowStatus, defaultOverflowBody)
	}

	cfg := Config{Overflow: &OverflowConfig{Strategy: "queue", QueueTimeout: dptr(2 * time.Second), Status: iptr(429), Body: strptr("busy")}}
	o, err = cfg.overflowPolicy()
	if err != nil {
		t.Fatal(err)
	}
	if o.strategy != "queue" || o.queueWait != 2*time.Second {
		t.Errorf("overflow config = %+v", o)
	}
	if st, body := renderResponder(o.resp); st != 429 || body != "busy" {
		t.Errorf("overflow response = %d %q, want 429 busy", st, body)
	}
}

// renderResponder runs a TemplateResponder against a recorder and returns the
// written status and body, for asserting on generated responses.
func renderResponder(r *TemplateResponder) (int, string) {
	rec := httptest.NewRecorder()
	r.Generate(rec, httptest.NewRequest("GET", "/", nil), Request{})
	return rec.Code, rec.Body.String()
}

func TestConfigValidate(t *testing.T) {
	bad := []Config{
		{MaxConnections: iptr(-1)},
		{Timeouts: &TimeoutsConfig{Request: dptr(-time.Second)}},
		{Transport: &TransportConfig{MaxIdleConns: iptr(-5)}},
		{Overflow: &OverflowConfig{Strategy: "nope"}},
		{Overflow: &OverflowConfig{Status: iptr(99)}},
		{Backends: []BackendConfig{{URL: "http://x", MaxConnections: iptr(-2)}}},
		{BackendError: &ResponseConfig{Status: iptr(99)}},
		{NotFound: &ResponseConfig{Status: iptr(700)}},
		{Locations: []LocationConfig{{Path: "/", Response: &ResponseConfig{Status: iptr(42)}}}},
	}
	for i, c := range bad {
		if err := c.validate(); err == nil {
			t.Errorf("config #%d should have failed validation", i)
		}
	}
	for _, s := range []string{"reject", "queue", "reroute"} {
		if err := (Config{Overflow: &OverflowConfig{Strategy: s}}).validate(); err != nil {
			t.Errorf("strategy %q should be valid: %v", s, err)
		}
	}
}

func strptr(s string) *string { return &s }
