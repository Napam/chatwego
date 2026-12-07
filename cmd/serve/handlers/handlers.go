package handlers

import (
	"database/sql"
	"log/slog"
	"sync"

	"github.com/Napam/chatwego/db/generated/sqlc"
	"github.com/Napam/chatwego/lib/agent"
)

type Handlers struct {
	logger       *slog.Logger
	db           *sql.DB
	queries      *sqlc.Queries
	agent        *agent.Agent
	sessionLocks *keyedLocks
}

func New(logger *slog.Logger, db *sql.DB, queries *sqlc.Queries, chatAgent *agent.Agent) *Handlers {
	return &Handlers{
		logger:       logger,
		db:           db,
		queries:      queries,
		agent:        chatAgent,
		sessionLocks: newKeyedLocks(),
	}
}

// keyedLocks serializes work per key. An entry is dropped when its last
// holder or waiter releases it, so the map only covers active keys.
type keyedLocks struct {
	mu    sync.Mutex
	locks map[string]*keyedLock
}

// keyedLock is one key's mutex plus how many callers hold or wait for it.
// refs is guarded by keyedLocks.mu.
type keyedLock struct {
	mu   sync.Mutex
	refs int
}

func newKeyedLocks() *keyedLocks {
	return &keyedLocks{locks: make(map[string]*keyedLock)}
}

// lock blocks until key is free and returns the matching unlock.
func (l *keyedLocks) lock(key string) (unlock func()) {
	l.mu.Lock()
	entry, ok := l.locks[key]
	if !ok {
		entry = &keyedLock{}
		l.locks[key] = entry
	}
	entry.refs++
	l.mu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		l.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(l.locks, key)
		}
		l.mu.Unlock()
	}
}
