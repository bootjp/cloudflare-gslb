package priority

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/bootjp/cloudflare-gslb/config"
	_ "github.com/lib/pq"
)

const databaseEnv = "GSLB_POSTGRES_DSN"

type State struct {
	Revision    int64
	Order       []int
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
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, errors.New("invalid PostgreSQL connection configuration")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := initialize(ctx, db); err != nil {
		_ = db.Close()
		return nil, errors.New("could not connect to PostgreSQL or initialize the priority table")
	}
	return &Store{db: db}, nil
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
			group_order jsonb NOT NULL DEFAULT 'null'
		)`); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) Close() error {
	return s.db.Close()
}

func scanState(row *sql.Row) (State, error) {
	var state State
	var order []byte
	if err := row.Scan(&state.Revision, &state.fingerprint, &order); err != nil {
		return State{}, err
	}
	if err := json.Unmarshal(order, &state.Order); err != nil {
		return State{}, err
	}
	return state, nil
}

func (s *Store) Read(ctx context.Context, record Record) (State, error) {
	state, err := scanState(s.db.QueryRowContext(ctx, `
		SELECT revision, fingerprint, group_order
		FROM gslb_priority_overrides WHERE record_id = $1`, record.ID))
	if errors.Is(err, sql.ErrNoRows) {
		return State{}, nil
	}
	return state, err
}

// WithOrder holds the per-record lock through the DNS check, including writes.
func (s *Store) WithOrder(ctx context.Context, record Record, check func(State) error) error {
	return s.withLockedRecord(ctx, record, func(_ *sql.Tx, state State) error {
		return check(state)
	})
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
	return s.withLockedRecord(ctx, record, func(tx *sql.Tx, state State) error {
		if revision != state.Revision {
			return ErrConflict
		}
		if order != nil {
			if err := record.CheckState(state); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `
			UPDATE gslb_priority_overrides
			SET revision = revision + 1, fingerprint = $2, group_order = $3
			WHERE record_id = $1`, record.ID, record.fingerprint, string(encoded))
		return err
	})
}

func (s *Store) withLockedRecord(ctx context.Context, record Record, action func(*sql.Tx, State) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO gslb_priority_overrides (record_id) VALUES ($1)
		ON CONFLICT (record_id) DO NOTHING`, record.ID); err != nil {
		return err
	}
	state, err := scanState(tx.QueryRowContext(ctx, `
		SELECT revision, fingerprint, group_order
		FROM gslb_priority_overrides WHERE record_id = $1 FOR UPDATE`, record.ID))
	if err != nil {
		return err
	}
	if err := action(tx, state); err != nil {
		return err
	}
	return tx.Commit()
}
