package agones_test

import (
	"context"
	"strings"
	"testing"
	"time"

	agonesv1 "agones.dev/agones/pkg/apis/agones/v1"
	allocationv1 "agones.dev/agones/pkg/apis/allocation/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	"github.com/automoto/gg-scale/internal/fleet"
)

// A tenant's cluster chooses each value of its answers. The host stores the
// server reference and gives the address to players, so a value that is not
// a server name, a host or a port is refused, and nothing of it goes into
// the error.
func TestAllocate_with_a_connection_should_refuse_an_answer_that_is_not_valid(t *testing.T) {
	cases := map[string]struct {
		change func(s *allocationv1.GameServerAllocationStatus)
		bad    string // a part of the bad value that must not be in the error
	}{
		"should_refuse_a_name_with_a_path": {
			change: func(s *allocationv1.GameServerAllocationStatus) { s.GameServerName = "../other-ns/gs-1" },
			bad:    "other-ns",
		},
		"should_refuse_a_name_that_is_too_long": {
			change: func(s *allocationv1.GameServerAllocationStatus) { s.GameServerName = strings.Repeat("g", 254) },
			bad:    strings.Repeat("g", 254),
		},
		"should_refuse_a_name_with_a_path_and_a_long_text": {
			change: func(s *allocationv1.GameServerAllocationStatus) {
				s.GameServerName = "../other-ns/" + strings.Repeat("x", 1048576)
			},
			bad: "other-ns",
		},
		"should_refuse_an_address_with_a_line_break": {
			change: func(s *allocationv1.GameServerAllocationStatus) { s.Address = "169.254.169.254\r\nX-Injected: 1" },
			bad:    "X-Injected",
		},
		"should_refuse_an_address_with_a_zone": {
			change: func(s *allocationv1.GameServerAllocationStatus) { s.Address = "fe80::1%eth0" },
			bad:    "eth0",
		},
		"should_refuse_a_host_name_that_is_too_long": {
			change: func(s *allocationv1.GameServerAllocationStatus) { s.Address = strings.Repeat("h.", 127) + "example" },
			bad:    "h.h.h.",
		},
		"should_refuse_a_host_label_that_is_too_long": {
			change: func(s *allocationv1.GameServerAllocationStatus) { s.Address = strings.Repeat("l", 64) + ".example.com" },
			bad:    strings.Repeat("l", 64),
		},
		"should_refuse_a_host_label_with_an_underscore": {
			change: func(s *allocationv1.GameServerAllocationStatus) { s.Address = "bad_label.example.com" },
			bad:    "bad_label",
		},
		"should_refuse_a_negative_port": {
			change: func(s *allocationv1.GameServerAllocationStatus) { s.Ports[0].Port = -5 },
			bad:    "-5",
		},
		"should_refuse_a_port_over_65535": {
			change: func(s *allocationv1.GameServerAllocationStatus) { s.Ports[0].Port = 70000 },
			bad:    "70000",
		},
		"should_refuse_a_bad_second_port": {
			change: func(s *allocationv1.GameServerAllocationStatus) {
				s.Ports = append(s.Ports, agonesv1.GameServerStatusPort{Name: "other", Port: -5})
			},
			bad: "-5",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t)
			c.set(func(c *cluster) { c.answer = tc.change })
			be, _ := connBackend(t)

			_, err := be.Allocate(t.Context(), connTo(c, 9, 1, tenantToken, "tenant-ns"), connReq())

			assert.Equal(t, []any{fleet.ErrConnectionPlugin, false}, []any{classOf(err), strings.Contains(errString(err), tc.bad)})
		})
	}
}

func TestAllocate_with_a_connection_should_refuse_a_protocol_that_it_does_not_know(t *testing.T) {
	c := newCluster(t)
	c.set(func(c *cluster) { c.protocol = "ICMP-MARKER" })
	be, _ := connBackend(t)

	_, err := be.Allocate(t.Context(), connTo(c, 9, 1, tenantToken, "tenant-ns"), connReq())

	assert.Equal(t, []any{fleet.ErrConnectionPlugin, false}, []any{classOf(err), strings.Contains(errString(err), "ICMP-MARKER")})
}

func TestAllocate_with_a_connection_should_accept_a_host_name_and_each_known_protocol(t *testing.T) {
	for _, protocol := range []corev1.Protocol{corev1.ProtocolUDP, corev1.ProtocolTCP, agonesv1.ProtocolTCPUDP} {
		t.Run(string(protocol), func(t *testing.T) {
			c := newCluster(t)
			c.set(func(c *cluster) {
				c.protocol = protocol
				c.answer = func(s *allocationv1.GameServerAllocationStatus) { s.Address = "GS-1.Example.com" }
			})
			be, _ := connBackend(t)

			alloc, err := be.Allocate(t.Context(), connTo(c, 9, 1, tenantToken, "tenant-ns"), connReq())

			require.NoError(t, err)
			assert.Equal(t, []string{"GS-1.Example.com:7777", strings.ToLower(string(protocol))}, []string{alloc.Address, alloc.Protocol})
		})
	}
}

// An IPv6 address is written in brackets, so the port stays apart.
func TestAllocate_with_a_connection_should_write_an_ipv6_address_in_brackets(t *testing.T) {
	c := newCluster(t)
	c.set(func(c *cluster) {
		c.answer = func(s *allocationv1.GameServerAllocationStatus) { s.Address = "2001:db8::5" }
	})
	be, _ := connBackend(t)

	alloc, err := be.Allocate(t.Context(), connTo(c, 9, 1, tenantToken, "tenant-ns"), connReq())

	require.NoError(t, err)
	assert.Equal(t, "[2001:db8::5]:7777", alloc.Address)
}

func TestListServers_with_a_connection_should_refuse_an_answer_that_is_not_valid(t *testing.T) {
	cases := map[string]struct {
		name, label, bad string
	}{
		"should_refuse_a_name_with_a_path":       {name: "../other-ns/gs-1", label: "mm_1", bad: "other-ns"},
		"should_refuse_a_label_that_is_too_long": {name: "gs-2", label: strings.Repeat("m", 64), bad: strings.Repeat("m", 64)},
		"should_refuse_a_label_with_a_space":     {name: "gs-2", label: "mm 1 MARKER", bad: "MARKER"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t)
			c.set(func(c *cluster) {
				c.items = []agonesv1.GameServer{gameServer(tc.name, "tenant-ns", agonesv1.GameServerStateReady, map[string]string{fleet.ResolutionLabel: tc.label})}
			})
			be, _ := connBackend(t)

			_, err := be.ListServers(t.Context(), connTo(c, 9, 1, tenantToken, "tenant-ns"))

			assert.Equal(t, []any{fleet.ErrConnectionPlugin, false}, []any{classOf(err), strings.Contains(errString(err), tc.bad)})
		})
	}
}

// A server name of the list goes into a delete request: a name that is not
// valid is refused before the delete. (The Kubernetes client itself refuses
// a name with "/" or "..", so the test uses a name that it sends.)
func TestCleanupResolution_with_a_connection_should_refuse_a_listed_name_that_is_not_valid(t *testing.T) {
	c := newCluster(t)
	c.set(func(c *cluster) {
		c.items = []agonesv1.GameServer{gameServer("Bad_Name", "tenant-ns", agonesv1.GameServerStateReady, map[string]string{fleet.ResolutionLabel: "mm_1"})}
	})
	be, _ := connBackend(t)

	err := be.CleanupResolution(t.Context(), connTo(c, 9, 1, tenantToken, "tenant-ns"), 2, "mm_1", nil)

	deletes := 0
	for _, r := range c.snapshot() {
		if r.method == "DELETE" {
			deletes++
		}
	}
	assert.Equal(t, []any{fleet.ErrConnectionPlugin, 0}, []any{classOf(err), deletes})
}

// oneMebibytePlus is a little more than the limit of an answer with one
// object.
const oneMebibytePlus = 1048576 + 1024

// An answer with one object is short: a long one is refused, so a cluster
// cannot make the shared plugin process hold a large answer.
func TestConnection_should_refuse_an_answer_of_one_object_over_one_mebibyte(t *testing.T) {
	calls := map[string]struct {
		padPath string
		call    func(ctx context.Context, be fleetCalls, conn *fleet.Connection) error
	}{
		"allocate": {"gameserverallocations", func(ctx context.Context, be fleetCalls, conn *fleet.Connection) error {
			_, err := be.Allocate(ctx, conn, connReq())
			return err
		}},
		"status": {"gameservers/gs-1", func(ctx context.Context, be fleetCalls, conn *fleet.Connection) error {
			_, err := be.Status(ctx, conn, 1, "tenant-ns/gs-1")
			return err
		}},
		"deallocate": {"gameservers/gs-1", func(ctx context.Context, be fleetCalls, conn *fleet.Connection) error {
			return be.Deallocate(ctx, conn, 1, "tenant-ns/gs-1")
		}},
		"health_check": {"version", func(ctx context.Context, be fleetCalls, conn *fleet.Connection) error {
			return be.HealthCheck(ctx, conn)
		}},
		"test_connection": {"version", func(ctx context.Context, be fleetCalls, conn *fleet.Connection) error {
			_, err := be.TestConnection(ctx, conn)
			return err
		}},
		"access_review": {"selfsubjectaccessreviews", func(ctx context.Context, be fleetCalls, conn *fleet.Connection) error {
			_, err := be.TestConnection(ctx, conn)
			return err
		}},
	}
	for name, tc := range calls {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t)
			c.set(func(c *cluster) { c.pad, c.padPath = oneMebibytePlus, tc.padPath })
			be, _ := connBackend(t)

			err := tc.call(t.Context(), be, connTo(c, 9, 1, tenantToken, "tenant-ns"))

			assert.Equal(t, []any{fleet.ErrConnectionPlugin, true}, []any{classOf(err), strings.Contains(errString(err), "too long")}, errString(err))
		})
	}
}

// fleetCalls are the calls of the backend that the size tests make.
type fleetCalls interface {
	fleet.Backend
	TestConnection(context.Context, *fleet.Connection) (fleet.TestResult, error)
}

func TestListServers_with_a_connection_should_read_an_answer_over_one_mebibyte(t *testing.T) {
	c := newCluster(t)
	c.set(func(c *cluster) { c.pad = 2 * 1048576 })
	be, _ := connBackend(t)

	servers, err := be.ListServers(t.Context(), connTo(c, 9, 1, tenantToken, "tenant-ns"))

	require.NoError(t, err)
	assert.Len(t, servers, 1)
}

func TestWatch_with_a_connection_should_read_an_update_over_one_mebibyte(t *testing.T) {
	c := newCluster(t)
	c.set(func(c *cluster) { c.pad = 2 * 1048576 })
	be, _ := connBackend(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	ch, err := be.Watch(ctx, connTo(c, 9, 1, tenantToken, "tenant-ns"), 1, "tenant-ns/gs-1")
	require.NoError(t, err)
	upd := <-ch

	assert.Equal(t, fleet.StatusUpdate{Status: fleet.StatusReady}, upd)
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
