package fleet

import (
	"context"
	"errors"
	"fmt"
)

// ConnectionNotUsedLabel marks the row of a start that the plugin did not run
// on the connection of the request. Its server can run on another cluster,
// which no stop of this server reaches.
const ConnectionNotUsedLabel = "ggscale.dev/connection-not-used"

// ErrRowNotStoppable means no backend of this server can stop the server of
// the row. A platform admin confirms that the server is gone and releases
// the row.
var ErrRowNotStoppable = errors.New("fleet: this server cannot stop the game server of the allocation; a platform admin must confirm that it is gone")

// notUsed reports whether a is the row of a start that did not use its
// connection.
func notUsed(a *Allocation) bool { return a.Metadata[ConnectionNotUsedLabel] != "" }

// rowTarget reads the row and returns it with where a call for it goes. A
// row that did not use its connection is ErrRowNotStoppable: no call goes
// out with its reference.
func (m *Manager) rowTarget(ctx context.Context, id AllocationID) (*Allocation, target, error) {
	a, err := m.store.Get(ctx, id)
	if err != nil {
		return nil, target{}, err
	}
	if notUsed(a) {
		return a, target{}, fmt.Errorf("%w: allocation %d", ErrRowNotStoppable, id)
	}
	t, err := m.stopTarget(ctx, a)
	return a, t, err
}

// ServerStatus asks the backend of the row, on the connection of the row, for
// the state of its server. ErrNotFound means the server is gone.
func (m *Manager) ServerStatus(ctx context.Context, id AllocationID) (Status, error) {
	a, t, err := m.rowTarget(ctx, id)
	if err != nil {
		return StatusFailed, err
	}
	status := StatusFailed
	err = m.limited(ctx, t, func(ctx context.Context) error {
		var callErr error
		status, callErr = t.backend.Status(ctx, t.conn, id, a.BackendRef)
		return callErr
	})
	if err != nil {
		return StatusFailed, t.safe(err)
	}
	return status, nil
}

// StopRowServer stops a server of the row with ref, on the connection of the
// row, and changes no row. A server that is already gone is the same as one
// that was stopped.
func (m *Manager) StopRowServer(ctx context.Context, id AllocationID, ref string) error {
	_, t, err := m.rowTarget(ctx, id)
	if err != nil {
		return err
	}
	return m.stopServer(ctx, t, id, ref)
}

// ConnectionServers lists the servers of a live connection of the project,
// with a call slot of the connection. ErrUnsupported means the plugin has no
// server list.
func (m *Manager) ConnectionServers(ctx context.Context, projectID, connectionID int64) ([]RunningServer, error) {
	if m.opts.Connections == nil {
		return nil, ErrPluginNotAllowed
	}
	c, err := m.opts.Connections.Get(ctx, projectID, connectionID)
	if err != nil {
		return nil, err
	}
	name := "plugin:" + c.Plugin
	be, ok := m.opts.ProjectBackends[name]
	if !ok {
		return nil, fmt.Errorf("%w: %q is not a project plugin of this server", ErrPluginNotAllowed, name)
	}
	lister, ok := be.(ServerLister)
	if !ok {
		return nil, ErrUnsupported
	}
	if err := m.opts.Connections.Open(c); err != nil {
		return nil, err
	}
	t := target{backend: be, conn: c, name: name}
	var servers []RunningServer
	err = m.limited(ctx, t, func(ctx context.Context) error {
		var callErr error
		servers, callErr = lister.ListServers(ctx, c)
		return callErr
	})
	if err != nil {
		return nil, t.safe(err)
	}
	return servers, nil
}
