package hub

import "testing"

// TestHostPermissionServesCacheWithoutGrantRecheck proves the permission cache
// short-circuits the grant lookup: after the first allowed call, revoking the
// grant row directly (without clearing the cache) keeps returning allowed until
// the window expires or a handler clears the cache. This is the property that
// keeps per-keystroke terminal input off the database.
func TestHostPermissionServesCacheWithoutGrantRecheck(t *testing.T) {
	hub := newAPITestHub(t, Config{})
	if status, body := hub.setup(); status != 201 {
		t.Fatalf("setup: %d %s", status, body)
	}
	owner, _ := hub.store.UserByUsername("owner")
	hostID, err := hub.store.CreateHost(owner.ID, "cache-host", make([]byte, 32), "linux", "amd64", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	member, err := hub.store.CreateUserWithRole("cache-host-user",
		"$argon2id$v=19$m=1024,t=1,p=1$c2FsdHNhbHQ$aGFzaGhhc2hoYXNoaGFzaA", "", "member")
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.store.SetHostGrant(hostID, member.ID, "terminal_input"); err != nil {
		t.Fatal(err)
	}
	if !hub.server.hostPermission(member, hostID, "terminal_input") {
		t.Fatal("granted permission was refused")
	}
	if err := hub.store.DeleteHostGrant(hostID, member.ID); err != nil {
		t.Fatal(err)
	}
	if !hub.server.hostPermission(member, hostID, "terminal_input") {
		t.Fatal("cached permission was not reused without a grant lookup")
	}
	hub.server.clearPermissionCache()
	if hub.server.hostPermission(member, hostID, "terminal_input") {
		t.Fatal("revoked grant was still allowed after the cache was cleared")
	}
	// A revoked host must be refused even while a stale positive cache entry
	// could otherwise exist: the host is read on every cache miss.
	if err := hub.store.RevokeHostByID(hostID); err != nil {
		t.Fatal(err)
	}
	if hub.server.hostPermission(member, hostID, "view") {
		t.Fatal("revoked host was still allowed")
	}
}
