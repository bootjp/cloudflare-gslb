package priority

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/bootjp/cloudflare-gslb/config"
)

func TestLostPostgresSessionCancelsStaleCheck(t *testing.T) {
	t.Run("pending write", func(t *testing.T) { checkLostPostgresSession(t, false) })
	t.Run("in-flight context", func(t *testing.T) { checkLostPostgresSession(t, true) })
}

func checkLostPostgresSession(t *testing.T, inFlight bool) {
	t.Helper()
	dsn := os.Getenv("GSLB_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set GSLB_TEST_POSTGRES_DSN to a disposable PostgreSQL database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	worker, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = worker.Close() }()
	operator, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = operator.Close() }()
	record := newRecord(t.Name(), config.OriginConfig{
		Name: "lock.example.com", RecordType: "A", FailoverIPs: []string{"192.0.2.2"},
	})

	// Check a known dedicated PostgreSQL connection so only this test session
	// is terminated. The operator has a separate connection pool.
	worker.db.SetMaxOpenConns(1)
	var pid int
	if err := worker.db.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	ready := make(chan State, 1)
	operatorSaved := make(chan struct{})
	done := make(chan error, 1)
	var ticks <-chan time.Time
	if inFlight {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		ticks = ticker.C
	}
	go func() {
		done <- worker.withOrder(ctx, record, ticks, func(checkCtx context.Context, state State, guard func(context.Context) error) error {
			ready <- state
			select {
			case <-operatorSaved:
			case <-ctx.Done():
				return ctx.Err()
			}
			if inFlight {
				select {
				case <-checkCtx.Done():
					if ctx.Err() != nil {
						t.Error("watchdog failed to cancel the check before its deadline")
					}
					return context.Cause(checkCtx)
				case <-ctx.Done():
					t.Error("watchdog did not detect the lost lock")
					return ctx.Err()
				}
			}
			if checkCtx.Err() != nil {
				t.Error("check was already cancelled before the write guard ran")
			}
			// A write that has not yet been sent must fail even if the
			// periodic check has not noticed the lost lock yet.
			err := guard(checkCtx)
			if err == nil {
				t.Error("stale DNS mutation was authorized after the lock was lost")
				return nil
			}
			if context.Cause(checkCtx) == nil {
				t.Error("DNS request context was not cancelled")
			}
			return err
		})
	}()
	var state State
	select {
	case state = <-ready:
	case err := <-done:
		t.Fatalf("check failed before taking lock: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var killed bool
	if err := operator.db.QueryRowContext(ctx, `SELECT pg_terminate_backend($1)`, pid).Scan(&killed); err != nil || !killed {
		t.Fatalf("could not end worker PostgreSQL session: %t, %v", killed, err)
	}
	if err := operator.SetPaused(ctx, record, state.Revision, "192.0.2.2", true); err != nil {
		t.Fatal(err)
	}
	close(operatorSaved)
	if err := <-done; err == nil {
		t.Fatal("stale check reported success")
	}
}
