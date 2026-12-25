package main

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestCLIProcess lets the CLI tests exercise the real command entry point.
func TestCLIProcess(t *testing.T) {
	if os.Getenv("SWITCHYARD_TEST_CLI") != "1" {
		return
	}
	os.Args = append(os.Args[:1], os.Args[3:]...)
	main()
	os.Exit(0)
}

func cliCommand(t *testing.T, ctx context.Context, dir string, args ...string) *exec.Cmd {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, executable, append([]string{"-test.run=^TestCLIProcess$", "--"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "SWITCHYARD_TEST_CLI=1")
	return cmd
}

func checkCommand(t *testing.T, dir string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := cliCommand(t, ctx, dir, append([]string{"check"}, args...)...)
	var out, diagnostic bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &diagnostic
	err = cmd.Run()
	if ctx.Err() != nil {
		t.Fatal(ctx.Err())
	}
	return out.String(), diagnostic.String(), err
}

func TestVersionCommand(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dir := t.TempDir()
	out, err := cliCommand(t, ctx, dir, "version").Output()
	if err != nil || !strings.HasPrefix(string(out), "Switchyard dev (commit ") ||
		!strings.HasSuffix(string(out), ", "+runtime.Version()+")\n") {
		t.Fatalf("version returned %q, error %v", out, err)
	}
	if out, err := cliCommand(t, ctx, dir, "version", "extra").CombinedOutput(); err == nil ||
		!strings.Contains(string(out), "version takes no arguments") {
		t.Fatalf("version extra returned %q, error %v", out, err)
	}
}

func TestCheckAcceptsConfigWithoutStartingServer(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	dir := t.TempDir()
	config := fmt.Sprintf(`{"listen":%q,"logging":{"format":"{method}","outputs":["file"],"file":"access.log"}}`, listener.Addr().String())
	if err := os.WriteFile(filepath.Join(dir, "switchyard.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	out, diagnostic, err := checkCommand(t, dir)
	if err != nil || diagnostic != "" || out != "switchyard: configuration switchyard.json is valid\n" {
		t.Fatalf("check returned stdout %q, stderr %q, error %v", out, diagnostic, err)
	}
	for _, path := range []string{"access.log", "switchyard.pid"} {
		if _, err := os.Stat(filepath.Join(dir, path)); !os.IsNotExist(err) {
			t.Errorf("%s should be absent, stat error = %v", path, err)
		}
	}
}

func TestCheckAcceptsJSONCSample(t *testing.T) {
	const sample = "examples/switchyard.jsonc"
	out, diagnostic, err := checkCommand(t, "../..", "-config", sample)
	if err != nil || diagnostic != "" || out != "switchyard: configuration "+sample+" is valid\n" {
		t.Fatalf("check returned stdout %q, stderr %q, error %v", out, diagnostic, err)
	}
}

func TestCheckRejectsInvalidConfig(t *testing.T) {
	tests := []struct {
		name       string
		config     string
		diagnostic string
	}{
		{"missing file", "", "read config"},
		{"malformed JSON", `{`, "parse config"},
		{"unknown field", `{"litsen":":8080"}`, `unknown field "litsen"`},
		{"invalid route", `{"locations":[{"path":"/","backends":["missing"]}]}`, `unknown backend id "missing"`},
		{"invalid log format", `{"logging":{"format":"{missing}"}}`, "logging:"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.config != "" {
				if err := os.WriteFile(filepath.Join(dir, "custom.json"), []byte(tt.config), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			out, diagnostic, err := checkCommand(t, dir, "-config", "custom.json")
			if err == nil || out != "" || !strings.Contains(diagnostic, "custom.json") || !strings.Contains(diagnostic, tt.diagnostic) {
				t.Fatalf("check returned stdout %q, stderr %q, error %v", out, diagnostic, err)
			}
		})
	}
}

func TestCheckUsage(t *testing.T) {
	dir := t.TempDir()
	out, diagnostic, err := checkCommand(t, dir, "-h")
	if err != nil || out != "" || !strings.Contains(diagnostic, "-config") {
		t.Fatalf("check -h returned stdout %q, stderr %q, error %v", out, diagnostic, err)
	}
	for _, arg := range []string{"unexpected", "-unknown"} {
		out, diagnostic, err := checkCommand(t, dir, arg)
		if err == nil || out != "" || !strings.Contains(diagnostic, strings.TrimPrefix(arg, "-")) {
			t.Errorf("check %s returned stdout %q, stderr %q, error %v", arg, out, diagnostic, err)
		}
	}
}
