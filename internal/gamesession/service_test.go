package gamesession

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestEffectiveState(t *testing.T) {
	past := time.Now().Add(-time.Minute)
	future := time.Now().Add(time.Hour)
	tests := []struct {
		name      string
		state     string
		expiresAt time.Time
		want      string
	}{
		{"open_live", "open", future, "open"},
		{"open_expired", "open", past, "expired"},
		{"in_progress_expired", "in_progress", past, "expired"},
		{"ended_stays_ended", "ended", past, "ended"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, EffectiveState(tt.state, tt.expiresAt))
		})
	}
}

func TestJoinCode_is_alphabet_and_six_chars(t *testing.T) {
	code, err := newJoinCode()
	assert.NoError(t, err)
	assert.Len(t, code, joinCodeLen)
	for _, c := range code {
		assert.Contains(t, joinCodeAlphabet, string(c), "unexpected char %q in join code", c)
	}
}

func TestCheckSize(t *testing.T) {
	tests := []struct {
		name  string
		limit int
		size  int
		want  error
	}{
		{"should_accept_a_value_at_the_limit", 8, 8, nil},
		{"should_refuse_a_value_one_byte_over_the_limit", 8, 9, &TooLargeError{Field: "props", Limit: 8}},
		{"should_accept_any_size_when_the_limit_is_zero", 0, 9, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkSize("props", make([]byte, tt.size), tt.limit)

			assert.Equal(t, tt.want, err)
		})
	}
}

func TestService_Create_should_refuse_props_over_the_limit(t *testing.T) {
	s := NewService(nil).WithMaxPropsBytes(8)

	_, err := s.Create(context.Background(), CreateParams{Props: json.RawMessage(`{"a":123}`)})

	assert.Equal(t, &TooLargeError{Field: "props", Limit: 8}, err)
}

func TestService_CheckQoS_should_refuse_qos_over_the_limit(t *testing.T) {
	s := NewService(nil).WithMaxQoSBytes(8)

	err := s.CheckQoS([]byte(`{"a":123}`))

	assert.Equal(t, &TooLargeError{Field: "qos", Limit: 8}, err)
}

func TestTooLargeError_should_name_the_field_and_the_limit(t *testing.T) {
	err := &TooLargeError{Field: "props", Limit: 16384}

	assert.EqualError(t, err, "props must not exceed 16384 bytes")
}

func TestIsMatchmade(t *testing.T) {
	tests := []struct {
		name  string
		props string
		want  bool
	}{
		{"matchmade_true", `{"game_mode": "1v1", "matchmade": true}`, true},
		{"matchmade_false", `{"matchmade": false}`, false},
		{"flag_absent", `{"game_mode": "1v1"}`, false},
		{"empty_props", `{}`, false},
		{"invalid_json", `not json`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsMatchmade([]byte(tt.props)))
		})
	}
}
