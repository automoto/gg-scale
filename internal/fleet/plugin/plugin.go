// Package plugin glues the fleet.Backend contract to hashicorp/go-plugin's
// subprocess+gRPC model. grpc.go is the only translation point between
// package fleet types and protobuf messages.
package plugin

import (
	"context"

	goplugin "github.com/hashicorp/go-plugin"
	"google.golang.org/grpc"

	"github.com/automoto/gg-scale/internal/fleet"
	fleetpb "github.com/automoto/gg-scale/internal/fleet/plugin/proto"
)

// The plugin protocol versions. Version 2 adds the project connection of each
// call and the connection RPCs. A host never sends a connection to a plugin
// that negotiated version 1.
const (
	ProtocolV1 = 1
	ProtocolV2 = 2
)

// Handshake is the magic-cookie/protocol pair both host and plugin must agree
// on before any RPC is dispatched. ProtocolVersion is the version that
// go-plugin uses when the other side offers no list of versions: it stays 1.
// The versions that a side offers are the keys of VersionedPlugins.
var Handshake = goplugin.HandshakeConfig{
	ProtocolVersion:  ProtocolV1,
	MagicCookieKey:   "GGSCALE_FLEET_PLUGIN",
	MagicCookieValue: "ggscale-v1",
}

// PluginName is the dispense key shared by host and plugin. A single binary
// serves exactly one backend, so the map only ever has one entry.
const PluginName = "fleet_backend"

// supportedVersion reports whether this host speaks the plugin protocol
// version v.
func supportedVersion(v int) bool {
	return v == ProtocolV1 || v == ProtocolV2
}

// PluginSet returns the plugin set of one protocol version. The plugin side
// passes its real fleet.Backend in impl; the host passes nil and receives a
// gRPC client wrapper at Dispense time.
func PluginSet(impl fleet.Backend, version int) goplugin.PluginSet {
	return goplugin.PluginSet{PluginName: &FleetPlugin{Impl: impl, Version: version}}
}

// VersionedPlugins returns the plugin set of each version in versions, or of
// each version that this host speaks when versions is empty.
func VersionedPlugins(impl fleet.Backend, versions ...int) map[int]goplugin.PluginSet {
	if len(versions) == 0 {
		versions = []int{ProtocolV1, ProtocolV2}
	}
	out := make(map[int]goplugin.PluginSet, len(versions))
	for _, v := range versions {
		out[v] = PluginSet(impl, v)
	}
	return out
}

// ServeConfig is the go-plugin serve config of a plugin binary that serves
// impl at the given versions (each version of this host when empty). It sets
// only VersionedPlugins: go-plugin lets a non-nil Plugins replace the set of
// version 1.
func ServeConfig(impl fleet.Backend, versions ...int) *goplugin.ServeConfig {
	return &goplugin.ServeConfig{
		HandshakeConfig:  Handshake,
		VersionedPlugins: VersionedPlugins(impl, versions...),
		GRPCServer:       goplugin.DefaultGRPCServer,
	}
}

// FleetPlugin embeds goplugin.Plugin so the unused net/rpc stubs are
// satisfied; the transport is gRPC only.
type FleetPlugin struct {
	goplugin.Plugin
	Impl fleet.Backend // populated only on the plugin (serving) side
	// Version is the protocol version of this plugin set. go-plugin
	// dispenses the set of the negotiated version, so each launch knows its
	// own version.
	Version int
}

// GRPCServer registers the plugin's fleet.Backend on s. Called by go-plugin.
func (p *FleetPlugin) GRPCServer(_ *goplugin.GRPCBroker, s *grpc.Server) error {
	fleetpb.RegisterFleetBackendServer(s, newGRPCServer(p.Impl, p.Version))
	return nil
}

// GRPCClient returns the host-side fleet.Backend wrapper around the plugin's
// gRPC client. Called by go-plugin after the subprocess is up.
func (p *FleetPlugin) GRPCClient(ctx context.Context, _ *goplugin.GRPCBroker, c *grpc.ClientConn) (interface{}, error) {
	return newGRPCClient(ctx, fleetpb.NewFleetBackendClient(c), p.Version), nil
}
