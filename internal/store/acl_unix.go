//go:build !windows

package store

// restrictToOwner: on unix the modes daleq creates with (0700 directories, 0600 files) already do this.
func restrictToOwner(string) error { return nil }

func secureHome(string) error { return nil }
