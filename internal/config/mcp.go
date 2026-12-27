package config

import (
	"regexp"
	"strings"
)

// Deny obvious mutations even if a write-capable tool was accidentally listed.
// This guard only narrows an explicit allowlist. Names and MCP hints cannot
// establish read-only access to a service; use least-privilege credentials.
var (
	camelBoundary = regexp.MustCompile(`([a-z0-9])([A-Z])`)
	mutationName  = regexp.MustCompile(`(^|-)(write|overwrite|append|edit|create|delete|drop|remove|rename|update|insert|upsert|modify|mutate|truncate|deploy|publish|push|commit|rebase|merge|checkout|reset|patch|apply-patch|upload|send|grant|revoke|set|save|build|compile|install|uninstall|restart|kill|run-command|execute-command|shell|bash|powershell|exec|eval)(-|$)`)
	redisMutation = regexp.MustCompile(`(^|-)redis-(del|hdel|hset|mset|setex|setnx|lpush|rpush|lpop|rpop|sadd|srem|zadd|zrem|expire|unlink|incr|decr|flushall|flushdb|command|execute)(-|$)`)
)

func MCPToolName(name string) string {
	return strings.ToLower(strings.ReplaceAll(camelBoundary.ReplaceAllString(name, "$1-$2"), "_", "-"))
}

func UnsafeMCPTool(name string) bool {
	t := MCPToolName(name)
	// Read-only build metadata and commit history are legitimate queries.
	for _, op := range []string{"get-build", "list-build", "get-commit", "list-commit", "show-commit", "get-merge-request", "list-merge-request"} {
		t = strings.ReplaceAll(t, op, "read-resource")
	}
	return mutationName.MatchString(t) || redisMutation.MatchString(t)
}
