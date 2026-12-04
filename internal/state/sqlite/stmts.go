package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"sync"
)

// ErrClosed is the error of an operation that starts after Close, or that Close cut off.
var ErrClosed = errors.New("sqlite: the store is closed")

// stmts keeps one prepared statement for each query text. The pool has one connection and a transaction holds it, so a
// query that a transaction meets first runs unprepared and joins the pending set; the store prepares the set after the
// transaction ends.
type stmts struct {
	db      *sql.DB
	mu      sync.Mutex
	m       map[string]*sql.Stmt
	pending map[string]struct{}
	closed  bool

	gate     sync.Mutex
	idle     *sync.Cond
	inflight int
	draining bool
}

func newStmts(db *sql.DB) *stmts {
	c := &stmts{db: db, m: map[string]*sql.Stmt{}, pending: map[string]struct{}{}}
	c.idle = sync.NewCond(&c.gate)
	return c
}

func (c *stmts) enter() error {
	c.gate.Lock()
	defer c.gate.Unlock()
	if c.draining {
		return ErrClosed
	}
	c.inflight++
	return nil
}

func (c *stmts) leave() {
	c.gate.Lock()
	defer c.gate.Unlock()
	c.inflight--
	if c.inflight == 0 {
		c.idle.Broadcast()
	}
}

func (c *stmts) drain() {
	c.gate.Lock()
	defer c.gate.Unlock()
	c.draining = true
	for c.inflight > 0 {
		c.idle.Wait()
	}
}

type gatedRows struct {
	*sql.Rows
	once sync.Once
	c    *stmts
}

func (r *gatedRows) end() { r.once.Do(r.c.leave) }

func (r *gatedRows) Next() bool {
	if r.Rows.Next() {
		return true
	}
	r.end()
	return false
}

func (r *gatedRows) Close() error {
	defer r.end()
	return r.Rows.Close()
}

type gatedRow struct {
	row  *sql.Row
	err  error
	once sync.Once
	c    *stmts
}

func (r *gatedRow) end() {
	if r.err == nil {
		r.once.Do(r.c.leave)
	}
}

func (r *gatedRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	defer r.end()
	return r.row.Scan(dest...)
}

func (r *gatedRow) Err() error {
	if r.err != nil {
		return r.err
	}
	defer r.end()
	return r.row.Err()
}

func (c *stmts) get(ctx context.Context, q string) (*sql.Stmt, error) {
	c.mu.Lock()
	st, ok := c.m[q]
	closed := c.closed
	c.mu.Unlock()
	if ok {
		return st, nil
	}
	if closed {
		return nil, sql.ErrConnDone
	}
	st, err := c.db.PrepareContext(ctx, q)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, ok := c.m[q]; ok || c.closed {
		_ = st.Close()
		if c.closed {
			return nil, sql.ErrConnDone
		}
		return old, nil
	}
	c.m[q] = st
	return st, nil
}

func (c *stmts) cached(q string) *sql.Stmt {
	c.mu.Lock()
	defer c.mu.Unlock()
	st, ok := c.m[q]
	if !ok && !c.closed {
		c.pending[q] = struct{}{}
	}
	return st
}

func (c *stmts) prepare(ctx context.Context) {
	c.mu.Lock()
	qs := make([]string, 0, len(c.pending))
	for q := range c.pending {
		qs = append(qs, q)
	}
	c.pending = map[string]struct{}{}
	c.mu.Unlock()
	for _, q := range qs {
		_, _ = c.get(ctx, q)
	}
}

func (c *stmts) close() {
	c.mu.Lock()
	c.closed = true
	held := c.m
	c.m = map[string]*sql.Stmt{}
	c.mu.Unlock()
	for _, st := range held {
		_ = st.Close()
	}
}

func (c *stmts) QueryContext(ctx context.Context, q string, args ...any) (*gatedRows, error) {
	if err := c.enter(); err != nil {
		return nil, err
	}
	var rows *sql.Rows
	var err error
	if st, perr := c.get(ctx, q); perr != nil {
		rows, err = c.db.QueryContext(ctx, q, args...)
	} else {
		rows, err = st.QueryContext(ctx, args...)
	}
	if err != nil {
		c.leave()
		return nil, err
	}
	return &gatedRows{Rows: rows, c: c}, nil
}

func (c *stmts) QueryRowContext(ctx context.Context, q string, args ...any) *gatedRow {
	if err := c.enter(); err != nil {
		return &gatedRow{err: ErrClosed, c: c}
	}
	if st, err := c.get(ctx, q); err == nil {
		return &gatedRow{row: st.QueryRowContext(ctx, args...), c: c}
	}
	return &gatedRow{row: c.db.QueryRowContext(ctx, q, args...), c: c}
}

func (c *stmts) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	if err := c.enter(); err != nil {
		return nil, err
	}
	defer c.leave()
	if st, err := c.get(ctx, q); err == nil {
		return st.ExecContext(ctx, args...)
	}
	return c.db.ExecContext(ctx, q, args...)
}

type stmtTx struct {
	*sql.Tx
	c *stmts
}

func (t stmtTx) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	st := t.c.cached(q)
	if st == nil {
		return t.Tx.QueryContext(ctx, q, args...)
	}
	return t.Tx.StmtContext(ctx, st).QueryContext(ctx, args...)
}

func (t stmtTx) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	st := t.c.cached(q)
	if st == nil {
		return t.Tx.QueryRowContext(ctx, q, args...)
	}
	return t.Tx.StmtContext(ctx, st).QueryRowContext(ctx, args...)
}

func (t stmtTx) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	st := t.c.cached(q)
	if st == nil {
		return t.Tx.ExecContext(ctx, q, args...)
	}
	return t.Tx.StmtContext(ctx, st).ExecContext(ctx, args...)
}
