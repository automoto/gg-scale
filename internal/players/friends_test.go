package players

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// renderFriendsWithNoDisplayNames renders one account in each list. No account
// has a display name, and each has its own email.
func renderFriendsWithNoDisplayNames(t *testing.T) string {
	t.Helper()
	return renderPage(t, FriendsPage(FriendsView{
		AccountEmail:    "me@example.com",
		CSRFToken:       "tok",
		Accepted:        []FriendRow{{AccountID: "1", Email: "friend@example.com"}},
		IncomingPending: []FriendRow{{AccountID: "2", Email: "asker@example.com"}},
		OutgoingPending: []FriendRow{{AccountID: "3", Email: "requested@example.com"}},
		Blocked:         []FriendRow{{AccountID: "4", Email: "blocked@example.com"}},
	}))
}

// A game client can send a friend request or a block to any player of its
// game. So the page must not show the email of the account that got it.
func TestFriendsPage_should_not_show_the_email_of_an_account_that_got_a_sent_request(t *testing.T) {
	html := renderFriendsWithNoDisplayNames(t)

	assert.NotContains(t, html, "requested@example.com")
}

func TestFriendsPage_should_not_show_the_email_of_a_blocked_account(t *testing.T) {
	html := renderFriendsWithNoDisplayNames(t)

	assert.NotContains(t, html, "blocked@example.com")
}

func TestFriendsPage_should_show_a_fixed_text_for_a_sent_request_and_a_block_with_no_display_name(t *testing.T) {
	html := renderFriendsWithNoDisplayNames(t)

	assert.Equal(t, 2, strings.Count(html, "Player with no display name"))
}

// A friend accepted, and the sender of an incoming request chose to ask. So
// the page shows their email when they have no display name.
func TestFriendsPage_should_show_the_email_of_a_friend_and_of_an_incoming_request_with_no_display_name(t *testing.T) {
	html := renderFriendsWithNoDisplayNames(t)

	for _, email := range []string{"friend@example.com", "asker@example.com"} {
		assert.Contains(t, html, email)
	}
}

func TestFriendsPage_should_show_the_display_name_of_a_sent_request_and_of_a_block(t *testing.T) {
	html := renderPage(t, FriendsPage(FriendsView{
		CSRFToken:       "tok",
		OutgoingPending: []FriendRow{{AccountID: "3", Email: "requested@example.com", DisplayName: "Requested Rider"}},
		Blocked:         []FriendRow{{AccountID: "4", Email: "blocked@example.com", DisplayName: "Blocked Biker"}},
	}))

	for _, name := range []string{"Requested Rider", "Blocked Biker"} {
		assert.Contains(t, html, name)
	}
}
