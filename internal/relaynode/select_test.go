package relaynode_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/relaynode"
)

func node(region string, urls ...string) relaynode.Node {
	return relaynode.Node{Region: region, TURNURLs: urls, Weight: 100}
}

func fixedSource(nodes ...relaynode.Node) relaynode.EligibleFunc {
	return func(context.Context) ([]relaynode.Node, error) { return nodes, nil }
}

func TestSelect_should_serve_only_the_requested_region_when_it_has_a_node(t *testing.T) {
	sel := relaynode.NewSelector(fixedSource(
		node("us-east", "turn:a:3478"),
		node("eu-west", "turn:b:3478"),
	), nil)

	got, err := sel.Select(t.Context(), "eu-west", "k")

	require.NoError(t, err)
	assert.Equal(t, relaynode.Selection{URLs: []string{"turn:b:3478"}, Region: "eu-west"}, got)
}

func TestSelect_should_fall_back_to_every_node_for_an_unknown_region(t *testing.T) {
	sel := relaynode.NewSelector(fixedSource(
		node("us-east", "turn:a:3478"),
		node("eu-west", "turn:b:3478"),
	), nil)

	got, err := sel.Select(t.Context(), "ap-south", "k")

	require.NoError(t, err)
	assert.Len(t, got.URLs, 1)
}

func TestSelect_should_report_the_region_when_the_fallback_has_one_region(t *testing.T) {
	sel := relaynode.NewSelector(fixedSource(
		node("us-east", "turn:a:3478"),
		node("us-east", "turn:b:3478"),
	), nil)

	got, err := sel.Select(t.Context(), "eu-west", "k")

	require.NoError(t, err)
	assert.Equal(t, "us-east", got.Region)
}

func TestSelect_should_return_no_eligible_nodes_when_there_are_none(t *testing.T) {
	sel := relaynode.NewSelector(fixedSource(), nil)

	_, err := sel.Select(t.Context(), "us-east", "k")

	assert.ErrorIs(t, err, relaynode.ErrNoEligibleNodes)
}

func TestSelect_should_pass_through_source_errors(t *testing.T) {
	boom := errors.New("db down")
	sel := relaynode.NewSelector(func(context.Context) ([]relaynode.Node, error) { return nil, boom }, nil)

	_, err := sel.Select(t.Context(), "us-east", "k")

	assert.ErrorIs(t, err, boom)
}

func weighted(id int64, region string, weight int, urls ...string) relaynode.Node {
	return relaynode.Node{ID: id, Region: region, TURNURLs: urls, Weight: weight}
}

func TestSelect_should_return_one_node_urls(t *testing.T) {
	sel := relaynode.NewSelector(fixedSource(
		weighted(1, "us-east", 100, "turn:a:3478?transport=udp", "turns:a:5349?transport=tcp"),
		weighted(2, "us-east", 100, "turn:b:3478?transport=udp", "turns:b:5349?transport=tcp"),
	), nil)

	got, err := sel.Select(t.Context(), "us-east", "m:1")

	require.NoError(t, err)
	assert.Contains(t, [][]string{
		{"turn:a:3478?transport=udp", "turns:a:5349?transport=tcp"},
		{"turn:b:3478?transport=udp", "turns:b:5349?transport=tcp"},
	}, got.URLs)
}

func TestSelect_should_return_the_same_node_for_the_same_key(t *testing.T) {
	sel := relaynode.NewSelector(fixedSource(
		weighted(1, "us-east", 100, "turn:a:3478"),
		weighted(2, "us-east", 100, "turn:b:3478"),
		weighted(3, "us-east", 100, "turn:c:3478"),
	), nil)
	first, err := sel.Select(t.Context(), "us-east", "m:42")
	require.NoError(t, err)

	for range 100 {
		got, err := sel.Select(t.Context(), "us-east", "m:42")
		require.NoError(t, err)
		require.Equal(t, first.URLs, got.URLs)
	}
}

func TestSelect_should_split_keys_by_weight(t *testing.T) {
	sel := relaynode.NewSelector(fixedSource(
		weighted(1, "us-east", 10, "turn:a:3478"),
		weighted(2, "us-east", 90, "turn:b:3478"),
	), nil)
	const keys = 20000
	onA := 0

	for i := range keys {
		got, err := sel.Select(t.Context(), "us-east", fmt.Sprintf("m:%d", i))
		require.NoError(t, err)
		if got.URLs[0] == "turn:a:3478" {
			onA++
		}
	}

	assert.InDelta(t, 0.10, float64(onA)/keys, 0.02)
}

func TestSelect_should_never_pick_a_weight_0_node(t *testing.T) {
	sel := relaynode.NewSelector(fixedSource(
		weighted(1, "us-east", 0, "turn:a:3478"),
		weighted(2, "us-east", 100, "turn:b:3478"),
	), nil)

	for i := range 1000 {
		got, err := sel.Select(t.Context(), "us-east", fmt.Sprintf("m:%d", i))
		require.NoError(t, err)
		require.Equal(t, []string{"turn:b:3478"}, got.URLs)
	}
}

func TestSelect_should_keep_every_key_on_unchanged_nodes_when_a_weight_changes(t *testing.T) {
	pick := func(w3 int, key string) string {
		sel := relaynode.NewSelector(fixedSource(
			weighted(1, "us-east", 100, "turn:a:3478"),
			weighted(2, "us-east", 100, "turn:b:3478"),
			weighted(3, "us-east", w3, "turn:c:3478"),
		), nil)
		got, err := sel.Select(t.Context(), "us-east", key)
		require.NoError(t, err)
		return got.URLs[0]
	}
	const keys = 3000
	moved := 0

	for i := range keys {
		key := fmt.Sprintf("m:%d", i)
		before := pick(100, key)
		if before == "turn:c:3478" {
			continue
		}
		if pick(50, key) != before {
			moved++
		}
	}

	assert.Zero(t, moved)
}

func TestSelect_should_only_move_keys_from_old_nodes_to_the_new_node_in_a_canary_step(t *testing.T) {
	pick := func(wOld, wNew int, key string) string {
		sel := relaynode.NewSelector(fixedSource(
			weighted(1, "us-east", wOld, "turn:a:3478"),
			weighted(2, "us-east", wOld, "turn:b:3478"),
			weighted(3, "us-east", wNew, "turn:c:3478"),
		), nil)
		got, err := sel.Select(t.Context(), "us-east", key)
		require.NoError(t, err)
		return got.URLs[0]
	}
	movedToNew := 0

	for i := range 3000 {
		key := fmt.Sprintf("m:%d", i)
		before, after := pick(100, 1, key), pick(50, 50, key)
		if before == after {
			continue
		}
		require.Equal(t, "turn:c:3478", after, "key %s moved between old nodes", key)
		movedToNew++
	}

	assert.Positive(t, movedToNew)
}

func TestSelect_should_fall_back_to_all_regions_when_the_region_has_only_weight_0(t *testing.T) {
	sel := relaynode.NewSelector(fixedSource(
		weighted(1, "us-east", 0, "turn:a:3478"),
		weighted(2, "eu-west", 100, "turn:b:3478"),
	), nil)

	got, err := sel.Select(t.Context(), "us-east", "m:1")

	require.NoError(t, err)
	assert.Equal(t, []string{"turn:b:3478"}, got.URLs)
}

func TestSelect_should_use_only_the_region_nodes_when_one_has_weight(t *testing.T) {
	sel := relaynode.NewSelector(fixedSource(
		weighted(1, "us-east", 0, "turn:a:3478"),
		weighted(2, "us-east", 1, "turn:b:3478"),
		weighted(3, "eu-west", 100, "turn:c:3478"),
	), nil)

	for i := range 200 {
		got, err := sel.Select(t.Context(), "us-east", fmt.Sprintf("m:%d", i))
		require.NoError(t, err)
		require.Equal(t, []string{"turn:b:3478"}, got.URLs)
	}
}

func TestSelect_should_serve_the_embedded_relay_when_no_node_is_eligible(t *testing.T) {
	embedded := node("", "turn:203.0.113.10:3478?transport=udp")
	sel := relaynode.NewSelector(fixedSource(), &embedded)

	got, err := sel.Select(t.Context(), "us-east", "k")

	require.NoError(t, err)
	assert.Equal(t, relaynode.Selection{URLs: []string{"turn:203.0.113.10:3478?transport=udp"}, Region: ""}, got)
}

func TestSelect_should_leave_the_embedded_relay_out_of_a_region_match(t *testing.T) {
	embedded := node("", "turn:203.0.113.10:3478?transport=udp")
	sel := relaynode.NewSelector(fixedSource(node("us-east", "turn:a:3478")), &embedded)

	got, err := sel.Select(t.Context(), "us-east", "k")

	require.NoError(t, err)
	assert.Equal(t, []string{"turn:a:3478"}, got.URLs)
}

func TestSelect_should_include_the_embedded_relay_in_the_fallback(t *testing.T) {
	embedded := node("", "turn:203.0.113.10:3478?transport=udp")
	sel := relaynode.NewSelector(fixedSource(node("us-east", "turn:a:3478")), &embedded)

	got, err := sel.Select(t.Context(), "eu-west", "k")

	require.NoError(t, err)
	assert.Contains(t, [][]string{{"turn:a:3478"}, {"turn:203.0.113.10:3478?transport=udp"}}, got.URLs)
}

func TestSelect_should_match_the_region_case_insensitively(t *testing.T) {
	sel := relaynode.NewSelector(fixedSource(
		node("us-east", "turn:a:3478"),
		node("eu-west", "turn:b:3478"),
	), nil)

	got, err := sel.Select(t.Context(), " US-East ", "k")

	require.NoError(t, err)
	assert.Equal(t, relaynode.Selection{URLs: []string{"turn:a:3478"}, Region: "us-east"}, got)
}

func TestSelect_should_serve_the_embedded_relay_when_the_source_fails(t *testing.T) {
	embedded := node("", "turn:203.0.113.10:3478?transport=udp")
	sel := relaynode.NewSelector(func(context.Context) ([]relaynode.Node, error) { return nil, errors.New("db down") }, &embedded)

	got, err := sel.Select(t.Context(), "us-east", "k")

	require.NoError(t, err)
	assert.Equal(t, []string{"turn:203.0.113.10:3478?transport=udp"}, got.URLs)
}

// countingSource counts its reads.
type countingSource struct {
	calls int
	nodes []relaynode.Node
}

func (c *countingSource) eligible(context.Context) ([]relaynode.Node, error) {
	c.calls++
	return c.nodes, nil
}

func TestSelect_should_reuse_a_recent_read_of_the_eligible_nodes(t *testing.T) {
	src := &countingSource{nodes: []relaynode.Node{node("us-east", "turn:a:3478")}}
	sel := relaynode.NewSelector(src.eligible, nil)
	now := time.Unix(1000, 0)
	sel.SetClock(func() time.Time { return now })

	for range 3 {
		_, err := sel.Select(t.Context(), "us-east", "k")
		require.NoError(t, err)
	}

	assert.Equal(t, 1, src.calls)
}

func TestSelect_should_read_the_eligible_nodes_again_after_the_cache_expires(t *testing.T) {
	src := &countingSource{nodes: []relaynode.Node{node("us-east", "turn:a:3478")}}
	sel := relaynode.NewSelector(src.eligible, nil)
	now := time.Unix(1000, 0)
	sel.SetClock(func() time.Time { return now })
	_, err := sel.Select(t.Context(), "us-east", "k")
	require.NoError(t, err)
	now = now.Add(3 * time.Second)

	_, err = sel.Select(t.Context(), "us-east", "k")

	require.NoError(t, err)
	assert.Equal(t, 2, src.calls)
}

func TestSelect_should_not_cache_a_failed_read(t *testing.T) {
	calls := 0
	sel := relaynode.NewSelector(func(context.Context) ([]relaynode.Node, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("db down")
		}
		return []relaynode.Node{node("us-east", "turn:a:3478")}, nil
	}, nil)
	_, _ = sel.Select(t.Context(), "us-east", "k")

	got, err := sel.Select(t.Context(), "us-east", "k")

	require.NoError(t, err)
	assert.Equal(t, []string{"turn:a:3478"}, got.URLs)
}
