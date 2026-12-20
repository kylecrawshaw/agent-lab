package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

var _ VendorStore = (*SQLite)(nil)

// scopes are stored space-separated, as OAuth writes them.
func joinScopes(s []string) string { return strings.Join(s, " ") }

func splitScopes(s string) []string {
	f := strings.Fields(s)
	if f == nil {
		return []string{}
	}
	return f
}

// PutVendorTokens inserts or replaces one connection. ConnectedAt defaults to
// now; callers that refresh pass the row's original value through.
func (s *SQLite) PutVendorTokens(ctx context.Context, t VendorTokens) error {
	now := s.Now()
	connected := t.ConnectedAt
	if connected.IsZero() {
		connected = now
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO vendor_tokens
		(subject, vendor, access_token_enc, refresh_token_enc, scopes, expires_at, connected_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (subject, vendor) DO UPDATE SET
		  access_token_enc = excluded.access_token_enc, refresh_token_enc = excluded.refresh_token_enc,
		  scopes = excluded.scopes, expires_at = excluded.expires_at,
		  connected_at = excluded.connected_at, updated_at = excluded.updated_at`,
		t.Subject, t.Vendor, t.AccessEnc, nullBlob(t.RefreshEnc), joinScopes(t.Scopes),
		nullTime(t.ExpiresAt), fmtTime(connected), fmtTime(now))
	if err != nil && strings.Contains(err.Error(), "FOREIGN KEY") {
		return ErrNotFound // no such person
	}
	return err
}

// UpdateVendorTokens replaces the tokens of one connection only while its
// access_token_enc is still oldAccessEnc (sealed blobs carry a random nonce,
// so the blob read is the row's version). It never inserts. It reports
// whether the row changed: false means the connection was removed or
// replaced meanwhile, and the caller lost the race.
func (s *SQLite) UpdateVendorTokens(ctx context.Context, t VendorTokens, oldAccessEnc []byte) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE vendor_tokens SET
		  access_token_enc = ?, refresh_token_enc = ?, scopes = ?, expires_at = ?, updated_at = ?
		WHERE subject = ? AND vendor = ? AND access_token_enc = ?`,
		t.AccessEnc, nullBlob(t.RefreshEnc), joinScopes(t.Scopes), nullTime(t.ExpiresAt), fmtTime(s.Now()),
		t.Subject, t.Vendor, oldAccessEnc)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// GetVendorTokens reads one connection.
func (s *SQLite) GetVendorTokens(ctx context.Context, subject, vendor string) (VendorTokens, error) {
	var (
		t                   VendorTokens
		scopes              string
		exp, connected, upd dbTime
	)
	err := s.db.QueryRowContext(ctx, `SELECT subject, vendor, access_token_enc, refresh_token_enc, scopes,
		expires_at, connected_at, updated_at FROM vendor_tokens WHERE subject = ? AND vendor = ?`, subject, vendor).
		Scan(&t.Subject, &t.Vendor, &t.AccessEnc, &t.RefreshEnc, &scopes, &exp, &connected, &upd)
	if errors.Is(err, sql.ErrNoRows) {
		return VendorTokens{}, ErrNotFound
	}
	if err != nil {
		return VendorTokens{}, err
	}
	if len(t.RefreshEnc) == 0 {
		t.RefreshEnc = nil
	}
	t.Scopes, t.ExpiresAt, t.ConnectedAt, t.UpdatedAt = splitScopes(scopes), exp.t, connected.t, upd.t
	return t, nil
}

// DeleteVendorTokens removes one connection.
func (s *SQLite) DeleteVendorTokens(ctx context.Context, subject, vendor string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM vendor_tokens WHERE subject = ? AND vendor = ?`, subject, vendor)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// DeleteVendorTokensIf removes one connection only while its
// access_token_enc is still accessEnc, the blob the caller's token came
// from. It reports whether a row went: false means the connection was
// replaced or removed meanwhile.
func (s *SQLite) DeleteVendorTokensIf(ctx context.Context, subject, vendor string, accessEnc []byte) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM vendor_tokens WHERE subject = ? AND vendor = ? AND access_token_enc = ?`,
		subject, vendor, accessEnc)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// DeleteAllVendorTokens removes every connection of a person.
func (s *SQLite) DeleteAllVendorTokens(ctx context.Context, subject string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM vendor_tokens WHERE subject = ?`, subject)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ListConnections returns a person's connections, by vendor name.
func (s *SQLite) ListConnections(ctx context.Context, subject string) ([]Connection, error) {
	return s.connections(ctx, `SELECT v.subject, '', '', v.vendor, v.scopes, v.connected_at, v.updated_at
		FROM vendor_tokens v WHERE v.subject = ? ORDER BY v.vendor`, subject)
}

// AllConnections returns every connection with its person's email and Slack
// user, by email then vendor.
func (s *SQLite) AllConnections(ctx context.Context) ([]Connection, error) {
	return s.connections(ctx, `SELECT v.subject, u.email, u.slack_user, v.vendor, v.scopes, v.connected_at, v.updated_at
		FROM vendor_tokens v JOIN users u ON u.subject = v.subject ORDER BY u.email, v.vendor`)
}

func (s *SQLite) connections(ctx context.Context, q string, args ...any) ([]Connection, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Connection{}
	for rows.Next() {
		var (
			c              Connection
			scopes         string
			connected, upd dbTime
		)
		if err := rows.Scan(&c.Subject, &c.Email, &c.SlackUser, &c.Vendor, &scopes, &connected, &upd); err != nil {
			return nil, err
		}
		c.Scopes, c.ConnectedAt, c.UpdatedAt = splitScopes(scopes), connected.t, upd.t
		out = append(out, c)
	}
	return out, rows.Err()
}

// GetOAuthClient reads the broker's client at a vendor.
func (s *SQLite) GetOAuthClient(ctx context.Context, vendor string) (OAuthClient, error) {
	var (
		c       OAuthClient
		reg     sql.NullString
		created dbTime
	)
	err := s.db.QueryRowContext(ctx, `SELECT vendor, client_id, client_secret_enc, registration_json, created_at
		FROM oauth_clients WHERE vendor = ?`, vendor).Scan(&c.Vendor, &c.ClientID, &c.SecretEnc, &reg, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return OAuthClient{}, ErrNotFound
	}
	if err != nil {
		return OAuthClient{}, err
	}
	if len(c.SecretEnc) == 0 {
		c.SecretEnc = nil
	}
	c.RegistrationJSON, c.CreatedAt = reg.String, created.t
	return c, nil
}

// PutOAuthClient inserts or replaces the client for a vendor.
func (s *SQLite) PutOAuthClient(ctx context.Context, c OAuthClient) error {
	created := c.CreatedAt
	if created.IsZero() {
		created = s.Now()
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO oauth_clients (vendor, client_id, client_secret_enc, registration_json, created_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (vendor) DO UPDATE SET client_id = excluded.client_id, client_secret_enc = excluded.client_secret_enc,
		  registration_json = excluded.registration_json, created_at = excluded.created_at`,
		c.Vendor, c.ClientID, nullBlob(c.SecretEnc), nullString(c.RegistrationJSON), fmtTime(created))
	return err
}

// DeleteOAuthClient removes a vendor's client if it is still clientID.
func (s *SQLite) DeleteOAuthClient(ctx context.Context, vendor, clientID string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM oauth_clients WHERE vendor = ? AND client_id = ?`, vendor, clientID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}
