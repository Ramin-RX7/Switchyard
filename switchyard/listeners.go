package switchyard

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"syscall"
	"time"
)

type boundServer struct {
	server   *http.Server
	listener net.Listener
}

type boundServers []boundServer

// bindServers reserves all configured addresses before either starts serving.
func (p *Proxy) bindServers(addr string, handler http.Handler) (boundServers, error) {
	main := p.newHTTPServer(addr, handler)
	if p.listenerTLS != nil {
		main.TLSConfig = &tls.Config{Certificates: []tls.Certificate{p.listenerTLS.certificate}}
	}
	primary, err := net.Listen("tcp", main.Addr)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", main.Addr, err)
	}
	servers := boundServers{{server: main, listener: primary}}
	if p.listenerTLS != nil && p.listenerTLS.redirectListen != "" {
		redirect := p.newHTTPServer(p.listenerTLS.redirectListen, http.HandlerFunc(p.listenerTLS.redirectHTTP))
		redirect.DisableGeneralOptionsHandler = true
		listener, err := net.Listen("tcp", redirect.Addr)
		if err != nil {
			primary.Close()
			return nil, fmt.Errorf("listen for HTTP redirects on %s: %w", redirect.Addr, err)
		}
		servers = append(servers, boundServer{server: redirect, listener: listener})
	}
	return servers, nil
}

func (servers boundServers) close() {
	for _, endpoint := range servers {
		endpoint.server.Close()
		endpoint.listener.Close()
	}
}

func (servers boundServers) serve(signals <-chan os.Signal, reload func(bool)) error {
	errs := make(chan error, len(servers))
	for _, endpoint := range servers {
		scheme := "http"
		if endpoint.server.TLSConfig != nil {
			scheme = "https"
		}
		log.Printf("switchyard: listening on %s://%s", scheme, endpoint.listener.Addr())
		go func() {
			if endpoint.server.TLSConfig != nil {
				errs <- endpoint.server.ServeTLS(endpoint.listener, "", "")
				return
			}
			errs <- endpoint.server.Serve(endpoint.listener)
		}()
	}
	for {
		select {
		case err := <-errs:
			return err
		case sig := <-signals:
			switch sig {
			case syscall.SIGHUP, syscall.SIGUSR2:
				if reload != nil {
					reload(sig == syscall.SIGUSR2)
				}
			default:
				return servers.shutdown()
			}
		}
	}
}

func (servers boundServers) shutdown() error {
	log.Printf("switchyard: shutting down, draining in-flight requests…")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	errs := make(chan error, len(servers))
	for _, endpoint := range servers {
		go func() { errs <- endpoint.server.Shutdown(ctx) }()
	}
	var err error
	for range servers {
		err = errors.Join(err, <-errs)
	}
	return err
}
