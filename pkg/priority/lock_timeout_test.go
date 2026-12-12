package priority

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bootjp/cloudflare-gslb/config"
	"github.com/jackc/pgx/v5"
)

type postgresResponses struct {
	client net.Conn
	block  *atomic.Bool
}

func (r postgresResponses) Write(data []byte) (int, error) {
	if r.block.Load() {
		return len(data), nil
	}
	return r.client.Write(data)
}

func TestUnresponsivePostgresSocketCancelsAndDiscardsSession(t *testing.T) {
	t.Run("guard", func(t *testing.T) { checkUnresponsivePostgresSocket(t, false) })
	t.Run("monitor", func(t *testing.T) { checkUnresponsivePostgresSocket(t, true) })
}

func checkUnresponsivePostgresSocket(t *testing.T, monitor bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	db, block := openPostgresReplyProxy(t, ctx)
	var oldPID int
	if err := db.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&oldPID); err != nil {
		t.Fatal(err)
	}
	store := &Store{db: db}
	record := newRecord(t.Name(), config.OriginConfig{Name: "probe.example.com", RecordType: "A"})
	ticks := make(chan time.Time, 1)
	err := store.withOrder(ctx, record, ticks, func(checkCtx context.Context, _ State, guard func(context.Context) error) error {
		t.Helper()
		// All writes still reach PostgreSQL. Drop only the replies so the live
		// socket has no EOF or server error to wake up the reader.
		block.Store(true)
		defer block.Store(false)
		if monitor {
			ticks <- time.Now()
			<-checkCtx.Done()
		}
		err := guard(checkCtx)
		if checkCtx.Err() == nil || ctx.Err() != nil {
			t.Errorf("check was not cancelled before the outer deadline: %v", err)
		}
		return err
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("unresponsive socket did not report the guard deadline: %v", err)
	}
	var newPID int
	if err := db.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&newPID); err != nil {
		t.Fatal(err)
	}
	if oldPID == newPID {
		t.Fatal("connection with a failed guard was reused")
	}
}

func openPostgresReplyProxy(t *testing.T, ctx context.Context) (*sql.DB, *atomic.Bool) {
	t.Helper()
	dsn := os.Getenv("GSLB_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set GSLB_TEST_POSTGRES_DSN to a disposable PostgreSQL database")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	var block atomic.Bool
	cfg.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		backend, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		client, proxy := net.Pipe()
		go func() {
			defer backend.Close()
			defer proxy.Close()
			_, _ = io.Copy(backend, proxy)
		}()
		go func() {
			defer proxy.Close()
			_, _ = io.Copy(postgresResponses{proxy, &block}, backend)
		}()
		return client, nil
	}
	db := openPostgresDB(cfg)
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	if err := initialize(ctx, db); err != nil {
		t.Fatal(err)
	}
	return db, &block
}

func TestCommitTimeoutDiscardsSessionAfterReplyIsLost(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	db, block := openPostgresReplyProxy(t, ctx)
	var oldPID int
	if err := db.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&oldPID); err != nil {
		t.Fatal(err)
	}
	record := newRecord(t.Name(), config.OriginConfig{Name: "commit.example.com", RecordType: "A"})
	store := &Store{db: db}
	err := store.withLockedRecord(ctx, record, func(tx pgx.Tx, state State) error {
		if _, err := tx.Exec(ctx, `
			UPDATE gslb_priority_overrides SET revision = $2 WHERE record_id = $1`,
			record.ID, state.Revision+1); err != nil {
			return err
		}
		// PostgreSQL receives and applies COMMIT, but the client waits for a
		// response that will never arrive on this connection.
		block.Store(true)
		return nil
	})
	block.Store(false)
	if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("COMMIT wait was not independently bounded: %v (parent: %v)", err, ctx.Err())
	}

	var newPID int
	if err := db.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&newPID); err != nil {
		t.Fatal(err)
	}
	if newPID == oldPID {
		t.Fatal("connection with an ambiguous COMMIT was reused")
	}
	state, err := store.Read(ctx, record)
	if err != nil || state.Revision != 1 {
		t.Fatalf("expected PostgreSQL to have committed before the reply was lost: %+v, %v", state, err)
	}
}
