//go:build windows

package winpipe

import (
	"testing"

	"golang.org/x/sys/windows"
)

func TestExpandFileMask(t *testing.T) {
	if got, want := expandFileMask(windows.GENERIC_READ|windows.GENERIC_EXECUTE),
		uint32(windows.FILE_GENERIC_READ|windows.FILE_GENERIC_EXECUTE); got != want {
		t.Fatalf("expand RX = %#x, want %#x", got, want)
	}
	if got := expandFileMask(windows.GENERIC_ALL); got&fileAllAccess != fileAllAccess {
		t.Fatalf("expand ALL = %#x, missing fileAllAccess", got)
	}
}

func TestDACLAllowsFileAccessForAllApplicationPackages(t *testing.T) {
	allApps, err := windows.StringToSid(allApplicationPackagesSID)
	if err != nil {
		t.Fatal(err)
	}
	container, err := windows.StringToSid("S-1-15-2-999999-1-1-1-1-1-1-1")
	if err != nil {
		t.Fatal(err)
	}
	acl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{
		AccessPermissions: windows.GENERIC_READ | windows.GENERIC_EXECUTE,
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       windows.NO_INHERITANCE,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_WELL_KNOWN_GROUP,
			TrusteeValue: windows.TrusteeValueFromSID(allApps),
		},
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !daclAllowsFileAccess(acl, container, windows.GENERIC_READ|windows.GENERIC_EXECUTE) {
		t.Fatal("inherited RX for ALL APPLICATION PACKAGES was not recognized")
	}
	if daclAllowsFileAccess(acl, container, windows.GENERIC_ALL) {
		t.Fatal("RX for ALL APPLICATION PACKAGES granted GENERIC_ALL")
	}
}
