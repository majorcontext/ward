package server

import "sync"

// The numbers are far above the use that they assume, so that only a fault or an abuse reaches them: one key has at most
// 200 open lands in a repository and 1000 in all with the default limit, and a caller holds one waiting read for each of
// them. One owner cannot take every place of the server.
const (
	maxWaitsInRepo  = 250
	maxWaitsOfOwner = 1000
	maxWaits        = 2000
)

// limits bounds the waiting reads that one owner holds, in one repository and in all. It is in memory: each process of
// ward has its own count.
type limits struct {
	mu    sync.Mutex
	waits map[waiter]int
	total int
}

// waiter names the count of an owner in one repository, or in all of them when all is set.
type waiter struct {
	owner, repo string
	all         bool
}

// wait takes a place for a waiting read of owner in repo. It reports false when owner holds too many there or in all, or
// when all owners together do.
func (l *limits) wait(owner, repo string) (release func(), ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	keys := [2]waiter{{owner: owner, all: true}, {owner: owner, repo: repo}}
	if l.waits[keys[0]] >= maxWaitsOfOwner || l.waits[keys[1]] >= maxWaitsInRepo || l.total >= maxWaits {
		return nil, false
	}
	if l.waits == nil {
		l.waits = map[waiter]int{}
	}
	l.total++
	for _, k := range keys {
		l.waits[k]++
	}
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.total--
		for _, k := range keys {
			if l.waits[k]--; l.waits[k] == 0 {
				delete(l.waits, k)
			}
		}
	}, true
}
