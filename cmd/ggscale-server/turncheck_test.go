package main

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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

// turnMethod returns the STUN method of a datagram, or -1 for ChannelData and
// non-STUN packets.
func turnMethod(p []byte) int {
	if len(p) < 20 || p[0] >= 0x40 {
		return -1
	}
	t := int(p[0])<<8 | int(p[1])
	return t&0x000f | (t&0x00e0)>>1 | (t&0x3e00)>>2
}

const (
	methodChannelBind      = 0x009
	methodCreatePermission = 0x008
	methodSend             = 0x006
)

// startDropProxy puts a UDP proxy in front of a relay URL. It drops the client
// datagrams for which drop returns true, and returns the proxy's turn URL.
func startDropProxy(t *testing.T, relayURL string, drop func([]byte) bool) string {
	t.Helper()
	upstream, err := net.ResolveUDPAddr("udp4", strings.TrimSuffix(strings.TrimPrefix(relayURL, "turn:"), "?transport=udp"))
	require.NoError(t, err)
	front, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	var mu sync.Mutex
	back := map[string]*net.UDPConn{}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		_ = front.Close()
		mu.Lock()
		for _, c := range back {
			_ = c.Close()
		}
		mu.Unlock()
		wg.Wait()
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		buf := make([]byte, 2048)
		for {
			n, from, err := front.ReadFrom(buf)
			if err != nil {
				return
			}
			if drop(buf[:n]) {
				continue
			}
			mu.Lock()
			c := back[from.String()]
			if c == nil {
				if c, err = net.DialUDP("udp4", nil, upstream); err != nil {
					mu.Unlock()
					continue
				}
				back[from.String()] = c
				wg.Add(1)
				go func() {
					defer wg.Done()
					rb := make([]byte, 2048)
					for {
						m, err := c.Read(rb)
						if err != nil {
							return
						}
						_, _ = front.WriteTo(rb[:m], from)
					}
				}()
			}
			mu.Unlock()
			_, _ = c.Write(buf[:n])
		}
	}()
	return "turn:" + front.LocalAddr().String() + "?transport=udp"
}

func TestRunTurnCheck_should_stop_at_the_deadline_when_a_permission_is_lost(t *testing.T) {
	a := startTurnCheckRelay(t)
	b := startDropProxy(t, startTurnCheckRelay(t), func(p []byte) bool { return turnMethod(p) == methodCreatePermission })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()

	err := runTurnCheck(ctx, []string{a, b}, turnCheckEnv(turnCheckTestSecret), &bytes.Buffer{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "timeout")
	assert.Contains(t, err.Error(), "permission")
	assert.Less(t, time.Since(start), 4*time.Second)
}

func TestRunTurnCheck_should_fail_when_data_from_b_to_a_is_lost(t *testing.T) {
	a := startTurnCheckRelay(t)
	b := startDropProxy(t, startTurnCheckRelay(t), func(p []byte) bool {
		m := turnMethod(p)
		return m == methodSend || m == methodChannelBind || (len(p) > 0 && p[0] >= 0x40 && p[0] < 0x80)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	err := runTurnCheck(ctx, []string{a, b}, turnCheckEnv(turnCheckTestSecret), &bytes.Buffer{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "send b to a")
}

func secretEnv(vars map[string]string) func(string) string {
	return func(k string) string { return vars[k] }
}

func writeSecretFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "secret")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func TestTurnCheckSecret_should_prefer_the_file_over_the_plain_variable(t *testing.T) {
	path := writeSecretFile(t, "from-file\n")

	got, err := turnCheckSecret(secretEnv(map[string]string{
		"RELAY_SHARED_SECRET":      "from-env",
		"RELAY_SHARED_SECRET_FILE": path,
	}))

	require.NoError(t, err)
	assert.Equal(t, "from-file", got)
}

func TestTurnCheckSecret_should_treat_an_empty_file_as_unset_even_with_the_plain_variable(t *testing.T) {
	path := writeSecretFile(t, "\n")

	_, err := turnCheckSecret(secretEnv(map[string]string{
		"RELAY_SHARED_SECRET":      "from-env",
		"RELAY_SHARED_SECRET_FILE": path,
	}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "RELAY_SHARED_SECRET")
}

func TestTurnCheckSecret_should_fail_when_the_file_is_unreadable(t *testing.T) {
	_, err := turnCheckSecret(secretEnv(map[string]string{
		"RELAY_SHARED_SECRET":      "from-env",
		"RELAY_SHARED_SECRET_FILE": filepath.Join(t.TempDir(), "missing"),
	}))

	require.Error(t, err)
}

func TestRunTurnCheck_should_stop_at_the_deadline_when_a_later_permission_is_lost(t *testing.T) {
	seen := 0
	a := startDropProxy(t, startTurnCheckRelay(t), func(p []byte) bool {
		if turnMethod(p) != methodCreatePermission {
			return false
		}
		seen++
		return seen > 1
	})
	b := startTurnCheckRelay(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()

	err := runTurnCheck(ctx, []string{a, b}, turnCheckEnv(turnCheckTestSecret), &bytes.Buffer{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "timeout")
	assert.Contains(t, err.Error(), "send a to b")
	assert.Less(t, time.Since(start), 4*time.Second)
}
