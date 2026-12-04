package sqlite

import "context"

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
