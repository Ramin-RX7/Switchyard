package switchyard

import (
	"crypto/tls"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// TLSConfig enables HTTPS with a PEM certificate chain and matching private key.
// The listener uses these files until the process restarts.
type TLSConfig struct {
	CertFile string             `json:"cert_file"`
	KeyFile  string             `json:"key_file"`
	Redirect *TLSRedirectConfig `json:"redirect"`
}

// TLSRedirectConfig enables an additional HTTP listener that redirects to Origin.
type TLSRedirectConfig struct {
	Listen string `json:"listen"`
	Origin string `json:"origin"`
}

type listenerTLS struct {
	certificate    tls.Certificate
	redirectListen string
	redirectOrigin url.URL
}

func (c Config) loadListenerTLS() (*listenerTLS, error) {
	if c.Server == nil || c.Server.TLS == nil {
		return nil, nil
	}
	settings := c.Server.TLS
	if strings.TrimSpace(settings.CertFile) == "" || strings.TrimSpace(settings.KeyFile) == "" {
		return nil, fmt.Errorf("server.tls: cert_file and key_file are required")
	}
	cert, err := tls.LoadX509KeyPair(settings.CertFile, settings.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("server.tls: load certificate %q and key %q: %w", settings.CertFile, settings.KeyFile, err)
	}
	config := &listenerTLS{certificate: cert}
	if settings.Redirect != nil {
		redirect := settings.Redirect
		if err := validateListenAddress(redirect.Listen); err != nil {
			return nil, fmt.Errorf("server.tls.redirect.listen %q: %w", redirect.Listen, err)
		}
		origin, err := parseRedirectOrigin(redirect.Origin)
		if err != nil {
			return nil, fmt.Errorf("server.tls.redirect.origin %q: %w", redirect.Origin, err)
		}
		config.redirectListen = redirect.Listen
		config.redirectOrigin = origin
	}
	return config, nil
}

func parseRedirectOrigin(raw string) (url.URL, error) {
	origin, err := url.Parse(raw)
	if err != nil {
		return url.URL{}, err
	}
	if origin.Scheme != "https" || origin.Hostname() == "" || origin.User != nil ||
		(origin.EscapedPath() != "" && origin.EscapedPath() != "/") || strings.ContainsAny(raw, "?#") {
		return url.URL{}, fmt.Errorf("expected an HTTPS origin containing only a host and optional port")
	}
	if port := origin.Port(); port != "" || strings.HasSuffix(origin.Host, ":") {
		number, err := strconv.Atoi(port)
		if err != nil || number < 1 || number > 65535 {
			return url.URL{}, fmt.Errorf("port must be between 1 and 65535")
		}
	}
	return *origin, nil
}

func (c *listenerTLS) redirectHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect || !strings.HasPrefix(r.URL.Path, "/") {
		http.Error(w, "switchyard: redirect requires a URL path", http.StatusBadRequest)
		return
	}
	target := c.redirectOrigin
	target.Path, target.RawPath = r.URL.Path, r.URL.RawPath
	target.RawQuery, target.ForceQuery = r.URL.RawQuery, r.URL.ForceQuery
	http.Redirect(w, r, target.String(), http.StatusPermanentRedirect)
}
