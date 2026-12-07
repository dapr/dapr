/*
Copyright 2026 The Dapr Authors
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at
    http://www.apache.org/licenses/LICENSE-2.0
Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package spiffenet

import (
	"context"
	"crypto/tls"
	"net"
	"sync"
	"time"

	"github.com/hashicorp/raft"
	"github.com/spiffe/go-spiffe/v2/spiffeid"

	"github.com/dapr/dapr/pkg/security"
	"github.com/dapr/kit/logger"
)

var log = logger.NewLogger("dapr.placement.leadership.spiffenet")

// handshakeTimeout is how long an inbound peer has to complete the mTLS
// handshake before its connection is closed.
const handshakeTimeout = 10 * time.Second

type Options struct {
	PlaceID  spiffeid.ID
	Security security.Handler
	Listener net.Listener
}

type spiffeStreamLayer struct {
	placeID spiffeid.ID
	ctx     context.Context
	sec     security.Handler
	net.Listener

	acceptOnce sync.Once
	closeOnce  sync.Once
	connCh     chan net.Conn
	errCh      chan error
	closeCh    chan struct{}
}

func New(ctx context.Context, opts Options) raft.StreamLayer {
	return &spiffeStreamLayer{
		placeID:  opts.PlaceID,
		ctx:      ctx,
		sec:      opts.Security,
		Listener: opts.Listener,
		connCh:   make(chan net.Conn),
		errCh:    make(chan error),
		closeCh:  make(chan struct{}),
	}
}

// Accept implements the StreamLayer interface. Only connections which have
// completed the mTLS handshake, and so carry the placement identity, are
// handed to raft. A TLS listener returns a connection as soon as TCP is
// established and defers the handshake to the first read, whereas raft
// allocates a 256KiB read buffer for every accepted connection and then reads
// from it with no deadline, so a peer which connects and sends nothing would
// hold that memory for as long as it keeps the socket open.
func (s *spiffeStreamLayer) Accept() (net.Conn, error) {
	s.acceptOnce.Do(func() { go s.acceptLoop() })

	select {
	case conn := <-s.connCh:
		return conn, nil
	case err := <-s.errCh:
		return nil, err
	case <-s.closeCh:
		return nil, net.ErrClosed
	}
}

// Close implements the StreamLayer interface.
func (s *spiffeStreamLayer) Close() error {
	s.closeOnce.Do(func() { close(s.closeCh) })
	return s.Listener.Close()
}

// Dial implements the StreamLayer interface.
func (s *spiffeStreamLayer) Dial(address raft.ServerAddress, timeout time.Duration) (net.Conn, error) {
	return s.sec.NetDialerID(s.ctx, s.placeID, timeout)("tcp", string(address))
}

// acceptLoop accepts connections from the underlying listener and runs the
// handshake of each in its own goroutine, so that a silent peer does not hold
// up the peers behind it.
func (s *spiffeStreamLayer) acceptLoop() {
	for {
		conn, err := s.Listener.Accept()
		if err != nil {
			select {
			case s.errCh <- err:
				continue
			case <-s.closeCh:
				return
			}
		}

		go s.handshake(conn)
	}
}

// handshake completes the TLS handshake under a deadline and passes the
// connection on to Accept, or closes it if the handshake fails or the stream
// layer is closed in the meantime.
func (s *spiffeStreamLayer) handshake(conn net.Conn) {
	if tconn, ok := conn.(*tls.Conn); ok {
		ctx, cancel := context.WithTimeout(s.ctx, handshakeTimeout)
		err := tconn.HandshakeContext(ctx)
		cancel()
		if err != nil {
			log.Debugf("Rejecting raft connection from %s: %s", conn.RemoteAddr(), err)
			conn.Close()
			return
		}
	}

	select {
	case s.connCh <- conn:
	case <-s.closeCh:
		conn.Close()
	}
}
