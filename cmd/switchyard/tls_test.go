package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	sw "github.com/Ramin-RX7/Switchyard/switchyard"
)

func testCertificate(t *testing.T, dir string, serial int64) (*sw.TLSConfig, *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		NotBefore:    now.Add(-time.Minute),
		NotAfter:     now.Add(time.Hour),
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	certDER, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &sw.TLSConfig{
		CertFile: filepath.Join(dir, fmt.Sprintf("cert-%d.pem", serial)),
		KeyFile:  filepath.Join(dir, fmt.Sprintf("key-%d.pem", serial)),
	}
	for _, file := range []struct {
		path, kind string
		der        []byte
	}{{cfg.CertFile, "CERTIFICATE", certDER}, {cfg.KeyFile, "PRIVATE KEY", keyDER}} {
		if err := os.WriteFile(file.path, pem.EncodeToMemory(&pem.Block{Type: file.kind, Bytes: file.der}), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	certificate, err := x509.ParseCertificate(certDER)
	if err != nil {
		t.Fatal(err)
	}
	return cfg, certificate
}

func writeTLSConfig(t *testing.T, dir string, cfg sw.Config) {
	t.Helper()
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "switchyard.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func startTestServer(t *testing.T, ctx context.Context, dir string, wantListeners int) (*exec.Cmd, map[string]string) {
	t.Helper()
	log, err := os.CreateTemp(dir, "server-*.log")
	if err != nil {
		t.Fatal(err)
	}
	cmd := cliCommand(t, ctx, dir)
	cmd.Stderr = log
	err = cmd.Start()
	log.Close()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	})

	addresses := map[string]string{}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		output, err := os.ReadFile(log.Name())
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(output), "\n") {
			_, address, ok := strings.Cut(line, "switchyard: listening on ")
			if ok {
				scheme, host, _ := strings.Cut(address, "://")
				addresses[scheme] = host
			}
		}
		if len(addresses) == wantListeners {
			return cmd, addresses
		}
		time.Sleep(10 * time.Millisecond)
	}
	output, _ := os.ReadFile(log.Name())
	t.Fatalf("expected %d listeners, got %v\n%s", wantListeners, addresses, output)
	return nil, nil
}

func stopTestServer(t *testing.T, cmd *exec.Cmd, addresses map[string]string) {
	t.Helper()
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(cmd.Dir, "switchyard.pid")); !os.IsNotExist(err) {
		t.Errorf("pid file should be absent after shutdown, stat error = %v", err)
	}
	for _, addr := range addresses {
		if conn, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
			conn.Close()
			t.Errorf("listener %s still accepts connections", addr)
		}
	}
}

func TestHTTPSRedirectAndReload(t *testing.T) {
	dir := t.TempDir()
	first, firstCert := testCertificate(t, dir, 1)
	second, secondCert := testCertificate(t, dir, 2)
	redirect := &sw.TLSRedirectConfig{Listen: "127.0.0.1:0", Origin: "https://public.example:8443"}
	first.Redirect, second.Redirect = redirect, redirect
	var upstreamHits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		fmt.Fprintf(w, "%s %s %s", r.URL.Path, r.Header.Get("X-Forwarded-Proto"), r.Header.Get("X-Generation"))
	}))
	defer upstream.Close()
	cfg := sw.Config{
		Listen:     "127.0.0.1:0",
		Server:     &sw.ServerConfig{TLS: first},
		Backends:   []sw.BackendConfig{{ID: "app", URL: upstream.URL}},
		SetHeaders: map[string]string{"X-Forwarded-Proto": "$scheme", "X-Generation": "initial"},
	}
	writeTLSConfig(t, dir, cfg)
	if _, diagnostic, err := checkCommand(t, dir); err != nil {
		t.Fatalf("check failed: %v %s", err, diagnostic)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd, addresses := startTestServer(t, ctx, dir, 2)
	roots := x509.NewCertPool()
	roots.AddCert(firstCert)
	roots.AddCert(secondCert)
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}, DisableKeepAlives: true}
	client := &http.Client{Transport: transport, Timeout: time.Second}
	untrusted := &http.Client{Timeout: time.Second}
	if resp, err := untrusted.Get("https://" + addresses["https"] + "/"); err == nil {
		resp.Body.Close()
		t.Fatal("untrusted client accepted the test certificate")
	} else if _, ok := errors.AsType[*tls.CertificateVerificationError](err); !ok {
		t.Fatalf("untrusted request failed for a different reason: %v", err)
	}

	redirectClient := &http.Client{
		Timeout: time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequest(http.MethodPost, "http://"+addresses["http"]+"/a%2Fb?q=%2B", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "other.example"
	res, err := redirectClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if got := res.Header.Get("Location"); res.StatusCode != http.StatusPermanentRedirect || got != "https://public.example:8443/a%2Fb?q=%2B" {
		t.Fatalf("redirect = %d %q", res.StatusCode, got)
	}
	if got := upstreamHits.Load(); got != 0 {
		t.Fatalf("redirect requests should stay on the redirect listener, upstream hits = %d", got)
	}

	expectHTTPS := func(addr, want string, serial int64) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(15 * time.Millisecond) {
			resp, err := client.Get("https://" + addr + "/test")
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode == http.StatusOK && string(body) == want {
				if got := resp.TLS.PeerCertificates[0].SerialNumber.Int64(); got != serial {
					t.Fatalf("certificate serial = %d, want %d", got, serial)
				}
				return
			}
		}
		t.Fatalf("never received HTTPS body %q", want)
	}
	expectHTTPS(addresses["https"], "/test https initial", 1)

	cfg.Server.TLS = second
	cfg.SetHeaders["X-Generation"] = "reloaded"
	writeTLSConfig(t, dir, cfg)
	if output, err := cliCommand(t, ctx, dir, "reload").CombinedOutput(); err != nil {
		t.Fatalf("reload: %v %s", err, output)
	}
	expectHTTPS(addresses["https"], "/test https reloaded", 1)
	stopTestServer(t, cmd, addresses)

	cfg.Server.TLS.Redirect = nil
	writeTLSConfig(t, dir, cfg)
	cmd, addresses = startTestServer(t, ctx, dir, 1)
	expectHTTPS(addresses["https"], "/test https reloaded", 2)
	stopTestServer(t, cmd, addresses)
}

func TestCheckRejectsInvalidTLS(t *testing.T) {
	dir := t.TempDir()
	valid, _ := testCertificate(t, dir, 1)
	other, _ := testCertificate(t, dir, 2)
	corrupt := filepath.Join(dir, "corrupt.pem")
	if err := os.WriteFile(corrupt, []byte("invalid PEM"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		tls  sw.TLSConfig
		want string
	}{
		{"missing key setting", sw.TLSConfig{CertFile: valid.CertFile}, "cert_file and key_file are required"},
		{"missing certificate", sw.TLSConfig{CertFile: filepath.Join(dir, "missing.pem"), KeyFile: valid.KeyFile}, "no such file"},
		{"invalid PEM", sw.TLSConfig{CertFile: corrupt, KeyFile: valid.KeyFile}, "PEM"},
		{"mismatched key", sw.TLSConfig{CertFile: valid.CertFile, KeyFile: other.KeyFile}, "does not match"},
		{"invalid redirect listen", sw.TLSConfig{CertFile: valid.CertFile, KeyFile: valid.KeyFile, Redirect: &sw.TLSRedirectConfig{Listen: "localhost", Origin: "https://localhost"}}, "redirect.listen"},
		{"invalid redirect origin", sw.TLSConfig{CertFile: valid.CertFile, KeyFile: valid.KeyFile, Redirect: &sw.TLSRedirectConfig{Listen: ":0", Origin: "https://localhost/path?query"}}, "redirect.origin"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			writeTLSConfig(t, dir, sw.Config{Server: &sw.ServerConfig{TLS: &tt.tls}})
			if _, stderr, err := checkCommand(t, dir); err == nil || !strings.Contains(stderr, tt.want) {
				t.Fatalf("check = %v %q, expected %q", err, stderr, tt.want)
			}
		})
	}
}

func TestHTTPSStartupRejectsMismatchedKey(t *testing.T) {
	dir := t.TempDir()
	cfg, _ := testCertificate(t, dir, 1)
	other, _ := testCertificate(t, dir, 2)
	cfg.KeyFile = other.KeyFile
	writeTLSConfig(t, dir, sw.Config{
		Listen: "127.0.0.1:0",
		Server: &sw.ServerConfig{TLS: cfg},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	output, err := cliCommand(t, ctx, dir).CombinedOutput()
	if err == nil || !strings.Contains(string(output), "does not match") || strings.Contains(string(output), "listening on") {
		t.Fatalf("startup returned %v %q, want certificate mismatch before listening", err, output)
	}
	if _, err := os.Stat(filepath.Join(dir, "switchyard.pid")); !os.IsNotExist(err) {
		t.Errorf("pid file should be absent after failed startup, stat error = %v", err)
	}
}

func TestHTTPCompatibleWithoutTLS(t *testing.T) {
	dir := t.TempDir()
	writeTLSConfig(t, dir, sw.Config{
		Listen: "127.0.0.1:0",
		Locations: []sw.LocationConfig{{
			Path: "/", Type: "response", Response: &sw.ResponseConfig{Body: "plain HTTP"},
		}},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd, addresses := startTestServer(t, ctx, dir, 1)
	client := &http.Client{Timeout: time.Second}
	resp, err := client.Get("http://" + addresses["http"] + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || string(body) != "plain HTTP" {
		t.Fatalf("HTTP returned %d %q, read error = %v", resp.StatusCode, body, err)
	}
	stopTestServer(t, cmd, addresses)
}
