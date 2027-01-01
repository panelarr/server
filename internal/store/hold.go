// SPDX-License-Identifier: GPL-3.0-or-later

package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/panelarr/server/internal/store/db"
)

// holdTimeout bounds taking and giving back a lock.
const holdTimeout = 10 * time.Second

// holder is the one connection, apart from the pool, on which the locks that
// last longer than a transaction are held: a pool connection held while its
// owner needs others could leave none for anyone.
type holder struct {
	mu     sync.Mutex
	conn   *pgx.Conn
	closed bool
}

// Hold takes a session lock (lock) and keeps it until release is called, which
// gives it back (unlock). The database drops it by itself when this process
// stops, or when the connection is lost: a lock says that somebody is at work,
// and must not be what keeps data right. lock must not wait for long, as every
// caller shares the connection.
func (s *Store) Hold(ctx context.Context, lock, unlock func(context.Context, *db.Queries) error) (release func(), err error) {
	// Not the caller's: a statement that is cut off closes the connection,
	// and with it what others hold.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), holdTimeout)
	defer cancel()
	h := &s.held
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, errors.New("store: closed")
	}
	for fresh := false; ; {
		if h.conn == nil || h.conn.IsClosed() {
			if h.conn, err = pgx.ConnectConfig(ctx, s.Pool.Config().ConnConfig); err != nil {
				return nil, fmt.Errorf("store: connect: %w", err)
			}
			fresh = true
		}
		if err = lock(ctx, db.New(h.conn)); err == nil {
			break
		}
		// The connection may have been lost while nothing used it.
		_ = h.conn.Close(ctx)
		if fresh {
			return nil, err
		}
	}
	conn := h.conn
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.conn != conn || conn.IsClosed() {
			return // gone with its connection
		}
		ctx, cancel := context.WithTimeout(context.Background(), holdTimeout)
		defer cancel()
		if err := unlock(ctx, db.New(conn)); err != nil {
			_ = conn.Close(ctx) // which gives it back all the same
		}
	}, nil
}

func (h *holder) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	if h.conn != nil {
		ctx, cancel := context.WithTimeout(context.Background(), holdTimeout)
		defer cancel()
		_ = h.conn.Close(ctx)
	}
}
