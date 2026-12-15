-- 0064 down drops this column. The emails that the up migration cleared do
-- not come back.
ALTER TABLE project_players
    ADD COLUMN signup_pending boolean NOT NULL DEFAULT false;

DROP TABLE email_challenges;
