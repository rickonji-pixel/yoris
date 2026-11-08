package sandbox

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// A network-none task reaches this proxy only through a per-grant Unix socket.
// DNS resolution and destination checks happen here, never in the task container.
type permissionProxy struct {
	allowed   map[string]bool
	transport *http.Transport
	resolver  *net.Resolver
}

func publicIP(ip net.IP) bool {
	if ip == nil || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
		return false
	}
	// IsGlobalUnicast also includes shared/benchmark/documentation ranges.
	// In particular 100.100.100.200 is a cloud metadata address, not public egress.
	blocked := []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "2001::/23", "2001:db8::/32", "2002::/16", "3fff::/16"}
	if ip.To4() == nil {
		_, global, _ := net.ParseCIDR("2000::/3")
		if !global.Contains(ip) {
			return false
		} // excludes NAT64 and local transition prefixes
	}
	for _, prefix := range blocked {
		_, network, _ := net.ParseCIDR(prefix)
		if network.Contains(ip) {
			return false
		}
	}
	return true
}
func (p *permissionProxy) dial(ctx context.Context, network, address string) (net.Conn, error) {
	if !p.allowed[strings.ToLower(address)] {
		return nil, fmt.Errorf("destination not granted")
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	ips, err := p.resolver.LookupIPAddr(ctx, host)
	if err != nil || len(ips) == 0 {
		return nil, fmt.Errorf("DNS failed")
	}
	for _, v := range ips {
		if !publicIP(v.IP) {
			return nil, fmt.Errorf("non-public destination denied")
		}
	}
	return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
}
func (p *permissionProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		conn, err := p.dial(r.Context(), "tcp", r.Host)
		if err != nil {
			http.Error(w, "destination denied", 403)
			return
		}
		defer conn.Close()
		client, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer client.Close()
		deadline := time.Now().Add(2 * time.Minute)
		conn.SetDeadline(deadline)
		client.SetDeadline(deadline)
		buf.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
		buf.Flush()
		done := make(chan struct{})
		go func() { io.Copy(conn, io.LimitReader(buf, 64*1024*1024)); conn.Close(); close(done) }()
		io.Copy(client, io.LimitReader(conn, 64*1024*1024))
		client.Close()
		conn.Close()
		<-done
		return
	}
	if r.URL.Scheme != "http" || r.URL.User != nil {
		http.Error(w, "HTTP proxy request required", 400)
		return
	}
	destination := r.URL.Host
	if !strings.Contains(destination, ":") {
		destination = net.JoinHostPort(destination, "80")
	}
	if !p.allowed[strings.ToLower(destination)] {
		http.Error(w, "destination denied", 403)
		return
	}
	q := r.Clone(r.Context())
	q.RequestURI = ""
	q.Host = q.URL.Host
	q.Body = http.MaxBytesReader(w, q.Body, 64*1024*1024)
	q.Header.Del("Proxy-Authorization")
	q.Header.Del("Proxy-Connection")
	q.Header.Del("Connection")
	q.Header.Del("Upgrade")
	q.Close = true
	res, err := p.transport.RoundTrip(q)
	if err != nil {
		http.Error(w, "destination denied/unavailable", 502)
		return
	}
	defer res.Body.Close()
	for k, values := range res.Header {
		if strings.EqualFold(k, "Connection") || strings.EqualFold(k, "Upgrade") {
			continue
		}
		for _, v := range values {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(res.StatusCode)
	io.Copy(w, io.LimitReader(res.Body, 64*1024*1024))
}
func Proxy(ctx context.Context, args []string) error {
	if len(args) == 1 && args[0] == "relay" {
		// No socket in the ordinary offline environment: stay alive without a listener.
		if _, err := os.Stat("/egress/proxy.sock"); err != nil {
			<-ctx.Done()
			return nil
		}
		l, err := net.Listen("tcp", "127.0.0.1:18080")
		if err != nil {
			return err
		}
		defer l.Close()
		go func() { <-ctx.Done(); l.Close() }()
		for {
			a, err := l.Accept()
			if err != nil {
				return nil
			}
			go func() {
				defer a.Close()
				b, err := net.Dial("unix", "/egress/proxy.sock")
				if err != nil {
					return
				}
				defer b.Close()
				done := make(chan struct{})
				go func() { io.Copy(b, a); b.Close(); close(done) }()
				io.Copy(a, b)
				a.Close()
				b.Close()
				<-done
			}()
		}
	}
	if len(args) == 0 {
		return fmt.Errorf("proxy requires allowed destinations")
	}
	allowed := map[string]bool{}
	for _, address := range args {
		if err := validNetworkDestination(address); err != nil {
			return err
		}
		allowed[strings.ToLower(address)] = true
	}
	p := &permissionProxy{allowed: allowed, resolver: net.DefaultResolver}
	p.transport = &http.Transport{Proxy: nil, DialContext: p.dial, ResponseHeaderTimeout: 15 * time.Second, DisableKeepAlives: true}
	_ = os.Remove("/egress/proxy.sock")
	l, err := net.Listen("unix", "/egress/proxy.sock")
	if err != nil {
		return err
	}
	defer l.Close()
	if err = os.Chmod("/egress/proxy.sock", 0666); err != nil {
		return err
	}
	server := &http.Server{Handler: p, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 2 * time.Minute, MaxHeaderBytes: 16384}
	go func() { <-ctx.Done(); server.Close() }()
	err = server.Serve(l)
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}
func validNetworkDestination(value string) error {
	host, port, err := net.SplitHostPort(value)
	if err != nil || (port != "80" && port != "443") || net.ParseIP(host) != nil || len(host) > 253 || !strings.Contains(host, ".") {
		return fmt.Errorf("network target must be a public DNS hostname with port 80 or 443")
	}
	for _, r := range host {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-') {
			return fmt.Errorf("invalid network hostname")
		}
	}
	u, err := url.Parse("http://" + value)
	if err != nil || u.User != nil {
		return fmt.Errorf("invalid destination")
	}
	return nil
}
