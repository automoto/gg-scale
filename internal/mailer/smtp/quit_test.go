package smtp

import (
	"context"
	"net"
	"net/textproto"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/mailer"
)

// countingServer accepts each message and counts it. reject is the start of a
// command that gets reply, or "." for the end of the message; an empty reply
// closes the connection.
func countingServer(t *testing.T, reject, reply string) (string, *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	accepted := &atomic.Int32{}
	serve := func(conn net.Conn) {
		defer func() { _ = conn.Close() }()
		tp := textproto.NewConn(conn)
		_ = tp.PrintfLine("220 fake ESMTP")
		for {
			line, err := tp.ReadLine()
			if err != nil {
				return
			}
			switch {
			case reject != "" && strings.HasPrefix(line, reject):
				if reply == "" {
					return
				}
				_ = tp.PrintfLine("%s", reply)
			case strings.HasPrefix(line, "DATA"):
				_ = tp.PrintfLine("354 go on")
				if _, err := tp.ReadDotLines(); err != nil {
					return
				}
				if reject == "." && reply != "" {
					_ = tp.PrintfLine("%s", reply)
					continue
				}
				accepted.Add(1)
				if reject == "." {
					return
				}
				_ = tp.PrintfLine("250 queued")
			case strings.HasPrefix(line, "QUIT"):
				_ = tp.PrintfLine("221 bye")
				return
			default:
				_ = tp.PrintfLine("250 ok")
			}
		}
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serve(conn)
		}
	}()
	return ln.Addr().String(), accepted
}

// sendWithRetry sends one message as River does: again after an error.
func sendWithRetry(t *testing.T, addr string, attempts int, to ...string) error {
	t.Helper()
	m, err := mailer.New("smtp", addr, "", "", "no-reply@example.test", TLSModeOff)
	require.NoError(t, err)
	for range attempts {
		if err = m.Send(context.Background(), mailer.Message{To: to, Subject: "Reset", Body: "hello"}); err == nil {
			return nil
		}
	}
	return err
}

func TestSend_should_deliver_one_mail_when_the_server_fails_after_it_took_the_message(t *testing.T) {
	cases := map[string]struct {
		reject, reply string
		attempts      int
	}{
		"the server closes the connection at QUIT": {"QUIT", "", 3},
		"the server answers 421 to QUIT":           {"QUIT", "421 4.3.2 shutting down", 3},
		"control: the server answers 221 to QUIT":  {"", "", 3},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			addr, accepted := countingServer(t, c.reject, c.reply)

			_ = sendWithRetry(t, addr, c.attempts, "player@example.org")

			assert.Equal(t, int32(1), accepted.Load())
		})
	}
}

// The server can have the message or not, so the caller must decide.
func TestSend_should_tell_that_the_delivery_is_unknown_when_the_answer_is_lost(t *testing.T) {
	addr, _ := countingServer(t, ".", "")

	err := sendWithRetry(t, addr, 1, "player@example.org")

	assert.ErrorIs(t, err, mailer.ErrDeliveryUnknown)
}

func TestSend_should_fail_when_the_server_refuses_the_message(t *testing.T) {
	addr, _ := countingServer(t, ".", "451 4.3.0 try again later")

	err := sendWithRetry(t, addr, 1, "player@example.org")

	assert.ErrorContains(t, err, "451")
	assert.NotErrorIs(t, err, mailer.ErrDeliveryUnknown)
}

func TestSend_should_reach_the_other_recipients_when_the_server_refuses_one(t *testing.T) {
	for name, c := range map[string]struct {
		reject   string
		accepted int32
		fails    bool
	}{
		"one refused": {"RCPT TO:<old@", 1, false},
		"all refused": {"RCPT TO:", 0, true},
	} {
		t.Run(name, func(t *testing.T) {
			addr, accepted := countingServer(t, c.reject, "550 5.1.1 no such user")

			err := sendWithRetry(t, addr, 1, "old@example.org", "admin@example.org")

			assert.Equal(t, c.fails, err != nil, "error: %v", err)
			assert.Equal(t, c.accepted, accepted.Load())
		})
	}
}
