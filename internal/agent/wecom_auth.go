package agent

import (
	"regexp"
	"strings"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

// Keep this restricted to failing CLI tool results, never prompts, model text,
// successful document content, or unpaired tool IDs.
var wecomService = regexp.MustCompile(`(?i)(?:^|[\s'"\\/])wecom-cli(?:\.(?:cmd|exe|ps1))?['"]?\s+(calendar|chat|contact|disk|doc|mail|media|message|meeting|sheet|smartpage|smartsheet|todo|slide)\s+`)

func cliService(tool string, input any) string {
	switch strings.ToLower(tool) {
	case "bash", "powershell", "pwsh", "shell", "command_execution":
	default:
		return ""
	}
	if obj, ok := input.(map[string]any); ok {
		input = obj["command"]
	}
	cmd, _ := input.(string)
	if m := wecomService.FindStringSubmatch(cmd); m != nil {
		return strings.ToLower(m[1])
	}
	return ""
}

func (r *TurnResult) recordCLIError(service string, output any) {
	if service == "" {
		return
	}
	if blocks, ok := output.([]any); ok {
		for _, block := range blocks {
			if b, ok := block.(map[string]any); ok && b["type"] == "text" {
				if text, ok := b["text"].(string); ok {
					r.recordCLIError(service, text)
				}
			}
		}
		return
	}
	text, _ := output.(string)
	if len(text) > 64<<10 || !strings.Contains(text, "help_message") {
		return
	}
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, "Exit code ") {
		_, text, _ = strings.Cut(text, "\n")
	}
	if a := wecom.ParseCLIAuthorization(text); a != nil {
		if r.Grants == nil {
			r.Grants = make(map[string]*wecom.CLIAuthorization)
		}
		r.Grants[service] = a
	}
}

// A denied tool call proves the CLI did receive the request, even if it
// failed before producing a preview or final answer. Do not replay it.
func (r *TurnResult) hasGrants() bool {
	return r != nil && len(r.Grants) != 0
}
