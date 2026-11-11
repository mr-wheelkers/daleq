//go:build windows

package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ShortSocketDir is a per-user directory for sockets. %TEMP% is per user on Windows.
func ShortSocketDir() string { return filepath.Join(os.TempDir(), "daleq") }

// checkPrivateDir checks that dir is a real directory (not a symlink or junction) owned by this user. Who else may
// open it is up to its DACL, which restrictToOwner sets.
func checkPrivateDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if d, ok := fi.Sys().(*syscall.Win32FileAttributeData); ok && d.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return errors.New("is a symlink or junction, not a directory")
	}
	if !fi.IsDir() {
		return errors.New("not a directory")
	}
	sd, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("cannot read its owner: %w", err)
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return errors.New("cannot read its owner")
	}
	if !ownedByMe(owner) {
		return fmt.Errorf("owned by %s, not by this user", owner)
	}
	return nil
}

// ownedByMe: the owner is this user, or the Administrators group when this user is an administrator (what an
// elevated process creates is owned by the group).
func ownedByMe(owner *windows.SID) bool {
	me, err := currentUser()
	if err != nil {
		return false
	}
	if owner.Equals(me) {
		return true
	}
	if !owner.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		return false
	}
	member, err := windows.GetCurrentProcessToken().IsMember(owner)
	return err == nil && member
}

func currentUser() (*windows.SID, error) {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	return u.User.Sid.Copy()
}

func secureHome(root string) error {
	if err := checkPrivateDir(root); err != nil {
		return err
	}
	if err := restrictToOwner(root); err != nil {
		return fmt.Errorf("restricting access to this user: %w", err)
	}
	return nil
}

// restrictToOwner gives dir a protected DACL that grants full control to this user and SYSTEM only, inherited by
// everything in it (SetNamedSecurityInfo carries it on to what is there already). Without it, a directory made
// under a parent open to others (a data drive where Authenticated Users may modify) is open to them too. It does
// nothing when the DACL is already so.
func restrictToOwner(dir string) error {
	me, err := currentUser()
	if err != nil {
		return err
	}
	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return err
	}
	if ownerOnly(dir, me, system) {
		return nil
	}
	entry := func(sid *windows.SID, typ windows.TRUSTEE_TYPE) windows.EXPLICIT_ACCESS {
		return windows.EXPLICIT_ACCESS{AccessPermissions: windows.GENERIC_ALL, AccessMode: windows.GRANT_ACCESS,
			Inheritance: windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT,
			Trustee:     windows.TRUSTEE{TrusteeForm: windows.TRUSTEE_IS_SID, TrusteeType: typ, TrusteeValue: windows.TrusteeValueFromSID(sid)}}
	}
	acl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{entry(me, windows.TRUSTEE_IS_USER),
		entry(system, windows.TRUSTEE_IS_WELL_KNOWN_GROUP)}, nil)
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
}

// ownerOnly reports whether dir's DACL is protected and allows no one but the given SIDs.
func ownerOnly(dir string, allowed ...*windows.SID) bool {
	sids, protected, err := daclSIDs(dir)
	if err != nil || !protected {
		return false
	}
	for _, s := range sids {
		ok := false
		for _, a := range allowed {
			ok = ok || s.Equals(a)
		}
		if !ok {
			return false
		}
	}
	return true
}

// daclSIDs lists who the allow entries of path's DACL are for, and whether the DACL is protected from inheritance.
func daclSIDs(path string) (sids []*windows.SID, protected bool, err error) {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return nil, false, err
	}
	ctl, _, err := sd.Control()
	if err != nil {
		return nil, false, err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return nil, false, err
	}
	if dacl == nil {
		return nil, false, errors.New("no DACL: open to everyone")
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return nil, false, err
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			continue
		}
		sids = append(sids, (*windows.SID)(unsafe.Pointer(&ace.SidStart)))
	}
	return sids, ctl&windows.SE_DACL_PROTECTED != 0, nil
}
