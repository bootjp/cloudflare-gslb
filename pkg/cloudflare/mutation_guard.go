package cloudflare

import (
	"context"
	"net/http"

	"github.com/cloudflare/cloudflare-go/v7/option"
)

type mutationGuardKey struct{}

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
		option.WithMiddleware(func(request *http.Request, next option.MiddlewareNext) (*http.Response, error) {
			if err := guard(request.Context()); err != nil {
				return nil, err
			}
			return next(request)
		}),
	}
}
