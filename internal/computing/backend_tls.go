package computing

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

// Model backends are reached over plain HTTP on this machine, or over HTTPS
// when one is a remote API. Every client facing them used to skip certificate
// verification, while sending the model's api_key: anyone on the path to a
// remote backend could present any certificate and read the key and the
// traffic. Certificates are now verified, and a backend with a self-signed
// certificate is allowed only when its model says so with "tls_insecure".
//
// The opt-out is per host, not per client: the clients are shared by every
// model, so the check runs when the connection is dialled, against the set
// of hosts whose models opted out.

// insecureTLSHosts holds the hostnames, lower-cased and without a port, of
// endpoints whose model sets tls_insecure.
var insecureTLSHosts atomic.Pointer[map[string]bool]

// backendRootCAs overrides the system roots. Tests only.
var backendRootCAs *x509.CertPool

// setInsecureTLSHosts replaces the opt-out set from the current mappings.
func setInsecureTLSHosts(mappings map[string]ModelMapping) {
	hosts := map[string]bool{}
	for _, m := range mappings {
		if !m.TLSInsecure {
			continue
		}
		for _, ep := range []string{m.Endpoint, m.LocalEndpoint} {
			if h := endpointHostname(ep); h != "" {
				hosts[h] = true
			}
		}
	}
	insecureTLSHosts.Store(&hosts)
}

func endpointHostname(ep string) string {
	u, err := url.Parse(strings.TrimSpace(ep))
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

func tlsInsecureHost(serverName string) bool {
	hosts := insecureTLSHosts.Load()
	return hosts != nil && (*hosts)[strings.ToLower(serverName)]
}

// dialBackendTLS opens a TLS connection to a model backend, verifying its
// certificate unless the host opted out. The decision is made here, where the
// dialled host is known; a tls.Config callback does not see it for an IP
// address, which is how most backends on a LAN are named.
//
// HTTP/1.1 only: a custom TLS dial does not get HTTP/2 for free, and the
// backends this talks to (llama.cpp, vLLM, SGLang, proxies) all serve 1.1.
func dialBackendTLS(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	raw, err := (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	conn := tls.Client(raw, &tls.Config{
		ServerName:         host,
		RootCAs:            backendRootCAs,
		InsecureSkipVerify: tlsInsecureHost(host),
		NextProtos:         []string{"http/1.1"},
	})
	// The transport's TLSHandshakeTimeout does not apply to a custom dial.
	hctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := conn.HandshakeContext(hctx); err != nil {
		raw.Close()
		return nil, err
	}
	return conn, nil
}
