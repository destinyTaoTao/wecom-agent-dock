// This test-only launcher points the installed Codex at a loopback fixture.
// It forwards the real adapter's arguments unchanged. Nothing in the
// production gateway accepts a model endpoint from a chat message.
package main

import (
	"net/url"
	"os"
	"os/exec"
	"strconv"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
)

var provider string

func main() {
	u, err := url.Parse(provider)
	if err != nil || u.Hostname() != "127.0.0.1" || u.Scheme != "http" || u.Port() == "" {
		os.Exit(2)
	}
	exe, prefix, err := agent.ResolveCommand("codex")
	if err != nil {
		os.Exit(2)
	}
	args := append(prefix, "-c", "model_provider=\"fixture\"",
		"-c", "model_providers.fixture.name=\"fixture\"",
		"-c", "model_providers.fixture.wire_api=\"responses\"",
		"-c", "model_providers.fixture.supports_websockets=false",
		"-c", "model_providers.fixture.base_url="+strconv.Quote(provider+"/v1"))
	cmd := exec.Command(exe, append(args, os.Args[1:]...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		os.Exit(1)
	}
}
