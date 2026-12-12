package priority

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/bootjp/cloudflare-gslb/config"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

const databaseEnv = "GSLB_POSTGRES_DSN"

const transactionIOTimeout = 3 * time.Second

type State struct {
	Revision    int64
	Order       []int
	Paused      []string
	fingerprint string
}

type Store struct {
	db *sql.DB
}

func OpenConfigured(ctx context.Context, cfg *config.Config) (*Store, []Record, error) {
	if !cfg.SharedPriorities {
		return nil, nil, nil
	}
	dsn := os.Getenv(databaseEnv)
	if dsn == "" {
		return nil, nil, fmt.Errorf("%s is required with shared_priorities", databaseEnv)
	}
	records, err := Records(cfg)
	if err != nil {
		return nil, nil, err
	}
	store, err := Open(ctx, dsn)
	return store, records, err
}

func Open(ctx context.Context, dsn string) (*Store, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, errors.New("invalid PostgreSQL connection configuration")
	}
	db := openPostgresDB(cfg)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := initialize(ctx, db); err != nil {
		_ = db.Close()
		return nil, errors.New("could not connect to PostgreSQL or initialize the priority table")
	}
	return &Store{db: db}, nil
}

func openPostgresDB(cfg *pgx.ConnConfig) *sql.DB {
	// The default socket-deadline watcher interrupts the original I/O even
	// when the server is unreachable and pgx discards the failed session.
	cfg.DefaultQueryExecMode = pgx.QueryExecModeExec
	return stdlib.OpenDB(*cfg)
}

func initialize(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// Serialize catalog changes during concurrent daemon and cron startups.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(492336874091525171)`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS gslb_priority_overrides (
			record_id text PRIMARY KEY,
			revision bigint NOT NULL DEFAULT 0,
			fingerprint text NOT NULL DEFAULT '',
			group_order jsonb NOT NULL DEFAULT 'null',
			paused_targets jsonb NOT NULL DEFAULT '[]'
		)`); err != nil {
		return err
	}
	if err := migratePausedTargets(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS gslb_withdrawn_cnames (record_id text PRIMARY KEY)`); err != nil {
		return err
	}

	return tx.Commit()
}

func migratePausedTargets(ctx context.Context, tx *sql.Tx) error {
	var exists bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM pg_attribute
			WHERE attrelid = 'gslb_priority_overrides'::regclass
			AND attname = 'paused_targets' AND NOT attisdropped)`).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
		ALTER TABLE gslb_priority_overrides
		ADD COLUMN paused_targets jsonb NOT NULL DEFAULT '[]'`)
	return err
}

func (s *Store) Close() error {
	return s.db.Close()
}

func scanState(row interface{ Scan(...any) error }) (State, error) {
	var state State
	var order, paused []byte
	if err := row.Scan(&state.Revision, &state.fingerprint, &order, &paused); err != nil {
		return State{}, err
	}
	if err := json.Unmarshal(order, &state.Order); err != nil {
		return State{}, err
	}
	if err := json.Unmarshal(paused, &state.Paused); err != nil {
		return State{}, err
	}
	return state, nil
}

func (s *Store) Read(ctx context.Context, record Record) (State, error) {
	state, err := scanState(s.db.QueryRowContext(ctx, `
		SELECT revision, fingerprint, group_order, paused_targets
		FROM gslb_priority_overrides WHERE record_id = $1`, record.ID))
	if errors.Is(err, sql.ErrNoRows) {
		return State{}, nil
	}
	return state, err
}

// WithOrder supplies the locked order, a context cancelled if the DB session
// is lost, and a guard that callers must run immediately before a DNS write.
func (s *Store) WithOrder(ctx context.Context, record Record, check func(context.Context, State, func(context.Context) error) error) error {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	return s.withOrder(ctx, record, ticker.C, check)
}

func (s *Store) withOrder(ctx context.Context, record Record, ticks <-chan time.Time, check func(context.Context, State, func(context.Context) error) error) error {
	return s.withLockedRecord(ctx, record, func(tx pgx.Tx, state State) error {
		checkCtx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		// pgx transactions permit one query at a time. Serialize the periodic
		// health query and the check immediately before the DNS write.
		var guardMu sync.Mutex
		guard := func(requestCtx context.Context) error {
			guardMu.Lock()
			defer guardMu.Unlock()
			if err := context.Cause(checkCtx); err != nil {
				return err
			}
			queryCtx, stop := context.WithTimeout(requestCtx, transactionIOTimeout)
			defer stop()
			if _, err := tx.Exec(queryCtx, `SELECT 1`); err != nil {
				lost := fmt.Errorf("verify shared priority transaction: %w", err)
				cancel(lost)
				return lost
			}
			return context.Cause(checkCtx)
		}
		err := checkWhileLocked(checkCtx, ticks, guard, func() error {
			return check(checkCtx, state, guard)
		})
		return errors.Join(err, context.Cause(checkCtx))
	})
}

func checkWhileLocked(ctx context.Context, ticks <-chan time.Time, guard func(context.Context) error, check func() error) error {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-ticks:
				if guard(ctx) != nil {
					return
				}
			}
		}
	}()
	defer func() {
		close(stop)
		<-done
	}()
	return check()
}

func (s *Store) Save(ctx context.Context, record Record, revision int64, order []int) error {
	if order != nil {
		if err := record.ValidateOrder(order); err != nil {
			return err
		}
	}
	encoded, err := json.Marshal(order)
	if err != nil {
		return err
	}
	return s.withLockedRecord(ctx, record, func(tx pgx.Tx, state State) error {
		if revision != state.Revision {
			return ErrConflict
		}
		if order != nil {
			if err := record.CheckState(state); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `
			UPDATE gslb_priority_overrides
			SET revision = revision + 1, fingerprint = $2, group_order = $3
			WHERE record_id = $1`, record.ID, record.fingerprint, string(encoded))
		return err
	})
}

func (s *Store) SetPaused(ctx context.Context, record Record, revision int64, target string, paused bool) error {
	if !record.HasTarget(target) {
		return ErrInvalidTarget
	}
	target = TargetKey(record.Origin.RecordType, target)
	return s.withLockedRecord(ctx, record, func(tx pgx.Tx, state State) error {
		if revision != state.Revision {
			return ErrConflict
		}
		index := slices.Index(state.Paused, target)
		switch {
		case paused && index < 0:
			state.Paused = append(state.Paused, target)
		case !paused && index >= 0:
			state.Paused = slices.Delete(state.Paused, index, index+1)
		default:
			return nil
		}
		encoded, err := json.Marshal(state.Paused)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			UPDATE gslb_priority_overrides SET revision = revision + 1, paused_targets = $2
			WHERE record_id = $1`, record.ID, string(encoded))
		return err
	})
}

// RegisterCNAMERecovery retains proof that GSLB attempted to withdraw the
// managed CNAME. A DELETE accepted by Cloudflare can take effect after resume.
func (s *Store) RegisterCNAMERecovery(ctx context.Context, record Record) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO gslb_withdrawn_cnames VALUES ($1) ON CONFLICT DO NOTHING`, record.ID)
	return err
}

func (s *Store) CanRestoreCNAME(ctx context.Context, record Record) (bool, error) {
	var registered bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM gslb_withdrawn_cnames WHERE record_id = $1)`, record.ID).Scan(&registered)
	return registered, err
}

func (s *Store) withLockedRecord(ctx context.Context, record Record, action func(pgx.Tx, State) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	// Use the native transaction so COMMIT and ROLLBACK can each have a
	// deadline independent of how long health checks held the row lock.
	return conn.Raw(func(driverConn any) error {
		client, ok := driverConn.(*stdlib.Conn)
		if !ok {
			return errors.New("expected a pgx database connection")
		}
		native := client.Conn()
		err := runLockedRecord(ctx, native, record, action)
		if native.IsClosed() {
			return errors.Join(err, driver.ErrBadConn)
		}
		return err
	})
}

func runLockedRecord(ctx context.Context, conn *pgx.Conn, record Record, action func(pgx.Tx, State) error) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() {
		// An aborted operation still needs time to release the row lock.
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), transactionIOTimeout)
		defer cancel()
		_ = tx.Rollback(rollbackCtx)
	}()
	if _, err := tx.Exec(ctx, `
		INSERT INTO gslb_priority_overrides (record_id) VALUES ($1)
		ON CONFLICT (record_id) DO NOTHING`, record.ID); err != nil {
		return err
	}
	state, err := scanState(tx.QueryRow(ctx, `
		SELECT revision, fingerprint, group_order, paused_targets
		FROM gslb_priority_overrides WHERE record_id = $1 FOR UPDATE`, record.ID))
	if err != nil {
		return err
	}
	if err := action(tx, state); err != nil {
		return err
	}
	commitCtx, cancel := context.WithTimeout(ctx, transactionIOTimeout)
	defer cancel()
	if err := tx.Commit(commitCtx); err != nil {
		return fmt.Errorf("commit shared priority transaction: %w", err)
	}
	return nil
}
