package workspace

import (
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/manageddir"
)

// ProjectOrigin is optional display metadata for a local index. Read only a
// regular .git/config. Never run Git, resolve a gitdir file or follow includes.
func ProjectOrigin(roots []string, repo string) string {
	var dir *os.Root
	for _, root := range roots {
		if withinDir(root, repo) && regularDir(root) {
			// Reject a redirect in any component since the directory scan.
			dir, _ = manageddir.Open(root, filepath.Join(repo, ".git"), false)
			break
		}
	}
	if dir == nil {
		return ""
	}
	defer dir.Close()
	const limit = 64 << 10
	info, err := dir.Lstat("config")
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return ""
	}
	file, err := dir.Open("config")
	if err != nil {
		return ""
	}
	defer file.Close()
	if current, err := file.Stat(); err != nil || !os.SameFile(info, current) {
		return ""
	}
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || len(raw) > limit {
		return ""
	}
	var origin string
	inOrigin := false
	for line := range strings.SplitSeq(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasSuffix(line, "\\") {
			return "" // unsupported continuation
		}
		if strings.HasPrefix(line, "[") {
			inOrigin = originHeader.MatchString(line)
			continue
		}
		if !inOrigin {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(key), "url") {
			continue
		}
		if origin != "" {
			return "" // multiple fetch URLs are ambiguous
		}
		origin = strings.TrimSpace(value)
		if len(origin) >= 2 && origin[0] == '"' && origin[len(origin)-1] == '"' {
			origin = origin[1 : len(origin)-1]
		}
		if origin == "" {
			return ""
		}
	}
	return SafeProjectOrigin(origin)
}

var (
	originHeader = regexp.MustCompile(`^\[(?i:remote)\s+"origin"\s*\]$`)
	originName   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
	originSecret = regexp.MustCompile(`(?i)(^|[./_-])(token|secret|password|passwd|bearer|oauth2?|api[_-]?key|github_pat|gh[porsau]|glpat|sk|private[_-]?key)([./_-]|$)|[a-z0-9]{32,}`)
)

// SafeProjectOrigin rebuilds a display URL from a small allowlist. It is
// never a fetch target. Omit local paths, helpers, opaque and encoded paths.
func SafeProjectOrigin(raw string) string {
	if raw == "" || len(raw) > 4096 || strings.ContainsAny(raw, "\r\n\t \\") {
		return ""
	}
	// Git also accepts user@host:group/repo.git. Do not keep the user.
	if !strings.Contains(raw, "://") {
		user, hostPath, ok := strings.Cut(raw, "@")
		host, path, colon := strings.Cut(hostPath, ":")
		if !ok || !colon || !originName.MatchString(user) || !originName.MatchString(host) {
			return ""
		}
		raw = "ssh://" + host + "/" + path
	}
	u, err := url.Parse(raw)
	if err != nil || !originName.MatchString(u.Hostname()) || strings.HasSuffix(u.Host, ":") ||
		u.RawPath != "" || u.Path == "" || !strings.HasPrefix(u.Path, "/") {
		return ""
	}
	switch u.Scheme {
	case "https", "http", "ssh", "git":
	default:
		return ""
	}
	if port := u.Port(); port != "" {
		if p, err := strconv.ParseUint(port, 10, 16); err != nil || p == 0 {
			return ""
		}
	}
	for part := range strings.SplitSeq(u.Path[1:], "/") {
		if !originName.MatchString(part) {
			return ""
		}
	}
	if len(u.Host)+len(u.Path) > 512 || originSecret.MatchString(u.Host+u.Path) {
		return ""
	}
	return u.Scheme + "://" + u.Host + u.Path
}
