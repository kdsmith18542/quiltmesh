//go:build !windows

// Package securefile checks that private files are not group/world
// accessible. Unix uses mode bits; Windows checks the file DACL for broad
// principals (Everyone/Users/Authenticated Users/Anonymous/Interactive).
package securefile

import "os"

func Private(_ string, info os.FileInfo) bool {
	return info != nil && info.Mode().Perm()&0o077 == 0
}

// Restrict sets path to owner-only permissions.
func Restrict(path string) error {
	return os.Chmod(path, 0o600)
}
