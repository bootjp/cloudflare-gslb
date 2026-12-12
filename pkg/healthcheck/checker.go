package healthcheck

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"sync/atomic"
	"time"

	"github.com/bootjp/cloudflare-gslb/config"
	"github.com/cockroachdb/errors"
	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

type Checker interface {
	Check(ip string) error
}

// CheckContext passes cancellation to checkers that support it while preserving
// the Checker interface for existing callers.
func CheckContext(ctx context.Context, checker Checker, target string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if contextual, ok := checker.(interface {
		CheckContext(context.Context, string) error
	}); ok {
		return contextual.CheckContext(ctx, target)
	}
	return checker.Check(target)
}

var (
	ErrUnknownHealthCheckType = errors.New("unknown health check type")
	ErrUnexpectedStatusCode   = errors.New("unexpected status code")
	ErrUnexpectedICMPType     = errors.New("unexpected ICMP message type")
)

const schemeHTTPS = "https"

func NewChecker(hc config.HealthCheck) (Checker, error) {
	switch hc.Type {
	case "url":
		return &URLChecker{Timeout: time.Duration(hc.Timeout) * time.Second, Headers: hc.Headers, Host: hc.Host}, nil
	case schemeHTTP:
		return &HttpChecker{
			Endpoint: hc.Endpoint,
			Host:     hc.Host,
			Timeout:  time.Duration(hc.Timeout) * time.Second,
			Scheme:   schemeHTTP,
			Headers:  hc.Headers,
		}, nil
	case schemeHTTPS:
		return &HttpChecker{
			Endpoint:           hc.Endpoint,
			Host:               hc.Host,
			Timeout:            time.Duration(hc.Timeout) * time.Second,
			Scheme:             schemeHTTPS,
			InsecureSkipVerify: hc.InsecureSkipVerify,
			Headers:            hc.Headers,
		}, nil
	case "icmp":
		return &IcmpChecker{
			Timeout: time.Duration(hc.Timeout) * time.Second,
		}, nil
	default:
		return nil, errors.WithStack(ErrUnknownHealthCheckType)
	}
}

type HttpChecker struct {
	Endpoint           string
	Host               string
	Timeout            time.Duration
	Scheme             string
	InsecureSkipVerify bool
	Headers            map[string]string
}

func (h *HttpChecker) Check(ip string) error {
	return h.CheckContext(context.Background(), ip)
}

func (h *HttpChecker) CheckContext(parent context.Context, ip string) error {
	u := &url.URL{
		Scheme: h.Scheme,
		Host:   ip,
		Path:   h.Endpoint,
	}
	url := u.String()

	ctx, cancel := context.WithTimeout(parent, h.Timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return errors.WithStack(err)
	}

	if h.Host != "" {
		req.Host = h.Host
	}

	setProbeHeaders(req, h.Headers)

	transport := &http.Transport{Proxy: http.ProxyFromEnvironment}
	if defaultTransport, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = defaultTransport.Clone()
	}
	client := &http.Client{Transport: transport}
	trace := newProbeTrace()
	probeScheme := h.Scheme
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace.clientTrace()))
	// A redirect is a new request. Keep its timing separate from the response
	// that caused the redirect, while preserving the original timeout.
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		trace = newProbeTrace()
		probeScheme = req.URL.Scheme
		*req = *req.WithContext(httptrace.WithClientTrace(ctx, trace.clientTrace()))
		return nil
	}

	// HTTPSの場合はTLS設定を追加
	if h.Scheme == schemeHTTPS {
		// #nosec G402 - InsecureSkipVerifyはユーザー設定に基づいて必要に応じて有効化される
		// このオプションは自己署名証明書を使用する環境でのヘルスチェックを可能にするために提供されている
		transport.TLSClientConfig = &tls.Config{
			InsecureSkipVerify: h.InsecureSkipVerify,
			ServerName:         h.Host, // proper SNI for certificate validation
		}
	}
	defer client.CloseIdleConnections()

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", trace.summary(probeScheme, ""), err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return fmt.Errorf("%w: %s (%s)", ErrUnexpectedStatusCode, resp.Status, trace.summary(probeScheme, "http_status"))
	}

	return nil
}

func setProbeHeaders(req *http.Request, headers map[string]string) {
	for key, value := range headers {
		if key != "" {
			req.Header.Set(key, value)
		}
	}
}

var icmpSequence atomic.Uint32

type IcmpChecker struct {
	Timeout time.Duration
}

func (i *IcmpChecker) Check(ip string) error {
	return i.CheckContext(context.Background(), ip)
}

func (i *IcmpChecker) CheckContext(parent context.Context, ip string) error {
	ctx, cancel := context.WithTimeout(parent, i.Timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}

	var protocol int
	var network string

	if isIPv6(ip) {
		network = "ip6:ipv6-icmp"
		protocol = 58
	} else {
		network = "ip4:icmp"
		protocol = 1
	}

	conn, err := icmp.ListenPacket(network, "")
	if err != nil {
		return errors.WithStack(err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	echo := &icmp.Echo{
		ID:   os.Getpid() & 0xffff,
		Seq:  int(icmpSequence.Add(1) & 0xffff),
		Data: []byte(rand.Text()),
	}
	msg := icmp.Message{Type: getICMPType(protocol), Body: echo}
	binMsg, err := msg.Marshal(nil)
	if err != nil {
		return errors.WithStack(err)
	}
	target := net.ParseIP(ip)
	if _, err := conn.WriteTo(binMsg, &net.IPAddr{IP: target}); err != nil {
		return errors.WithStack(errors.Join(ctx.Err(), err))
	}
	return waitForICMPEcho(ctx, conn, protocol, target, echo)
}

type icmpReader interface {
	ReadFrom([]byte) (int, net.Addr, error)
}

func waitForICMPEcho(ctx context.Context, conn icmpReader, protocol int, target net.IP, probe *icmp.Echo) error {
	reply := make([]byte, 1500)
	for ctx.Err() == nil {
		n, from, err := conn.ReadFrom(reply)
		if err != nil {
			return errors.WithStack(errors.Join(ctx.Err(), err))
		}
		source, ok := from.(*net.IPAddr)
		if !ok || !source.IP.Equal(target) {
			continue
		}
		if matchesICMPEcho(protocol, reply[:n], probe) {
			return ctx.Err()
		}
	}
	return ctx.Err()
}

func matchesICMPEcho(protocol int, reply []byte, probe *icmp.Echo) bool {
	msg, err := icmp.ParseMessage(protocol, reply)
	if err != nil || msg.Type != getICMPEchoReplyType(protocol) || msg.Code != 0 {
		return false
	}
	echo, ok := msg.Body.(*icmp.Echo)
	return ok && echo.ID == probe.ID && echo.Seq == probe.Seq && bytes.Equal(echo.Data, probe.Data)
}

func isIPv6(ip string) bool {
	parsedIP := net.ParseIP(ip)
	return parsedIP != nil && parsedIP.To4() == nil
}

func getICMPType(protocol int) icmp.Type {
	if protocol == 58 {
		return ipv6.ICMPTypeEchoRequest
	}
	return ipv4.ICMPTypeEcho
}

func getICMPEchoReplyType(protocol int) icmp.Type {
	if protocol == 58 {
		return ipv6.ICMPTypeEchoReply
	}
	return ipv4.ICMPTypeEchoReply
}
