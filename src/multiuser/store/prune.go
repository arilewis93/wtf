package store

import (
	"context"
	"time"
)

// usedTokenGrace keeps a just-used sign-in link for a moment, because
// ConsumeLoginToken reads its phone back right after marking it used.
const usedTokenGrace = time.Minute

// PruneCounts says how many dead rows PruneExpired removed.
type PruneCounts struct {
	Sessions            int64
	LoginTokens         int64
	OwnershipChallenges int64
}

// PruneExpired removes rows that can never be used again: sessions at or past
// their expiry (SessionUser already refuses them), sign-in links that are
// used (a minute ago or more) or expired, and ownership-challenge rows that
// are used (the same grace period) or expired. It never touches users,
// passkeys, device owners, API keys, settings or the audit log: those are
// configuration and are kept.
//
// Ownership-challenge rows share login_tokens' usedTokenGrace rather than
// going the moment they are used: VerifyOwnershipChallenge marks a row used
// and then reads its phone back in a separate statement (the same shape
// ConsumeLoginToken's own phone read-back has), and a sweep landing in that
// window would otherwise turn a successful verify into a bare "no rows"
// error instead of the clean result it just earned. An expired-but-never-used
// row has nothing left reading it, so it goes the moment it expires, no
// grace needed.
func (s *Store) PruneExpired(ctx context.Context) (PruneCounts, error) {
	var c PruneCounts
	now := s.now()
	res, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, now)
	if err != nil {
		return c, err
	}
	c.Sessions, _ = res.RowsAffected()
	res, err = s.db.ExecContext(ctx, `DELETE FROM login_tokens WHERE used_at <= ? OR expires_at <= ?`, now.Add(-usedTokenGrace), now)
	if err != nil {
		return c, err
	}
	c.LoginTokens, _ = res.RowsAffected()
	res, err = s.db.ExecContext(ctx,
		`DELETE FROM ownership_challenges WHERE (used_at IS NOT NULL AND used_at <= ?) OR expires_at <= ?`,
		now.Add(-usedTokenGrace), now)
	if err != nil {
		return c, err
	}
	c.OwnershipChallenges, _ = res.RowsAffected()
	return c, nil
}
