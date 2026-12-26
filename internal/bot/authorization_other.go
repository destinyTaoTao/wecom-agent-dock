//go:build !windows && !darwin

package bot

func authorizationDialog() (string, []string) { return "", nil }
