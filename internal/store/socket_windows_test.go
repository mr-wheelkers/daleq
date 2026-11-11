//go:build windows

package store

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// The home gets a protected DACL for this user and SYSTEM only, whatever its parent allows, and what is in it
// (made before or after) inherits that.
func TestSecureHomeAppliesOwnerOnlyACL(t *testing.T) {
	parent := t.TempDir()
	// A parent open to everyone, like a data drive's root where Authenticated Users may modify.
	everyone, err := windows.CreateWellKnownSid(windows.WinWorldSid)
	if err != nil {
		t.Fatal(err)
	}
	open, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{AccessPermissions: windows.GENERIC_ALL,
		AccessMode: windows.GRANT_ACCESS, Inheritance: windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT,
		Trustee: windows.TRUSTEE{TrusteeForm: windows.TRUSTEE_IS_SID, TrusteeType: windows.TRUSTEE_IS_WELL_KNOWN_GROUP,
			TrusteeValue: windows.TrusteeValueFromSID(everyone)}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(parent, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, open, nil); err != nil {
		t.Fatal(err)
	}
	p := Paths{Root: filepath.Join(parent, "daleq")}
	if err := p.Ensure(); err != nil {
		t.Fatal(err)
	}
	before := filepath.Join(p.Jobs(), "early.json")
	if err := os.WriteFile(before, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if sids, _, _ := daclSIDs(before); !hasSID(sids, everyone) {
		t.Fatal("the test parent's open ACL was not inherited to begin with")
	}
	if err := p.SecureHome(); err != nil {
		t.Fatal(err)
	}
	me, _ := currentUser()
	system, _ := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if !ownerOnly(p.Root, me, system) {
		t.Fatal("the home's DACL is not protected and owner-only")
	}
	after := filepath.Join(p.JobDir("x"), "job.json")
	if err := WriteFileAtomic(after, []byte("{}")); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{before, after} {
		sids, _, err := daclSIDs(f)
		if err != nil {
			t.Fatal(err)
		}
		if hasSID(sids, everyone) || !hasSID(sids, me) {
			t.Fatalf("%s: allowed %v", f, sids)
		}
	}
	// Applying it again is a no-op and still passes.
	if err := p.SecureHome(); err != nil {
		t.Fatal(err)
	}
}

func TestCheckPrivateDirWindows(t *testing.T) {
	dir := t.TempDir()
	if err := checkPrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(dir, "file")
	os.WriteFile(f, nil, 0o600)
	if checkPrivateDir(f) == nil {
		t.Fatal("a file passed")
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err == nil {
		if checkPrivateDir(link) == nil {
			t.Fatal("a symlink passed")
		}
	}
}

func hasSID(sids []*windows.SID, s *windows.SID) bool {
	for _, x := range sids {
		if x.Equals(s) {
			return true
		}
	}
	return false
}
