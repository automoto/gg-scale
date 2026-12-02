package main

import (
	"bytes"
	"context"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/relay"
)

const turnCheckTestSecret = "turn-check-secret-0123456789abcdef"

func startTurnCheckRelay(t *testing.T) string {
	t.Helper()
	port := freeUDPPort(t)
	srv, err := relay.NewServer(relay.ServerConfig{
		PublicIP:          "127.0.0.1",
		BindAddr:          "127.0.0.1",
		BindPort:          port,
		AllowPrivatePeers: true,
		Issuer:            relay.NewIssuer(turnCheckTestSecret, "ggscale", time.Minute),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })
	return "turn:127.0.0.1:" + strconv.Itoa(port) + "?transport=udp"
}

func turnCheckEnv(secret string) func(string) string {
	return func(k string) string {
		switch k {
		case "RELAY_SHARED_SECRET":
			return secret
		case "RELAY_REALM":
			return "ggscale"
		}
		return ""
	}
}

func TestRunTurnCheck_should_pass_between_two_relays(t *testing.T) {
	a, b := startTurnCheckRelay(t), startTurnCheckRelay(t)
	var out bytes.Buffer

	err := runTurnCheck(context.Background(), []string{a, b}, turnCheckEnv(turnCheckTestSecret), &out)

	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(out.String(), "turn-check ok "+a+" "+b+" "), out.String())
}

func TestRunTurnCheck_should_fail_with_a_wrong_secret(t *testing.T) {
	a, b := startTurnCheckRelay(t), startTurnCheckRelay(t)

	err := runTurnCheck(context.Background(), []string{a, b}, turnCheckEnv(strings.Repeat("x", 32)), &bytes.Buffer{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "allocate a")
}

func TestRunTurnCheck_should_fail_when_a_relay_does_not_answer(t *testing.T) {
	a := startTurnCheckRelay(t)
	dead := "turn:127.0.0.1:" + strconv.Itoa(freeUDPPort(t)) + "?transport=udp"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()

	err := runTurnCheck(ctx, []string{a, dead}, turnCheckEnv(turnCheckTestSecret), &bytes.Buffer{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "timeout")
	assert.Less(t, time.Since(start), 11*time.Second)
}

func TestRunTurnCheck_should_refuse_missing_arguments(t *testing.T) {
	err := runTurnCheck(context.Background(), []string{"turn:127.0.0.1:3478"}, turnCheckEnv(turnCheckTestSecret), &bytes.Buffer{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "usage")
}

func TestRunTurnCheck_should_refuse_a_missing_secret(t *testing.T) {
	err := runTurnCheck(context.Background(), []string{"turn:a:1", "turn:b:1"}, turnCheckEnv(""), &bytes.Buffer{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "RELAY_SHARED_SECRET")
}

func TestRunTurnCheck_should_refuse_a_non_udp_transport(t *testing.T) {
	a := startTurnCheckRelay(t)
	tcp := strings.Replace(a, "transport=udp", "transport=tcp", 1)

	err := runTurnCheck(context.Background(), []string{tcp, a}, turnCheckEnv(turnCheckTestSecret), &bytes.Buffer{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "only udp")
}

// lossyConn drops the first write and reads what later writes sent.
type lossyConn struct {
	net.PacketConn
	writes int
	got    chan []byte
}

func (c *lossyConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	c.writes++
	if c.writes > 1 {
		c.got <- append([]byte(nil), p...)
	}
	return len(p), nil
}

func (c *lossyConn) SetReadDeadline(time.Time) error { return nil }

func (c *lossyConn) ReadFrom(b []byte) (int, net.Addr, error) {
	select {
	case p := <-c.got:
		return copy(b, p), nil, nil
	case <-time.After(turnCheckResend):
		return 0, nil, timeoutErr{}
	}
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestTurnCheckExchange_should_resend_after_a_lost_datagram(t *testing.T) {
	c := &lossyConn{got: make(chan []byte, 4)}
	buf := make([]byte, 64)

	n, err := turnCheckExchange(context.Background(), c, c, nil, []byte("ping"), buf)

	require.NoError(t, err)
	assert.Equal(t, "ping", string(buf[:n]))
	assert.Equal(t, 2, c.writes)
}
