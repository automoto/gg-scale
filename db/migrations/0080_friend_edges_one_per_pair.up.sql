-- Two requests that crossed gave a pair two rows. Keep one: the older of two
-- friendships, and no open request beside a friendship or a block. Two open
-- requests stay, because the next accept removes the second one.
DELETE FROM friend_edges a
USING friend_edges b
WHERE a.from_account_id = b.to_account_id
  AND a.to_account_id = b.from_account_id
  AND ((a.status = 'accepted' AND b.status = 'accepted' AND a.id > b.id)
    OR (a.status = 'pending' AND b.status IN ('accepted', 'blocked')));
