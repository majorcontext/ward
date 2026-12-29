package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"sync"
)

// ErrClosed is the error of an operation that starts after Close begins.
var ErrClosed = errors.New("sqlite: the store is closed")

// stmts keeps one prepared statement for each query text. The pool has one connection and a transaction holds it, so a
// query that a transaction meets first runs unprepared and joins the pending set; the store prepares the set after the
// transaction ends.
type stmts struct {
	db      *sql.DB
	mu      sync.Mutex
	m       map[string]*sql.Stmt
	pending map[string]struct{}

	// slot admits one operation at a time to the pool. A wait in the pool itself makes database/sql open a connection
	// in a goroutine that DB.Close does not wait for, so a file of the database can appear after Close.
	slot chan struct{}

	gate     sync.Mutex
	idle     *sync.Cond
	inflight int
	draining bool
}

func newStmts(db *sql.DB) *stmts {
	c := &stmts{db: db, m: map[string]*sql.Stmt{}, pending: map[string]struct{}{}, slot: make(chan struct{}, 1)}
	c.idle = sync.NewCond(&c.gate)
	return c
}

func (c *stmts) enter(ctx context.Context) error {
	if err := c.count(); err != nil {
		return err
	}
	select {
	case c.slot <- struct{}{}:
	case <-ctx.Done():
		c.uncount()
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		c.leave()
		return err
	}
	return nil
}

func (c *stmts) leave() {
	<-c.slot
	c.uncount()
}

func (c *stmts) count() error {
	c.gate.Lock()
	defer c.gate.Unlock()
	if c.draining {
		return ErrClosed
	}
	c.inflight++
	return nil
}

func (c *stmts) uncount() {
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
	// After a cancel, Next can return before another goroutine has closed the rows. Close waits for that.
	_ = r.Close()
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

func (c *stmts) get(ctx context.Context, q string) (*sql.Stmt, error) {
	c.mu.Lock()
	st, ok := c.m[q]
	c.mu.Unlock()
	if ok {
		return st, nil
	}
	st, err := c.db.PrepareContext(ctx, q)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, ok := c.m[q]; ok {
		_ = st.Close()
		return old, nil
	}
	c.m[q] = st
	return st, nil
}

func (c *stmts) cached(q string) *sql.Stmt {
	c.mu.Lock()
	defer c.mu.Unlock()
	st, ok := c.m[q]
	if !ok {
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
	held := c.m
	c.m = map[string]*sql.Stmt{}
	c.mu.Unlock()
	for _, st := range held {
		_ = st.Close()
	}
}

func (c *stmts) QueryContext(ctx context.Context, q string, args ...any) (*gatedRows, error) {
	if err := c.enter(ctx); err != nil {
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
	if err := c.enter(ctx); err != nil {
		return &gatedRow{err: err, c: c}
	}
	if st, err := c.get(ctx, q); err == nil {
		return &gatedRow{row: st.QueryRowContext(ctx, args...), c: c}
	}
	return &gatedRow{row: c.db.QueryRowContext(ctx, q, args...), c: c}
}

func (c *stmts) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	if err := c.enter(ctx); err != nil {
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
