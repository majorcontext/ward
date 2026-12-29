package sqlite

import (
	"context"
	"database/sql"
	"runtime"
)

func (s *Store) HoldForTest(ctx context.Context, entered chan<- struct{}, release <-chan struct{}) error {
	return s.tx(ctx, func(stmtTx) error {
		entered <- struct{}{}
		<-release
		return nil
	})
}

func (s *Store) DrainingForTest() bool {
	s.q.gate.Lock()
	defer s.q.gate.Unlock()
	return s.q.draining
}

func (s *Store) TxForTest(ctx context.Context, fn func(exec func(string) error) error) error {
	return s.tx(ctx, func(tx stmtTx) error {
		return fn(func(q string) error {
			_, err := tx.ExecContext(context.WithoutCancel(ctx), q)
			return err
		})
	})
}

func (s *Store) PoolForTest() sql.DBStats { return s.db.Stats() }

// ReadCanceledForTest cancels a read between two of its rows and reads on. A scan into RawBytes holds off the goroutine
// that closes the rows of a canceled read until the next call of Next.
func (s *Store) ReadCanceledForTest(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	rows, err := s.q.QueryContext(ctx, `SELECT 'a' UNION ALL SELECT 'b'`)
	if err != nil {
		return err
	}
	var raw sql.RawBytes
	rows.Next()
	if err := rows.Scan(&raw); err != nil {
		return err
	}
	cancel()
	for range 10 {
		runtime.Gosched()
	}
	for rows.Next() {
	}
	return rows.Err()
}
