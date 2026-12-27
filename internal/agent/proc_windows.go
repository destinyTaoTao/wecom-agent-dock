//go:build windows

package agent

import "golang.org/x/sys/windows"

// Codex on Windows uses the OS account's known folder even when a caller
// supplies a different USERPROFILE for its child process.
func systemProfile() string {
	dir, _ := windows.KnownFolderPath(windows.FOLDERID_Profile, 0)
	return dir
}
