package bot

import (
	"slices"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

func TestEnvironmentScopesAndNumberedGaps(t *testing.T) {
	c := config.DefaultConfig()
	c.ReadOnlyMCP = map[string]config.ReadOnlyServer{
		"blue":  {Scopes: []string{"blue", "开发环境", "dev"}},
		"green": {Scopes: []string{"green", "预发布"}},
		"one":   {Scopes: []string{"sit1"}},
		"ten":   {Scopes: []string{"sit10", "测试10"}},
	}
	if environmentKey(c, "DEv") != "blue" || environmentKey(c, "开发环境") != "blue" || environmentKey(c, "unconfigured") != "" {
		t.Fatal("wrong alias")
	}
	if environmentKey(config.DefaultConfig(), "dev") != "" {
		t.Fatal("an installation-specific alias survived")
	}
	for text, want := range map[string]string{"查 SIT10": "sit10", "查 测试10": "sit10", "查 sit-14": "sit14", "visit10": "", "blue 和 green": "", "预发布": "green"} {
		if got := detectSingleEnvironment(c, text); got != want {
			t.Errorf("env(%s) = %s, expected %s", text, got, want)
		}
	}
	for _, tc := range []struct {
		q                string
		servers, missing []string
	}{
		{"查开发环境", []string{"blue"}, nil},
		{"查测试10", []string{"ten"}, nil},
		{"查 SIT-14", nil, []string{"SIT14"}},
		{"和 预发布 对比", []string{"blue", "green"}, nil},
		{"顺便比较 预发布 订单 A 和 green 订单 B", []string{"green"}, nil},
		{"只比较 green 订单状态", []string{"green"}, nil},
	} {
		r := selectRouteWithEnvCaps(c, "sit1", "sit10", tc.q, turnRoute{Servers: []string{"blue"}}, "", false, true)
		if !slices.Equal(r.ScopedServers, tc.servers) || !slices.Equal(r.MissingEnvs, tc.missing) {
			t.Errorf("%s selected %v missing %v", tc.q, r.ScopedServers, r.MissingEnvs)
		}
	}
}

func TestEnvironmentCommandUsesConfiguredAlias(t *testing.T) {
	b, _, tr := newScenarioHarness(t, nil, func(c *config.Config) {
		c.ReadOnlyMCP = map[string]config.ReadOnlyServer{"blue": {Scopes: []string{"blue", "预发布"}}}
	})
	sendMsg(b, tr, "g", "group", "admin1", "init", "/init", "")
	sendMsg(b, tr, "g", "group", "admin1", "env", "/env 预发布", "")
	g, err := b.store.GetGroup("g")
	if err != nil || g == nil || g.DefaultEnv != "blue" {
		t.Fatal("group alias was not persisted")
	}
}

func TestGroupFallbackIgnoresRoleAndBranchAliases(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ReadOnlyMCP = map[string]config.ReadOnlyServer{"blue": {Scopes: []string{"sit6", "dev"}}, "green": {Scopes: []string{"sit3"}}}
	for context, want := range map[string]string{
		"- 环境说明：SIT3\n- 默认视角：研发（dev）": "sit3",
		"- 绑定项目：dev\n- 默认视角：研发（dev）":  "",
		"环境：SIT6\n背景：上次在 SIT3 联调":     "sit6",
		"联调 SIT6 和 SIT3":              "",
		"预期本轮使用 SIT3":                 "sit3",
	} {
		if got := groupEnvironmentHint(cfg, context, "dev"); got != want {
			t.Errorf("context %q: got %q want %q", context, got, want)
		}
	}
}
