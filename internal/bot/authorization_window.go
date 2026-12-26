package bot

import (
	"bufio"
	"context"
	"encoding/base64"
	"io"
	"strings"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
)

func showAuthorization(ctx context.Context, png []byte, ready chan<- bool) {
	exe, args := authorizationDialog()
	if exe == "" {
		return
	}
	_, _ = agent.RunProcessStream(ctx, "wecom-auth", false, agent.ProcessSpec{
		Binary: exe, Restricted: true, Args: args,
		Stdin: base64.StdEncoding.EncodeToString(png),
	}, func(out io.Reader) (*agent.TurnResult, error) {
		line, err := bufio.NewReader(out).ReadString('\n')
		if err == nil && strings.TrimSpace(line) == "READY" {
			ready <- true
		}
		return &agent.TurnResult{Answer: "closed"}, err
	})
}
