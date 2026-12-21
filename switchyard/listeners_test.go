package switchyard

import (
	"net"
	"net/http"
	"strings"
	"testing"
)

func TestBindServersReleasesPrimaryOnRedirectBindFailure(t *testing.T) {
	redirect, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer redirect.Close()
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	primary := probe.Addr().String()
	probe.Close()

	p := &Proxy{listenerTLS: &listenerTLS{redirectListen: redirect.Addr().String()}}
	servers, err := p.bindServers(primary, http.NotFoundHandler())
	if err == nil || !strings.Contains(err.Error(), "listen for HTTP redirects") {
		servers.close()
		t.Fatalf("bindServers() = %v, want redirect bind failure", err)
	}
	rebound, err := net.Listen("tcp", primary)
	if err != nil {
		t.Fatalf("primary listener was not released: %v", err)
	}
	rebound.Close()
}
