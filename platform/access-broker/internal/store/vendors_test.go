package store

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func withUser(t *testing.T, s *SQLite, subject, slackUser, email string) {
	t.Helper()
	if err := s.UpsertUser(context.Background(), User{Subject: subject, Issuer: "iss", Email: email, SlackTeam: "T1", SlackUser: slackUser}); err != nil {
		t.Fatal(err)
	}
}

func TestVendorTokens(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	s := open(t, filepath.Join(t.TempDir(), "b.db"), c)
	withUser(t, s, "sub-alice", "U1", "alice@acme.dev")
	withUser(t, s, "sub-bob", "U2", "bob@acme.dev")

	if _, err := s.GetVendorTokens(ctx, "sub-alice", "linear"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	// A connection for someone who never signed in is refused.
	if err := s.PutVendorTokens(ctx, VendorTokens{Subject: "nobody", Vendor: "linear", AccessEnc: []byte{1}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown subject: want ErrNotFound, got %v", err)
	}
	exp := c.Now().Add(time.Hour)
	if err := s.PutVendorTokens(ctx, VendorTokens{Subject: "sub-alice", Vendor: "linear", AccessEnc: []byte{1, 2}, RefreshEnc: []byte{3},
		Scopes: []string{"read"}, ExpiresAt: exp}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetVendorTokens(ctx, "sub-alice", "linear")
	if err != nil || !slices.Equal(got.AccessEnc, []byte{1, 2}) || !slices.Equal(got.RefreshEnc, []byte{3}) ||
		!slices.Equal(got.Scopes, []string{"read"}) || !got.ExpiresAt.Equal(exp) || !got.ConnectedAt.Equal(c.Now()) {
		t.Fatalf("got %+v, %v", got, err)
	}
	// A refresh keeps connected_at when the caller passes it through.
	connected := got.ConnectedAt
	c.Add(time.Hour)
	got.AccessEnc, got.RefreshEnc, got.ExpiresAt = []byte{4}, nil, time.Time{}
	if err := s.PutVendorTokens(ctx, got); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetVendorTokens(ctx, "sub-alice", "linear")
	if !got.ConnectedAt.Equal(connected) || !got.UpdatedAt.Equal(c.Now()) || got.RefreshEnc != nil || !got.ExpiresAt.IsZero() {
		t.Fatalf("after refresh %+v", got)
	}

	_ = s.PutVendorTokens(ctx, VendorTokens{Subject: "sub-alice", Vendor: "github", AccessEnc: []byte{9}, Scopes: []string{"repo", "read:org"}})
	_ = s.PutVendorTokens(ctx, VendorTokens{Subject: "sub-bob", Vendor: "linear", AccessEnc: []byte{8}, Scopes: []string{"read"}})
	conns, err := s.ListConnections(ctx, "sub-alice")
	if err != nil || len(conns) != 2 || conns[0].Vendor != "github" || conns[1].Vendor != "linear" ||
		!slices.Equal(conns[0].Scopes, []string{"repo", "read:org"}) {
		t.Fatalf("connections %+v, %v", conns, err)
	}
	all, err := s.AllConnections(ctx)
	if err != nil || len(all) != 3 || all[0].Email != "alice@acme.dev" || all[2].SlackUser != "U2" {
		t.Fatalf("all %+v, %v", all, err)
	}

	if ok, err := s.DeleteVendorTokens(ctx, "sub-alice", "linear"); !ok || err != nil {
		t.Fatalf("delete: %v %v", ok, err)
	}
	if ok, err := s.DeleteVendorTokens(ctx, "sub-alice", "linear"); ok || err != nil {
		t.Fatalf("second delete: %v %v", ok, err)
	}
	if n, err := s.DeleteAllVendorTokens(ctx, "sub-alice"); n != 1 || err != nil {
		t.Fatalf("delete all: %d %v", n, err)
	}
	// Bob's connection is untouched.
	if _, err := s.GetVendorTokens(ctx, "sub-bob", "linear"); err != nil {
		t.Fatal(err)
	}
}

func TestOAuthClient(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	path := filepath.Join(t.TempDir(), "b.db")
	s := open(t, path, c)
	if _, err := s.GetOAuthClient(ctx, "linear"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	if err := s.PutOAuthClient(ctx, OAuthClient{Vendor: "linear", ClientID: "c1", SecretEnc: []byte{1}, RegistrationJSON: `{"client_id":"c1"}`}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutOAuthClient(ctx, OAuthClient{Vendor: "linear", ClientID: "c2"}); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	s = open(t, path, c) // survives reopen; migrations are not reapplied
	got, err := s.GetOAuthClient(ctx, "linear")
	if err != nil || got.ClientID != "c2" || got.SecretEnc != nil || got.RegistrationJSON != "" || !got.CreatedAt.Equal(c.Now()) {
		t.Fatalf("got %+v, %v", got, err)
	}
	// Deleting a client that was already replaced leaves the new one.
	if gone, err := s.DeleteOAuthClient(ctx, "linear", "c1"); err != nil || gone {
		t.Fatalf("delete replaced client: %v, %v", gone, err)
	}
	if gone, err := s.DeleteOAuthClient(ctx, "linear", "c2"); err != nil || !gone {
		t.Fatalf("delete current client: %v, %v", gone, err)
	}
	if _, err := s.GetOAuthClient(ctx, "linear"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

// TestRebindDropsOldVendorTokens: rebinding a signed-out Slack person to a
// new subject (after an IdP reset) removes the old subject's connections,
// which belong to an account that no longer exists.
func TestRebindDropsOldVendorTokens(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "b.db"), &clock{t: time.Now()})
	withUser(t, s, "sub-old", "U1", "alice@acme.dev")
	if err := s.PutVendorTokens(ctx, VendorTokens{Subject: "sub-old", Vendor: "linear", AccessEnc: []byte{1}, Scopes: []string{"read"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertUser(ctx, User{Subject: "sub-new", Issuer: "iss", Email: "alice@acme.dev", SlackTeam: "T1", SlackUser: "U1", RefreshEnc: []byte{2}}); err != nil {
		t.Fatalf("rebind: %v", err)
	}
	if _, err := s.GetVendorTokens(ctx, "sub-old", "linear"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old connection: want ErrNotFound, got %v", err)
	}
}

// TestUpdateVendorTokensCompareAndSwap: a refresh's write lands only on the
// row version it read and never brings back a deleted connection.
func TestUpdateVendorTokensCompareAndSwap(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	s := open(t, filepath.Join(t.TempDir(), "b.db"), c)
	withUser(t, s, "sub-alice", "U1", "alice@acme.dev")
	if err := s.PutVendorTokens(ctx, VendorTokens{Subject: "sub-alice", Vendor: "linear", AccessEnc: []byte{1}, RefreshEnc: []byte{2}, Scopes: []string{"read"}}); err != nil {
		t.Fatal(err)
	}
	upd := VendorTokens{Subject: "sub-alice", Vendor: "linear", AccessEnc: []byte{3}, RefreshEnc: []byte{4}, Scopes: []string{"read"}}
	if ok, err := s.UpdateVendorTokens(ctx, upd, []byte{9}); ok || err != nil {
		t.Fatalf("stale version: %v, %v", ok, err)
	}
	if got, _ := s.GetVendorTokens(ctx, "sub-alice", "linear"); !slices.Equal(got.AccessEnc, []byte{1}) {
		t.Fatalf("stale write changed the row: %+v", got)
	}
	if ok, err := s.UpdateVendorTokens(ctx, upd, []byte{1}); !ok || err != nil {
		t.Fatalf("current version: %v, %v", ok, err)
	}
	if got, _ := s.GetVendorTokens(ctx, "sub-alice", "linear"); !slices.Equal(got.AccessEnc, []byte{3}) || !slices.Equal(got.RefreshEnc, []byte{4}) {
		t.Fatalf("after update: %+v", got)
	}
	if _, err := s.DeleteVendorTokens(ctx, "sub-alice", "linear"); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.UpdateVendorTokens(ctx, upd, []byte{3}); ok || err != nil {
		t.Fatalf("after delete: %v, %v", ok, err)
	}
	if _, err := s.GetVendorTokens(ctx, "sub-alice", "linear"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("update must not insert: %v", err)
	}
}
