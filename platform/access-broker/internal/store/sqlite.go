package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure Go driver: CGO_ENABLED=0 and a static image
)

//go:embed migrations/*.sql
var migrations embed.FS

// timeLayout is fixed-width UTC, so stored times compare correctly as text.
const timeLayout = "2006-01-02T15:04:05.000000000Z"

// SQLite implements Store on one SQLite file in WAL mode.
type SQLite struct {
	db *sql.DB
	// Now is the clock used for state expiry; tests replace it.
	Now func() time.Time
}

var _ Store = (*SQLite)(nil)

// OpenSQLite opens (creating if needed) the database at path and applies
// any embedded migrations it has not applied yet.
func OpenSQLite(ctx context.Context, path string) (*SQLite, error) {
	q := url.Values{}
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_pragma", "temp_store(MEMORY)") // the root filesystem is read-only
	db, err := sql.Open("sqlite", "file:"+path+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	// One connection: writes are serialised in Go rather than retried on
	// SQLITE_BUSY. The broker writes a few rows per sign-in.
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	s := &SQLite{db: db, Now: time.Now}
	if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the database.
func (s *SQLite) Close() error { return s.db.Close() }

func (s *SQLite) migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version TEXT PRIMARY KEY, applied_at TIMESTAMP NOT NULL)`); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	names, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)
	for _, name := range names {
		version := strings.TrimSuffix(strings.TrimPrefix(name, "migrations/"), ".sql")
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, version).Scan(&n); err != nil {
			return fmt.Errorf("migrate %s: %w", version, err)
		}
		if n > 0 {
			continue
		}
		body, err := migrations.ReadFile(name)
		if err != nil {
			return err
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, string(body)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migrate %s: %w", version, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
			version, fmtTime(s.Now())); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migrate %s: %w", version, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("migrate %s: %w", version, err)
		}
	}
	return nil
}

// UpsertUser binds a subject to a Slack person, refusing if either is bound
// to someone else. A Slack person bound to another subject that holds no
// refresh token (signed out, refused or expired, as after an IdP reset
// that gave the account a new subject) is rebound: the old row goes.
func (s *SQLite) UpsertUser(ctx context.Context, u User) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var (
		bound      string
		boundToken []byte
	)
	err = tx.QueryRowContext(ctx, `SELECT subject, refresh_token_enc FROM users WHERE slack_team = ? AND slack_user = ?`,
		u.SlackTeam, u.SlackUser).Scan(&bound, &boundToken)
	switch {
	case err == nil && bound != u.Subject && len(boundToken) > 0:
		return ErrSlackUserBound
	case err == nil && bound != u.Subject:
		if err := s.unbindLocked(ctx, tx, bound); err != nil {
			return err
		}
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return err
	}
	var team, user string
	err = tx.QueryRowContext(ctx, `SELECT slack_team, slack_user FROM users WHERE subject = ?`, u.Subject).Scan(&team, &user)
	switch {
	case err == nil && (team != u.SlackTeam || user != u.SlackUser):
		return ErrSubjectBound
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return err
	}

	now := s.Now()
	signedIn := u.SignedInAt
	if signedIn.IsZero() {
		signedIn = now
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO users
		(subject, issuer, email, slack_team, slack_user, refresh_token_enc, refresh_expires_at, signed_in_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (subject) DO UPDATE SET
		  issuer = excluded.issuer, email = excluded.email,
		  refresh_token_enc = excluded.refresh_token_enc, refresh_expires_at = excluded.refresh_expires_at,
		  signed_in_at = excluded.signed_in_at, updated_at = excluded.updated_at`,
		u.Subject, u.Issuer, u.Email, u.SlackTeam, u.SlackUser, nullBlob(u.RefreshEnc),
		nullTime(u.RefreshExpiresAt), fmtTime(signedIn), fmtTime(now))
	if err != nil {
		if isUnique(err) {
			return ErrSlackUserBound
		}
		return err
	}
	return tx.Commit()
}

// unbindLocked deletes a signed-out subject's row inside tx, with its
// vendor connections (step 3), so its Slack person can be bound to another
// subject.
func (s *SQLite) unbindLocked(ctx context.Context, tx *sql.Tx, subject string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM vendor_tokens WHERE subject = ?`, subject); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM users WHERE subject = ?`, subject)
	return err
}

const userCols = `subject, issuer, email, slack_team, slack_user, refresh_token_enc, refresh_expires_at, signed_in_at, updated_at`

func scanUser(row *sql.Row) (User, error) {
	var (
		u                          User
		refreshExp, signed, update dbTime
	)
	err := row.Scan(&u.Subject, &u.Issuer, &u.Email, &u.SlackTeam, &u.SlackUser, &u.RefreshEnc, &refreshExp, &signed, &update)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}
	u.RefreshExpiresAt, u.SignedInAt, u.UpdatedAt = refreshExp.t, signed.t, update.t
	if len(u.RefreshEnc) == 0 {
		u.RefreshEnc = nil
	}
	return u, nil
}

// UserBySlack finds the person bound to a Slack user.
func (s *SQLite) UserBySlack(ctx context.Context, team, user string) (User, error) {
	return scanUser(s.db.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE slack_team = ? AND slack_user = ?`, team, user))
}

// UserBySubject finds a person by IdP subject.
func (s *SQLite) UserBySubject(ctx context.Context, subject string) (User, error) {
	return scanUser(s.db.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE subject = ?`, subject))
}

// SetRefresh stores a new sealed refresh token if the stored one is still
// old. It reports whether a row changed.
func (s *SQLite) SetRefresh(ctx context.Context, subject string, old, enc []byte, expiresAt time.Time) (bool, error) {
	if len(old) == 0 {
		return false, errors.New("store: SetRefresh needs the refresh token it replaces")
	}
	return s.changed(ctx, `UPDATE users SET refresh_token_enc = ?, refresh_expires_at = ?, updated_at = ?
		WHERE subject = ? AND refresh_token_enc = ?`,
		nullBlob(enc), nullTime(expiresAt), fmtTime(s.Now()), subject, old)
}

// ClearRefresh removes the refresh token only. A sign-out also clears its
// expiry; an expiry records when it happened. With old set, only a row that
// still holds old is cleared.
func (s *SQLite) ClearRefresh(ctx context.Context, subject string, old []byte, why ClearReason) (bool, error) {
	var exp any // NULL: signed out
	if why == ClearExpired {
		exp = fmtTime(s.Now())
	}
	q := `UPDATE users SET refresh_token_enc = NULL, refresh_expires_at = ?, updated_at = ? WHERE subject = ?`
	if len(old) == 0 {
		if err := s.updateOne(ctx, q, exp, fmtTime(s.Now()), subject); err != nil {
			return false, err
		}
		return true, nil
	}
	return s.changed(ctx, q+` AND refresh_token_enc = ?`, exp, fmtTime(s.Now()), subject, old)
}

// changed runs an UPDATE and reports whether it changed a row.
func (s *SQLite) changed(ctx context.Context, q string, args ...any) (bool, error) {
	res, err := s.db.ExecContext(ctx, q, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (s *SQLite) updateOne(ctx context.Context, q string, args ...any) error {
	res, err := s.db.ExecContext(ctx, q, args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// PutState saves a new link state.
func (s *SQLite) PutState(ctx context.Context, st State) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO states
		(id, kind, slack_team, slack_user, slack_email, subject, vendor, ref, pkce_verifier, nonce, expires_at, used_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL)`,
		st.ID, st.Kind, st.SlackTeam, st.SlackUser, nullString(st.SlackEmail), nullString(st.Subject),
		nullString(st.Vendor), nullString(st.Ref), st.PKCEVerifier, nullString(st.Nonce), fmtTime(st.ExpiresAt))
	return err
}

const stateCols = `id, kind, slack_team, slack_user, slack_email, subject, vendor, ref, pkce_verifier, nonce, expires_at, used_at`

func scanState(row interface{ Scan(...any) error }) (State, error) {
	var (
		st                                State
		email, subject, vendor, ref, nonc sql.NullString
		exp, used                         dbTime
	)
	err := row.Scan(&st.ID, &st.Kind, &st.SlackTeam, &st.SlackUser, &email, &subject, &vendor, &ref,
		&st.PKCEVerifier, &nonc, &exp, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return State{}, ErrNotFound
	}
	if err != nil {
		return State{}, err
	}
	st.SlackEmail, st.Subject, st.Vendor, st.Ref, st.Nonce = email.String, subject.String, vendor.String, ref.String, nonc.String
	st.ExpiresAt, st.UsedAt = exp.t, used.t
	return st, nil
}

// GetState reads a state without consuming it.
func (s *SQLite) GetState(ctx context.Context, id string) (State, error) {
	return scanState(s.db.QueryRowContext(ctx, `SELECT `+stateCols+` FROM states WHERE id = ?`, id))
}

// ConsumeState marks a state used in one UPDATE and returns it. When nothing
// was updated it reports why: not found, used, or expired.
func (s *SQLite) ConsumeState(ctx context.Context, id string) (State, error) {
	now := fmtTime(s.Now())
	st, err := scanState(s.db.QueryRowContext(ctx, `UPDATE states SET used_at = ?
		WHERE id = ? AND used_at IS NULL AND expires_at > ?
		RETURNING `+stateCols, now, id, now))
	if !errors.Is(err, ErrNotFound) {
		return st, err
	}
	old, err := s.GetState(ctx, id)
	switch {
	case err != nil:
		return State{}, err
	case !old.UsedAt.IsZero():
		return State{}, ErrStateUsed
	default:
		return State{}, ErrStateExpired
	}
}

// PurgeStates deletes states that expired before the given time.
func (s *SQLite) PurgeStates(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM states WHERE expires_at < ?`, fmtTime(before))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// Audit appends one entry.
func (s *SQLite) Audit(ctx context.Context, e AuditEntry) error {
	at := e.At
	if at.IsZero() {
		at = s.Now()
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO audit (at, subject, slack_user, action, vendor, detail) VALUES (?, ?, ?, ?, ?, ?)`,
		fmtTime(at), nullString(e.Subject), nullString(e.SlackUser), e.Action, nullString(e.Vendor), nullString(e.Detail))
	return err
}

func fmtTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return fmtTime(t)
}

func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullBlob(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return b
}

func isUnique(err error) bool { return strings.Contains(err.Error(), "UNIQUE constraint failed") }

// dbTime scans a stored time whether the driver hands back text or a
// time.Time (it parses columns declared TIMESTAMP), and NULL as zero.
type dbTime struct{ t time.Time }

func (d *dbTime) Scan(v any) error {
	switch x := v.(type) {
	case nil:
		d.t = time.Time{}
	case time.Time:
		d.t = x.UTC()
	case string:
		return d.parse(x)
	case []byte:
		return d.parse(string(x))
	default:
		return fmt.Errorf("store: cannot scan %T as time", v)
	}
	return nil
}

func (d *dbTime) parse(s string) error {
	for _, layout := range []string{timeLayout, time.RFC3339Nano, "2006-01-02 15:04:05.999999999-07:00"} {
		if t, err := time.Parse(layout, s); err == nil {
			d.t = t.UTC()
			return nil
		}
	}
	return fmt.Errorf("store: bad time %q", s)
}
