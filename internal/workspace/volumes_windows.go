//go:build windows

package workspace

import "golang.org/x/sys/windows"

func fixedVolumes() []string {
	mask, err := windows.GetLogicalDrives()
	if err != nil {
		return nil
	}
	var out []string
	for i := 0; i < 26; i++ {
		if mask&(1<<i) == 0 {
			continue
		}
		root := string(rune('A'+i)) + ":\\"
		ptr, err := windows.UTF16PtrFromString(root)
		if err == nil && windows.GetDriveType(ptr) == windows.DRIVE_FIXED {
			out = append(out, root)
		}
	}
	return out
}
