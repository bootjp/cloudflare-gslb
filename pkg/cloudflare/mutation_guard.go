package cloudflare

import (
	"context"
	"errors"
	"net/http"

	"github.com/cloudflare/cloudflare-go/v7/option"
)

type mutationGuardKey struct{}

var errMutationRedirect = errors.New("unexpected redirect of Cloudflare DNS write")

var mutationHTTPClient = &http.Client{
	CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return errMutationRedirect
	},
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
		option.WithMiddleware(func(request *http.Request, next option.MiddlewareNext) (*http.Response, error) {
			if err := guard(request.Context()); err != nil {
				return nil, err
			}
			return next(request)
		}),
	}
}
