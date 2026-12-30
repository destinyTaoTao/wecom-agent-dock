// Command scripts builds the distribution from a fresh, allow-listed tree.
// Run from the source root with CGO_ENABLED=0 go run ./scripts.
package main

import (
	"bytes"
	"crypto/sha256"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/buildinfo"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"

	"gopkg.in/yaml.v3"
)

const project = "wecom-agent-dock"

type platform struct{ os, arch, ext string }

var (
	common = []string{
		"README.md", "docs/GETTING_STARTED.md", "config.example.yaml",
		"docs/assets/cover.webp", "docs/assets/wecom-setup.svg", "docs/assets/conversation.svg", "docs/assets/architecture.svg", "docs/assets/context.svg",
	}
	windowsFiles = []string{"start.cmd", "setup.cmd", "stop.cmd", "autostart.cmd", "manage.cmd", "scripts/manage.ps1", "scripts/run.ps1", "scripts/instance-lib.ps1", "scripts/start.cmd", "scripts/stop.cmd", "scripts/stop.ps1", "scripts/install-autostart.ps1"}
	unixFiles    = []string{"start.command", "setup.command", "stop.command", "autostart.command", "manage.command", "scripts/run.sh", "scripts/stop.sh", "scripts/install-autostart.sh"}
	targets      = []platform{
		{"windows", "amd64", ".zip"}, {"darwin", "arm64", ".tar.gz"}, {"darwin", "amd64", ".tar.gz"},
	}
)

func main() {
	out := flag.String("out", "dist", "parent directory for the release")
	flag.Parse()
	if err := release(*out); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func release(parent string) error {
	name := project + "-" + buildinfo.Version
	dest, err := filepath.Abs(filepath.Join(parent, name))
	if err != nil {
		return err
	}
	if _, err = os.Lstat(dest); !os.IsNotExist(err) {
		return fmt.Errorf("use an empty output directory, destination already exists or is inaccessible: %s", dest)
	}
	if err = os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(filepath.Dir(dest), ".pack-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	src := filepath.Join(staging, "src")
	publish := filepath.Join(staging, "publish")
	if err = os.Mkdir(publish, 0755); err != nil {
		return err
	}
	files, err := copySources(src)
	if err != nil {
		return err
	}
	run := func(t platform, args ...string) (string, error) {
		cmd := exec.Command("go", args...)
		cmd.Dir = src
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOWORK=off", "GOFLAGS=", "GOOS="+t.os, "GOARCH="+t.arch,
			"WECOM_AGENT_DOCK_HOST_SMOKE=0", "WECOM_AGENT_DOCK_NATIVE_SMOKE=0", "WECOM_AGENT_DOCK_LIVE_SMOKE=0", "WECOM_AGENT_DOCK_LOOPBACK_SMOKE=0")
		data, e := cmd.CombinedOutput()
		if e != nil {
			return "", fmt.Errorf("go %s for %s/%s failed: %s", args[0], t.os, t.arch, data)
		}
		return string(data), nil
	}

	// Collect the union first. The order of targets must not affect the
	// dependency notices in any platform or source archive.
	deps := map[string]string{}
	for _, t := range targets {
		info, e := run(t, "list", "-mod=readonly", "-deps", "-f", "{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}}|{{.Dir}}{{end}}{{end}}", "./cmd/wecom-agent-dock")
		if e != nil {
			return e
		}
		for _, line := range strings.Split(info, "\n") {
			if id, dir, ok := strings.Cut(strings.TrimSpace(line), "|"); ok {
				deps[id] = dir
			}
		}

	}
	if err = writeNotices(src, deps); err != nil {
		return err
	}
	// Exercise the exact public tree on the build host. A successful local
	// checkout test cannot catch missing files in the package allowlist.
	host := platform{os: runtime.GOOS, arch: runtime.GOARCH}
	for _, args := range [][]string{{"vet", "-mod=readonly", "./..."}, {"test", "-mod=readonly", "-count=1", "./..."}} {
		if _, err := run(host, args...); err != nil {
			return err
		}
		fmt.Printf("Public source go %s passed (%s/%s)\n", args[0], host.os, host.arch)
	}
	var assets []string
	for _, t := range targets {
		binary := "wecom-agent-dock"
		extra := unixFiles
		if t.os == "windows" {
			binary += ".exe"
			extra = windowsFiles
		}
		// The archive is closed before the next target replaces the binary.
		binPath := filepath.Join(src, binary)
		if _, e := run(t, "build", "-mod=readonly", "-trimpath", "-buildvcs=false", "-o", binPath, "./cmd/wecom-agent-dock"); e != nil {
			return e
		}
		asset := name + "-" + t.os + "-" + t.arch + t.ext
		list := slices.Concat(common, extra, []string{binary, "THIRD_PARTY_NOTICES.txt"})
		for _, legal := range []string{"LICENSE", "NOTICE"} {
			if slices.Contains(files, legal) {
				list = append(list, legal)
			}
		}
		if e := archive(filepath.Join(publish, asset), src, list); e != nil {
			return e
		}
		assets = append(assets, asset)
	}
	asset := name + "-source.zip"
	if err = archive(filepath.Join(publish, asset), src, append(files, "THIRD_PARTY_NOTICES.txt")); err != nil {
		return err
	}
	assets = append(assets, asset)
	slices.Sort(assets)
	var sums strings.Builder
	for _, asset := range assets {
		raw, e := os.ReadFile(filepath.Join(publish, asset))
		if e != nil {
			return e
		}
		fmt.Fprintf(&sums, "%x  %s\n", sha256.Sum256(raw), asset)
	}
	if err = os.WriteFile(filepath.Join(publish, "SHA256SUMS.txt"), []byte(sums.String()), 0644); err != nil {
		return err
	}
	if err = os.Rename(publish, dest); err != nil {
		return err
	}
	fmt.Println("Release", dest)
	return nil
}

// Collect code only from known packages. No arbitrary recursion, hidden files,
// local overlays, generated binaries, private docs, configuration or symlinks.
func copySources(dst string) ([]string, error) {
	files := slices.Concat(common, windowsFiles, unixFiles, []string{
		".gitignore", ".gitattributes", "go.mod", "go.sum", "scripts/build.sh", "scripts/build.ps1", "scripts/package.ps1",
	})
	for _, legal := range []string{"LICENSE", "NOTICE"} {
		if _, err := os.Lstat(legal); err == nil {
			files = append(files, legal)
		} else if !os.IsNotExist(err) {
			return nil, err
		}
	}
	for _, dir := range []string{"scripts", "cmd/wecom-agent-dock", "internal/agent", "internal/bot", "internal/bot/testdata/loopback", "internal/buildinfo", "internal/config", "internal/manageddir", "internal/observability", "internal/scheduler", "internal/sessionkey", "internal/store", "internal/subprocess", "internal/testcli", "internal/wecom", "internal/workspace"} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			n := entry.Name()
			if strings.HasSuffix(n, ".go") && strings.Trim(strings.TrimSuffix(n, ".go"), "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_") == "" && !strings.HasPrefix(n, "_") {
				files = append(files, dir+"/"+n)
			}
		}
	}
	for _, rel := range files {
		if err := copyPublicFile(rel, dst); err != nil {
			return nil, err
		}
	}
	if err := checkPublicTemplate(filepath.Join(dst, "config.example.yaml")); err != nil {
		return nil, err
	}
	return files, nil
}

// Decode without expanding the developer's environment. Public defaults must
// never bind real accounts, repositories, endpoints, secrets or privileges.
func checkPublicTemplate(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	var got config.Config
	if dec.Decode(&got) != nil || dec.Decode(&yaml.Node{}) != io.EOF {
		return fmt.Errorf("config.example.yaml must contain one valid configuration with known fields")
	}
	// Compare every field. New private options cannot silently bypass a list
	// of checks written for a previous release. YAML normalizes nil vs empty maps.
	want := config.DefaultConfig()
	want.DataDir = "~/.wecom-agent-dock"
	want.AdminDisplayName = "项目负责人"
	want.Bots = []config.BotConfig{{Name: "dev-assistant", BotID: "${WECOM_BOT_ID}", BotSecret: "${WECOM_BOT_SECRET}", WSURL: config.DefaultWSURL}}
	a, err := yaml.Marshal(got)
	if err != nil {
		return err
	}
	b, err := yaml.Marshal(want)
	if err != nil {
		return err
	}
	if !bytes.Equal(a, b) {
		return fmt.Errorf("config.example.yaml must contain only public defaults and credential placeholders")
	}
	return nil
}

func copyPublicFile(rel, dst string) error {
	if !filepath.IsLocal(rel) {
		return fmt.Errorf("unsafe source path %q", rel)
	}
	for p := filepath.FromSlash(rel); p != "."; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() && !info.IsDir() {
			return fmt.Errorf("non-regular source path %q", rel)
		}
	}
	raw, err := os.ReadFile(rel)
	if err != nil {
		return err
	}
	path := filepath.Join(dst, rel)
	if err = os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0644)
}

func writeNotices(src string, deps map[string]string) error {
	var notice bytes.Buffer
	goLicense, err := os.ReadFile(filepath.Join(runtime.GOROOT(), "LICENSE"))
	if err != nil {
		return err
	}
	fmt.Fprintln(&notice, "Go standard library")
	notice.Write(goLicense)
	var ids []string
	for id := range deps {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		dir := deps[id]
		entries, e := os.ReadDir(dir)
		if e != nil {
			return e
		}
		found := false
		for _, entry := range entries {
			if !entry.Type().IsRegular() {
				continue
			}
			upper := strings.ToUpper(entry.Name())
			if !strings.HasPrefix(upper, "LICENSE") && !strings.HasPrefix(upper, "COPYING") && !strings.HasPrefix(upper, "COPYRIGHT") && !strings.HasPrefix(upper, "NOTICE") {
				continue
			}
			raw, e := os.ReadFile(filepath.Join(dir, entry.Name()))
			if e != nil {
				return e
			}
			fmt.Fprintf(&notice, "\n%s %s\n", id, entry.Name())
			notice.Write(raw)
			found = true
		}
		if !found {
			return fmt.Errorf("no third-party notice for %s", id)
		}
	}
	return os.WriteFile(filepath.Join(src, "THIRD_PARTY_NOTICES.txt"), notice.Bytes(), 0644)
}
