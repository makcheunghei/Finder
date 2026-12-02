package state

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/gtsteffaniak/filebrowser/backend/internal/database/share"
	"github.com/gtsteffaniak/filebrowser/backend/internal/database/users"
)

func TestFinderAdminOrdinaryAndProtectedAccounts(t *testing.T) {
	setupCreateUserDefaultsTest(t)
	defaults := EffectiveUserDefaults()
	defaults.Account.Permissions.Admin = true
	SetEffectiveUserDefaultsForTest(t, defaults)
	reader, err := CreateFinderUser("reader", "password", []users.FrontendScope{})
	if err != nil {
		t.Fatal(err)
	}
	if reader.Permissions.Admin || len(reader.BackendScopes) != 0 {
		t.Fatalf("unexpected default privileges on reader")
	}
	admin := &users.User{FrontendUser: users.FrontendUser{Username: "second-admin", Permissions: users.Permissions{Admin: true}}}
	if err = CreateUser(admin, "password"); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]uint64{{reader.ID, reader.ID}, {admin.ID, reader.ID}} {
		if err = DeleteFinderUser(pair[0], pair[1]); !errors.Is(err, ErrFinderPermission) {
			t.Fatalf("delete target %d: %v", pair[0], err)
		}
		if _, err = UpdateFinderUserScopes(pair[0], pair[1], []users.FrontendScope{}); !errors.Is(err, ErrFinderPermission) {
			t.Fatalf("edit target %d: %v", pair[0], err)
		}
	}
}

func TestFinderAdminDeleteSerializesWithSessionAndKeyRegistration(t *testing.T) {
	setupCreateUserDefaultsTest(t)
	account, err := CreateFinderUser("session-owner", "password", []users.FrontendScope{})
	if err != nil {
		t.Fatal(err)
	}
	id := account.ID
	link := &share.Share{UserID: id, SourcePath: "/data/a"}
	link.Hash = "fixture-share"
	link.Path = "/"
	if err = CreateShare(link); err != nil {
		t.Fatal(err)
	}
	if _, err = GetShare(link.Hash); err != nil {
		t.Fatal(err)
	}
	if err = SetGroupMembers("team", []string{account.Username}); err != nil {
		t.Fatal(err)
	}
	if err = AddApiToken("old-key", id); err != nil {
		t.Fatal(err)
	}
	if err = RegisterSessionToken("old-session", id); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	var wait sync.WaitGroup
	for i := 0; i < 16; i++ {
		wait.Go(func() {
			<-start
			_ = RegisterSessionToken(fmt.Sprintf("session-%d", i), id)
			_ = AddApiToken(fmt.Sprintf("key-%d", i), id)
		})
	}
	close(start)
	if err = DeleteFinderUser(id, 0); err != nil {
		t.Fatal(err)
	}
	wait.Wait()
	if _, err = GetShare(link.Hash); err == nil {
		t.Fatal("deleted account still exposes its share")
	}
	if err = RegisterSessionToken("stale", id); err == nil {
		t.Fatal("a deleted owner registered a session")
	}
	if err = AddApiToken("stale-key", id); err == nil {
		t.Fatal("a deleted owner registered an API key")
	}
	if groups := GetUserGroups(account.Username); len(groups) != 0 {
		t.Fatalf("leftover groups: %v", groups)
	}
	if _, err = CreateFinderUser(account.Username, "new-password", []users.FrontendScope{}); err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{"key", "session"} {
		for i := 0; i < 16; i++ {
			if _, _, ok := HashedTokenOwner(fmt.Sprintf("%s-%d", prefix, i)); ok {
				t.Fatalf("retained %s-%d", prefix, i)
			}
		}
		if _, _, ok := HashedTokenOwner("old-" + prefix); ok {
			t.Fatalf("retained old %s", prefix)
		}
	}
	// Verify on-disk revocation as well as the in-memory registry.
	var count int
	if err = sqlDb.DB().QueryRow("SELECT count(*) FROM hashed_tokens WHERE user_id=?", fmt.Sprint(id)).Scan(&count); err != nil || count != 0 {
		t.Fatalf("durable mappings=%d err=%v", count, err)
	}
}

func TestFinderAdminCredentialCascadeOnPooledConnections(t *testing.T) {
	setupCreateUserDefaultsTest(t)
	u, err := CreateFinderUser("credential-owner", "password", []users.FrontendScope{})
	if err != nil {
		t.Fatal(err)
	}
	// Force the state store to open a second connection. A one-off PRAGMA
	// at startup leaves cascades disabled on that connection.
	held, err := sqlDb.DB().Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err = AddFinderCredential(u.ID, "native", "fixture", []byte{1}); err != nil {
		t.Fatal(err)
	}
	if err = DeleteFinderUser(u.ID, 0); err != nil {
		t.Fatal(err)
	}
	records, err := FinderCredentials(u.ID, "native")
	if err != nil || len(records) != 0 {
		t.Fatalf("remaining credentials=%d: %v", len(records), err)
	}
	if err = AddFinderCredential(u.ID, "native", "late-registration", []byte{1}); err == nil {
		t.Fatal("credential registered for deleted owner")
	}
}

func TestFinderCredentialSessionRechecksUpdatedAccount(t *testing.T) {
	setupCreateUserDefaultsTest(t)
	account, err := CreateFinderUser("biometric-owner", "password", []users.FrontendScope{})
	if err != nil {
		t.Fatal(err)
	}
	eligible := func(u *users.User) bool {
		return u.LoginMethod == users.LoginMethodPassword && !u.RequirePasswordChange
	}
	if err = RegisterSessionTokenIf("before-change", account.ID, eligible); err != nil {
		t.Fatal(err)
	}
	account.RequirePasswordChange = true
	if err = UpdateUser(account, "", "requirePasswordChange"); err != nil {
		t.Fatal(err)
	}
	if err = RegisterSessionTokenIf("after-change", account.ID, eligible); !errors.Is(err, ErrFinderPermission) {
		t.Fatalf("stale credential registration: %v", err)
	}
	if _, _, ok := HashedTokenOwner("after-change"); ok {
		t.Fatal("registered token for ineligible owner")
	}
}
