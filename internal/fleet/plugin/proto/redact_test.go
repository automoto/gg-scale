package fleetpb_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	fleetpb "github.com/automoto/gg-scale/internal/fleet/plugin/proto"
)

const marker = "tok-PROTOMARKER-9d41"

func markerConnection() *fleetpb.Connection {
	return &fleetpb.Connection{
		Id: 4, Version: 2, TenantId: 1, ProjectId: 3,
		Settings:     map[string]string{"api_url": "https://203.0.113.10"},
		Secrets:      map[string]string{"token": marker},
		AllowedCidrs: []string{"127.0.0.0/8"},
	}
}

// messagesWithMarker are the messages of the protocol that hold a connection.
func messagesWithMarker() map[string]any {
	return map[string]any{
		"connection":  markerConnection(),
		"allocate":    &fleetpb.AllocateRequest{Request: &fleetpb.AllocationRequest{TenantId: 1, ProjectId: 3}, Connection: markerConnection()},
		"deallocate":  &fleetpb.DeallocateRequest{AllocationId: 1, Connection: markerConnection()},
		"status":      &fleetpb.StatusRequest{AllocationId: 1, Connection: markerConnection()},
		"watch":       &fleetpb.WatchRequest{AllocationId: 1, Connection: markerConnection()},
		"health":      &fleetpb.HealthCheckRequest{Connection: markerConnection()},
		"cleanup":     &fleetpb.CleanupResolutionRequest{ResolutionId: "mm_1", Connection: markerConnection()},
		"list":        &fleetpb.ListServersRequest{Connection: markerConnection()},
		"test":        &fleetpb.TestConnectionRequest{Connection: markerConnection()},
		"in a struct": struct{ Req any }{Req: &fleetpb.AllocateRequest{Connection: markerConnection()}},
		"in a slice":  []any{&fleetpb.TestConnectionRequest{Connection: markerConnection()}},
	}
}

func slogText(v any, json bool) string {
	var buf bytes.Buffer
	var h slog.Handler = slog.NewTextHandler(&buf, nil)
	if json {
		h = slog.NewJSONHandler(&buf, nil)
	}
	slog.New(h).Info("call", "req", v)
	return buf.String()
}

// printings are the ways that a message can reach a log line or an error.
func printings(v any) map[string]string {
	jsonOut, err := json.Marshal(struct{ Req any }{Req: v})
	if err != nil {
		jsonOut = []byte(err.Error())
	}
	return map[string]string{
		"%v":           fmt.Sprintf("%v", v),
		"%+v":          fmt.Sprintf("%+v", v),
		"%#v":          fmt.Sprintf("%#v", v),
		"%s":           fmt.Sprintf("%s", v),
		"%q":           fmt.Sprintf("%q", v),
		"Sprint":       fmt.Sprint(v),
		"slog text":    slogText(v, false),
		"slog json":    slogText(v, true),
		"json":         string(jsonOut),
		"wrapped":      fmt.Errorf("call: %w", fmt.Errorf("request %v", v)).Error(),
		"grpc error":   status.Errorf(codes.Internal, "request %v", v).Error(),
		"joined error": errors.Join(errors.New("call"), fmt.Errorf("%+v", v)).Error(),
	}
}

func TestMessages_should_not_print_the_secret_of_the_connection(t *testing.T) {
	for name, msg := range messagesWithMarker() {
		for how, out := range printings(msg) {
			t.Run(name+" "+how, func(t *testing.T) {
				assert.NotContains(t, out, marker)
			})
		}
	}
}

func TestConnection_print_should_keep_the_values_that_are_not_secret(t *testing.T) {
	out := fmt.Sprintf("%v", markerConnection())

	assert.Contains(t, out, "203.0.113.10")
}

func TestConnection_print_should_show_that_a_secret_is_there(t *testing.T) {
	out := fmt.Sprintf("%v", markerConnection())

	assert.Contains(t, out, "token")
}

func TestRequest_print_should_not_change_the_secrets_of_the_request(t *testing.T) {
	req := &fleetpb.AllocateRequest{Connection: markerConnection()}

	_ = fmt.Sprintf("%v", req)

	assert.Equal(t, marker, req.GetConnection().GetSecrets()["token"])
}

func TestConnection_print_of_nil_should_not_panic(t *testing.T) {
	var c *fleetpb.Connection

	assert.NotPanics(t, func() { _ = fmt.Sprintf("%v %+v", c, &fleetpb.AllocateRequest{}) })
}
