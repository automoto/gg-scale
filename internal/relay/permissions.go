package relay

import (
	"net"
	"net/netip"
	"sync"

	pionturn "github.com/pion/turn/v5"
)

// channelsPerPermission sets the channel limit of an allocation from its
// permission limit. A peer address can have a channel for each of its ports,
// and pion searches the channels one by one for each packet.
const channelsPerPermission = 4

// permittedConn is the relayed socket of one allocation. It drops the packets
// of hosts that the player gave no permission. Pion drops them too, but only
// after the bandwidth limit counted them, so a stranger could use up the
// bandwidth of a player.
type permittedConn struct {
	net.PacketConn
	unregister func()
	client     *clientKey // guarded by the lock of the registry

	mu       sync.RWMutex
	perms    map[netip.Addr]struct{}
	channels map[netip.Addr]int
	bound    int // all channels
}

func (c *permittedConn) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		n, addr, err := c.PacketConn.ReadFrom(p)
		if err != nil {
			return n, addr, err
		}
		if peer, ok := addrPort(addr); ok && c.permits(peer.Addr()) {
			return n, addr, nil
		}
	}
}

func (c *permittedConn) permits(peer netip.Addr) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	_, ok := c.perms[peer]
	return ok || c.channels[peer] > 0
}

// mayAdd reports whether the allocation can get a permission or a channel for
// peer. limit 0 means no limit. Pion does not tell a new channel from the
// refresh of an old one, so an allocation at the channel limit gets neither.
func (c *permittedConn) mayAdd(peer netip.Addr, limit int) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if limit <= 0 {
		return true
	}
	if c.bound >= limit*channelsPerPermission {
		return false
	}
	_, ok := c.perms[peer]
	return ok || len(c.perms) < limit
}

// addChannel and removeChannel run with c.mu held.
func (c *permittedConn) addChannel(peer netip.Addr) {
	c.channels[peer]++
	c.bound++
}

func (c *permittedConn) removeChannel(peer netip.Addr) {
	c.bound--
	c.channels[peer]--
	if c.channels[peer] == 0 {
		delete(c.channels, peer)
	}
}

// Close leaves the registry first: after the close another allocation can get
// the same port.
func (c *permittedConn) Close() error {
	c.unregister()
	return c.PacketConn.Close()
}

// clientKey names the client side of an allocation: the listener that it uses
// and its own address.
type clientKey struct {
	tcp    bool
	port   uint16 // of the listener
	client netip.AddrPort
}

func newClientKey(client, listener net.Addr) (clientKey, bool) {
	c, clientOK := addrPort(client)
	l, listenerOK := addrPort(listener)
	_, tcp := listener.(*net.TCPAddr)
	return clientKey{tcp: tcp, port: l.Port(), client: c}, clientOK && listenerOK
}

// permissionRegistry finds the relayed socket of a live allocation for the
// events and the permission requests of pion.
type permissionRegistry struct {
	mu       sync.Mutex
	byPort   map[uint16]*permittedConn // key: port of the relayed socket
	byClient map[clientKey]*permittedConn
}

func newPermissionRegistry() *permissionRegistry {
	return &permissionRegistry{byPort: make(map[uint16]*permittedConn), byClient: make(map[clientKey]*permittedConn)}
}

// wrap registers the relayed socket of a new allocation.
func (r *permissionRegistry) wrap(conn net.PacketConn) net.PacketConn {
	local, ok := addrPort(conn.LocalAddr())
	if !ok {
		return conn
	}
	c := &permittedConn{PacketConn: conn, perms: make(map[netip.Addr]struct{}), channels: make(map[netip.Addr]int)}
	c.unregister = sync.OnceFunc(func() { r.remove(local.Port(), c) })
	r.mu.Lock()
	defer r.mu.Unlock()
	r.byPort[local.Port()] = c
	return c
}

func (r *permissionRegistry) remove(port uint16, c *permittedConn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.byPort, port)
	// Nil until pion reports the new allocation.
	if c.client != nil && r.byClient[*c.client] == c {
		delete(r.byClient, *c.client)
	}
}

// allocated links the client to its relayed socket.
func (r *permissionRegistry) allocated(client, listener, relayed net.Addr) {
	key, ok := newClientKey(client, listener)
	c := r.relayed(relayed)
	if !ok || c == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	c.client = &key
	r.byClient[key] = c
}

func (r *permissionRegistry) relayed(relayed net.Addr) *permittedConn {
	addr, ok := addrPort(relayed)
	if !ok {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.byPort[addr.Port()]
}

// mayPermit applies the permission limit to a request of client.
func (r *permissionRegistry) mayPermit(client, listener net.Addr, peer net.IP, limit int) bool {
	key, ok := newClientKey(client, listener)
	addr, peerOK := netip.AddrFromSlice(peer)
	if !ok || !peerOK {
		return false
	}
	r.mu.Lock()
	c := r.byClient[key]
	r.mu.Unlock()
	return c != nil && c.mayAdd(addr.Unmap(), limit)
}

// change runs fn on the relayed socket with the address of the peer.
func (r *permissionRegistry) change(relayed net.Addr, peer net.IP, fn func(c *permittedConn, peer netip.Addr)) {
	addr, ok := netip.AddrFromSlice(peer)
	c := r.relayed(relayed)
	if !ok || c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	fn(c, addr.Unmap())
}

// addEvents fills in the pion callbacks that keep the registry up to date.
func (r *permissionRegistry) addEvents(h *pionturn.EventHandler) {
	h.OnAllocationCreated = func(client, listener net.Addr, _, _, _ string, relayed net.Addr, _ int) {
		r.allocated(client, listener, relayed)
	}
	h.OnPermissionCreated = func(_, _ net.Addr, _, _, _ string, relayed net.Addr, peer net.IP) {
		r.change(relayed, peer, func(c *permittedConn, peer netip.Addr) { c.perms[peer] = struct{}{} })
	}
	h.OnPermissionDeleted = func(_, _ net.Addr, _, _, _ string, relayed net.Addr, peer net.IP) {
		r.change(relayed, peer, func(c *permittedConn, peer netip.Addr) { delete(c.perms, peer) })
	}
	h.OnChannelCreated = func(_, _ net.Addr, _, _, _ string, relayed, peer net.Addr, _ uint16) {
		if p, ok := addrPort(peer); ok {
			r.change(relayed, p.Addr().AsSlice(), (*permittedConn).addChannel)
		}
	}
	h.OnChannelDeleted = func(_, _ net.Addr, _, _, _ string, relayed, peer net.Addr, _ uint16) {
		if p, ok := addrPort(peer); ok {
			r.change(relayed, p.Addr().AsSlice(), (*permittedConn).removeChannel)
		}
	}
}
