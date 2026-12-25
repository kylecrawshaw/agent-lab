package store

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"time"
)

var _ GatewayStore = (*SQLite)(nil)

// RecordMissing notes one missing vendor at the current time.
func (s *SQLite) RecordMissing(ctx context.Context, subject, vendor string) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO missing (subject, vendor, seen_at) VALUES (?, ?, ?)`,
		subject, vendor, fmtTime(s.Now()))
	return err
}

// ClaimMissing marks a person's unclaimed rows since a time as claimed and
// returns their vendors, each once, sorted.
func (s *SQLite) ClaimMissing(ctx context.Context, subject string, since time.Time) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `UPDATE missing SET claimed_at = ?
		WHERE subject = ? AND seen_at >= ? AND claimed_at IS NULL RETURNING vendor`,
		fmtTime(s.Now()), subject, fmtTime(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		seen[v] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(seen))
	for v := range seen {
		out = append(out, v)
	}
	sort.Strings(out)
	return out, nil
}

// PurgeMissing deletes claimed rows seen before the given time, and
// unclaimed ones seen a week before it (a bot that never asked).
func (s *SQLite) PurgeMissing(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM missing WHERE seen_at < ? AND (claimed_at IS NOT NULL OR seen_at < ?)`,
		fmtTime(before), fmtTime(before.Add(-7*24*time.Hour)))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// GetCatalog reads a stored tool catalog.
func (s *SQLite) GetCatalog(ctx context.Context, vendor string) (Catalog, error) {
	var (
		c       Catalog
		tools   string
		fetched dbTime
	)
	err := s.db.QueryRowContext(ctx, `SELECT vendor, tools_json, fetched_at FROM catalogs WHERE vendor = ?`, vendor).
		Scan(&c.Vendor, &tools, &fetched)
	if errors.Is(err, sql.ErrNoRows) {
		return Catalog{}, ErrNotFound
	}
	if err != nil {
		return Catalog{}, err
	}
	c.ToolsJSON, c.FetchedAt = []byte(tools), fetched.t
	return c, nil
}

// PutCatalog stores a tool catalog; FetchedAt defaults to now.
func (s *SQLite) PutCatalog(ctx context.Context, c Catalog) error {
	at := c.FetchedAt
	if at.IsZero() {
		at = s.Now()
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO catalogs (vendor, tools_json, fetched_at) VALUES (?, ?, ?)
		ON CONFLICT (vendor) DO UPDATE SET tools_json = excluded.tools_json, fetched_at = excluded.fetched_at`,
		c.Vendor, string(c.ToolsJSON), fmtTime(at))
	return err
}
