package agones

import (
	"context"
	"net"
	"time"

	"github.com/automoto/gg-scale/internal/fleet"
)

// SetCallTimeForTest sets the total time limit of a connection call that is
// not a watch.
func (b *Backend) SetCallTimeForTest(d time.Duration) { b.callTime = d }

// DialOnlyTo makes each connection client of b check the address that it
// dials as it always does, and then connect to addr, a loopback listener of
// the test, in place of that address. So a test never sends a packet to a
// real address, also when the check is broken.
func (b *Backend) DialOnlyTo(addr string) {
	b.conns.build = func(conn *fleet.Connection) (*connClient, error) {
		return buildConnClient(conn, func(d *net.Dialer) dialFunc {
			return func(ctx context.Context, network, address string) (net.Conn, error) {
				if d.Control != nil {
					if err := d.Control(network, address, nil); err != nil {
						return nil, &net.OpError{Op: "dial", Net: network, Err: err}
					}
				}
				var loopback net.Dialer
				return loopback.DialContext(ctx, network, addr)
			}
		})
	}
}
