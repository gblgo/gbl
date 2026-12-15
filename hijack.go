// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package gbl

import (
	"net"
	"sync"
)

// hijackRegistry tracks connections removed from net/http by a successful Hijack.
type hijackRegistry struct {
	// mu guards the tracked connections and closed state.
	mu sync.Mutex
	// connections contains live user-owned connections.
	connections map[*hijackedConn]struct{}
	// closed rejects new Hijack calls after shutdown starts closing connections.
	closed bool
}

// hijackedConn removes itself from the registry when the user closes it.
type hijackedConn struct {
	// Conn is the underlying user-owned connection.
	net.Conn
	// registry is the owner that must stop tracking this connection.
	registry *hijackRegistry
}

// newHijackRegistry creates an empty connection registry.
func newHijackRegistry() *hijackRegistry {
	return &hijackRegistry{connections: make(map[*hijackedConn]struct{})}
}

// track registers conn unless shutdown has already closed the registry.
func (r *hijackRegistry) track(conn net.Conn) (net.Conn, bool) {
	if conn == nil {
		return nil, false
	}
	tracked := &hijackedConn{Conn: conn, registry: r}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		_ = conn.Close()
		return nil, false
	}
	r.connections[tracked] = struct{}{}
	r.mu.Unlock()
	return tracked, true
}

// remove stops tracking a connection closed by its user.
func (r *hijackRegistry) remove(conn *hijackedConn) {
	r.mu.Lock()
	delete(r.connections, conn)
	r.mu.Unlock()
}

// closeAll rejects new connections and closes every currently tracked connection.
func (r *hijackRegistry) closeAll() {
	r.mu.Lock()
	r.closed = true
	connections := make([]*hijackedConn, 0, len(r.connections))
	for conn := range r.connections {
		connections = append(connections, conn)
	}
	clear(r.connections)
	r.mu.Unlock()

	for _, conn := range connections {
		_ = conn.Conn.Close()
	}
}

// Close removes the connection from its registry before closing it.
func (c *hijackedConn) Close() error {
	c.registry.remove(c)
	return c.Conn.Close()
}
