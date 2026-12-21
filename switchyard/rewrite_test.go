package switchyard_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sw "github.com/Ramin-RX7/Switchyard/switchyard"
)

func TestPathRewriteForwarding(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Public-Path", r.Header.Get("X-Public-Path"))
		fmt.Fprint(w, r.RequestURI)
	}))
	defer backend.Close()
	p := mustNew(t, sw.Config{
		Backends: []sw.BackendConfig{{ID: "app", URL: backend.URL + "/base?fixed=1"}},
		Locations: []sw.LocationConfig{
			{Path: "/", Backends: []string{"app"}, SetHeaders: map[string]string{"X-Public-Path": "$uri"}, Rewrite: []sw.PathRewriteRule{
				{Prefix: "/api/v1", Replacement: strp("/legacy")},
				{Prefix: "/api", Replacement: strp("")},
				{Prefix: "/trailing/", Replacement: strp("/new/")},
				{Regex: `/users/(?P<id>[^/]+)(/profile)?`, Replacement: strp("/accounts/${id}$2/$$/${1}")},
				{Regex: `/items/(.*)`, Replacement: strp("/objects/$1")},
				{Regex: `/a|/ab`, Replacement: strp("/matched")},
				{Regex: `/quoted/\Qliteral`, Replacement: strp("/literal")},
			}},
		},
	})
	logger := &recordingLogger{}
	p.Logger = logger
	tests := []struct{ input, want, public string }{
		{"/api/users?active=%2f&active=1", "/base/users?fixed=1&active=%2f&active=1", "/api/users"},
		{"/api", "/base/?fixed=1", "/api"},
		{"/api/v1/team", "/base/legacy/team?fixed=1", "/api/v1/team"},
		{"/apiv2", "/base/apiv2?fixed=1", "/apiv2"},
		{"/trailing/", "/base/new/?fixed=1", "/trailing/"},
		{"/trailing", "/base/trailing?fixed=1", "/trailing"},
		{"/trailing/%2Fleaf", "/base/new/%2Fleaf?fixed=1", "/trailing//leaf"},
		{"/api/a%2Fb%20c", "/base/a%2Fb%20c?fixed=1", "/api/a/b c"},
		{"/api%2Fteam", "/base/api%2Fteam?fixed=1", "/api/team"},
		{"/users/%c3%a9/profile", "/base/accounts/%c3%a9/profile/$/%c3%a9?fixed=1", "/users/é/profile"},
		{"/users/42", "/base/accounts/42/$/42?fixed=1", "/users/42"},
		{"/users/42/other", "/base/users/42/other?fixed=1", "/users/42/other"},
		{"/items/a%2Fb", "/base/objects/a%2Fb?fixed=1", "/items/a/b"},
		{"/ab", "/base/matched?fixed=1", "/ab"},
		{"/quoted/literal", "/base/literal?fixed=1", "/quoted/literal"},
		{"/other", "/base/other?fixed=1", "/other"},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			target := "http://x" + tt.input
			request := httptest.NewRequest(http.MethodGet, target, nil)
			rec := httptest.NewRecorder()
			p.Handler().ServeHTTP(rec, request)
			if rec.Code != http.StatusOK || rec.Body.String() != tt.want {
				t.Fatalf("received %d %q, want 200 %q", rec.Code, rec.Body.String(), tt.want)
			}
			if got := rec.Header().Get("X-Public-Path"); got != tt.public {
				t.Errorf("public path header = %q, want %q", got, tt.public)
			}
			records := logger.records()
			if len(records) == 0 {
				t.Fatal("missing log record")
			}
			if got := records[len(records)-1].Req.Path; got != tt.public {
				t.Errorf("logged path = %q, want %q", got, tt.public)
			}
			if got := request.URL.RequestURI(); got != tt.input {
				t.Errorf("original request target = %q, want %q", got, tt.input)
			}
		})
	}
}

type countingPathRewriter struct{ calls int }

func (r *countingPathRewriter) RewritePath(path, escapedPath string) (string, string) {
	r.calls++
	return "/custom" + path, "/custom" + escapedPath
}

func TestPathRewriteOverrideAppliesOnceAcrossRetries(t *testing.T) {
	firstTarget := make(chan string, 2)
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstTarget <- r.RequestURI
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.RequestURI)
	}))
	defer second.Close()
	p := mustNew(t, sw.Config{
		Backends: []sw.BackendConfig{{ID: "first", URL: first.URL + "/one"}, {ID: "second", URL: second.URL + "/two"}},
		Retry:    &sw.RetryConfig{Attempts: riptr(1), OnStatus: []int{503}, RetrySameBackend: bptr(false)},
		Locations: []sw.LocationConfig{{
			Path: "/api/", Backends: []string{"first", "second"},
			Rewrite: []sw.PathRewriteRule{{Prefix: "/api", Replacement: strp("/configured")}},
		}},
	})
	custom := &countingPathRewriter{}
	p.Locations[0].PathRewriter = custom
	rec := serve(p, http.MethodGet, "http://x/api/a%2fb?q=1")
	if rec.Code != http.StatusOK || rec.Body.String() != "/two/custom/api/a%2fb?q=1" {
		t.Fatalf("retry returned %d %q", rec.Code, rec.Body.String())
	}
	select {
	case got := <-firstTarget:
		if got != "/one/custom/api/a%2fb?q=1" {
			t.Errorf("first attempt target = %q", got)
		}
	default:
		t.Error("first backend received no request")
	}
	if custom.calls != 1 {
		t.Errorf("custom rewriter called %d times, want 1", custom.calls)
	}
}

func TestPathRewriteBackendErrorUsesPublicPath(t *testing.T) {
	p := mustNew(t, sw.Config{
		Backends:     []sw.BackendConfig{{ID: "app", URL: deadBackendURL(t) + "/base"}},
		BackendError: &sw.ResponseConfig{Body: "$uri"},
		Locations: []sw.LocationConfig{{
			Path: "/api/", Backends: []string{"app"},
			Rewrite: []sw.PathRewriteRule{{Prefix: "/api", Replacement: strp("/internal")}},
		}},
	})
	rec := serve(p, http.MethodGet, "http://x/api/users")
	if rec.Code != http.StatusBadGateway || rec.Body.String() != "/api/users" {
		t.Fatalf("backend error = %d %q, want 502 with public path", rec.Code, rec.Body.String())
	}
}

func TestPathRewriteValidation(t *testing.T) {
	tests := []struct {
		rule sw.PathRewriteRule
		want string
	}{
		{sw.PathRewriteRule{Prefix: "/api", Regex: "/api", Replacement: strp("")}, "exactly one"},
		{sw.PathRewriteRule{Replacement: strp("")}, "exactly one"},
		{sw.PathRewriteRule{Prefix: "/api"}, "replacement is required"},
		{sw.PathRewriteRule{Prefix: "api", Replacement: strp("")}, "prefix must start"},
		{sw.PathRewriteRule{Prefix: "/api", Replacement: strp("relative")}, "replacement must start"},
		{sw.PathRewriteRule{Prefix: "/api", Replacement: strp("/next?q=1")}, "replacement must start"},
		{sw.PathRewriteRule{Regex: "/api/(", Replacement: strp("/next")}, "invalid regex"},
		{sw.PathRewriteRule{Regex: "/one)|(/two", Replacement: strp("/next")}, "invalid regex"},
		{sw.PathRewriteRule{Regex: "/api/(.*)", Replacement: strp("/$2")}, "unknown replacement reference"},
		{sw.PathRewriteRule{Regex: "/api/(.*)", Replacement: strp("/${unknown}")}, "unknown replacement reference"},
		{sw.PathRewriteRule{Regex: "/api", Replacement: strp("/$broken")}, "invalid replacement reference"},
	}
	for _, tt := range tests {
		cfg := sw.Config{
			Backends:  []sw.BackendConfig{{ID: "app", URL: "http://localhost:9001"}},
			Locations: []sw.LocationConfig{{Path: "/", Backends: []string{"app"}, Rewrite: []sw.PathRewriteRule{tt.rule}}},
		}
		if err := sw.ValidateConfig(cfg); err == nil || !strings.Contains(err.Error(), `location "/": rewrite[0]:`) || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("ValidateConfig(%+v) = %v, want %q", tt.rule, err, tt.want)
		}
	}
	for _, kind := range []string{"static", "response"} {
		cfg := sw.Config{Locations: []sw.LocationConfig{{Path: "/", Type: kind, Rewrite: []sw.PathRewriteRule{{Prefix: "/", Replacement: strp("")}}}}}
		if err := sw.ValidateConfig(cfg); err == nil || !strings.Contains(err.Error(), "rewrite is only valid") {
			t.Errorf("ValidateConfig() for %s location = %v", kind, err)
		}
	}
}
