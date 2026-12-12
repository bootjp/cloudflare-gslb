package cloudflare

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"time"

	"github.com/cloudflare/cloudflare-go/v7/option"
)

type mutationGuardKey struct{}

var errMutationRedirect = errors.New("unexpected redirect of Cloudflare DNS write")

var mutationHTTPClient = newMutationHTTPClient(http.DefaultTransport)

func newMutationHTTPClient(base http.RoundTripper) *http.Client {
	transport := &http.Transport{Proxy: http.ProxyFromEnvironment}
	if baseTransport, ok := base.(*http.Transport); ok {
		transport = baseTransport.Clone()
	}
	// Avoid transport-level replays: HTTP/2 can retry refused streams and
	// HTTP/1 can retry requests on reused connections before the SDK sees
	// the error. A fresh HTTP/1.1 connection sends at most one request.
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	transport.Protocols = protocols
	transport.TLSNextProto = nil
	if transport.TLSClientConfig != nil {
		transport.TLSClientConfig.NextProtos = []string{"http/1.1"}
	}
	transport.DisableKeepAlives = true
	if transport.ResponseHeaderTimeout == 0 {
		// Supplying our own client bypasses the Cloudflare SDK default.
		transport.ResponseHeaderTimeout = 10 * time.Minute
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return errMutationRedirect
		},
	}
}

// WithMutationGuard checks that the caller still holds the shared priority lock
// before each Cloudflare request that changes DNS.
func WithMutationGuard(ctx context.Context, guard func(context.Context) error) context.Context {
	return context.WithValue(ctx, mutationGuardKey{}, guard)
}

func mutationOptions(ctx context.Context) []option.RequestOption {
	guard, ok := ctx.Value(mutationGuardKey{}).(func(context.Context) error)
	if !ok {
		return nil
	}
	// A timed-out write may have reached Cloudflare. Let the next check read
	// back current state instead of automatically retrying an ambiguous write.
	return []option.RequestOption{
		option.WithMaxRetries(0),
		// The default HTTP client follows redirects inside Do, below the SDK
		// middleware. Block redirects so no write can bypass the guard.
		option.WithHTTPClient(mutationHTTPClient),
		option.WithMiddleware(guardMutation(guard)),
	}
}

func guardMutation(guard func(context.Context) error) option.Middleware {
	return func(request *http.Request, next option.MiddlewareNext) (*http.Response, error) {
		var rejected atomic.Pointer[error]
		trace := &httptrace.ClientTrace{
			// The transport calls GotConn after dialing and TLS setup but
			// before it writes the request. Close the socket if the lock
			// disappeared during connection setup.
			GotConn: func(info httptrace.GotConnInfo) {
				if err := guard(request.Context()); err != nil {
					rejected.Store(&err)
					_ = info.Conn.Close()
				}
			},
		}
		ctx := httptrace.WithClientTrace(request.Context(), trace)
		response, err := next(request.WithContext(ctx))
		if denied := rejected.Load(); denied != nil {
			return nil, *denied
		}
		return response, err
	}
}
