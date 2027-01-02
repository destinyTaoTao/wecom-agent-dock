package bot

import (
	"slices"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

func TestNativeTargetsDoNotSubstituteAnEarlierEnvironment(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.GroupMode = "native"
	for _, tc := range []struct {
		text, group string
		want        []string
	}{
		{"群里默认是 SIT6，只查 SIT2 的订单", "sit6", []string{"sit2"}},
		{"只在二套核实，SIT6 数据不适用", "sit6", []string{"sit2"}},
		{"对比 SIT2 与第六套", "", []string{"sit2", "sit6"}},
		{"只查 SIT2 和 SIT6 的日志", "sit5", []string{"sit2", "sit6"}},
		{"查 SIT2，不要查 SIT6", "sit6", []string{"sit2"}},
		{"从 SIT6 切回默认环境", "sit3", []string{"sit3"}},
		{"从 SIT6 切换到 SIT2 查订单", "sit6", []string{"sit2"}},
		{"分别查 SIT2 和 SIT6", "sit5", []string{"sit2", "sit6"}},
		{"不用默认环境，继续查刚才的单", "sit2", []string{"sit6"}},
		{"别查 SIT6，改查二套的流水", "sit6", []string{"sit2"}},
		{"查二套优惠券发放记录", "sit6", []string{"sit2"}},
		{"查二套活动", "sit6", []string{"sit2"}},
		{"帮我查下 2 套活动库的这条记录", "sit6", []string{"sit2"}},
		{"看下二套 sample_orders 里有没有这条", "sit6", []string{"sit2"}},
		{"排除 SIT6，查 SIT2", "sit6", []string{"sit2"}},
		{"排除掉 SIT6，查二套活动", "sit6", []string{"sit2"}},
		{"查二套活动，排除六套", "sit6", []string{"sit2"}},
		{"排除 SIT6", "sit6", []string{}},
		{"排除默认环境，查二套活动", "sit6", []string{"sit2"}},
		{"排除 SIT6 和 SIT3，查 SIT2", "sit6", []string{"sit2"}},
		{"查开发环境这条记录", "sit3", []string{}},
		{"二套发券失败，帮忙查下", "sit6", []string{"sit2"}},
		{"只看 SIT2abc 的变更", "sit5", []string{"sit6"}},
		{"切回默认环境", "sit-12", []string{"sit12"}},
		{"切回默认环境", "staging", []string{"staging"}},
		{"切回默认环境", "", nil},
		{"再看一套方案", "sit2", []string{"sit6"}},
		{"对比 2 套活动方案", "sit2", []string{"sit6"}},
		{"给我一套活动配置", "sit2", []string{"sit6"}},
		{"查 1 套餐", "sit2", []string{"sit6"}},
	} {
		got := nativeTargets(cfg, tc.text, tc.group, []string{"sit6"})
		if !slices.Equal(got, tc.want) || (got == nil) != (tc.want == nil) {
			t.Errorf("%q: got %#v, want %#v", tc.text, got, tc.want)
		}
	}
}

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

func TestNumberedEnvironmentPhrases(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ReadOnlyMCP = map[string]config.ReadOnlyServer{
		"one":    {Scopes: []string{"sit1"}},
		"five":   {Scopes: []string{"sit5"}},
		"six":    {Scopes: []string{"sit6", "dev"}},
		"custom": {Scopes: []string{"custom", "三套"}},
	}
	for _, tc := range []struct {
		q                string
		servers, missing []string
	}{
		{"帮我查五套的日志", []string{"five"}, nil},
		{"换到 5 套看一下", []string{"five"}, nil},
		{"查第 5 套环境，dev 分支", []string{"five"}, nil},
		{"请排查分支 dev 在一套里的表现", []string{"one"}, nil},
		{"对比一套和五套的订单", []string{"five", "one"}, nil},
		{"和五套做对比", []string{"five", "six"}, nil},
		{"四套查一下", nil, []string{"SIT4"}},
		{"查五套 Redis", []string{"five"}, nil},
		{"请查 5 套 example-api 的日志", []string{"five"}, nil},
		{"只查第11套", nil, []string{"SIT11"}},
		{"五套，比较订单 A 和订单 B", []string{"five"}, nil},
		{"查三套的日志", []string{"custom"}, nil},
		{"再看 dev 上的订单", []string{"six"}, nil},
	} {
		r := selectRouteWithEnvCaps(cfg, "sit1", "", tc.q, turnRoute{Servers: []string{"six"}}, "", true, true)
		if !slices.Equal(r.ScopedServers, tc.servers) || !slices.Equal(r.MissingEnvs, tc.missing) {
			t.Errorf("%s: got %v missing %v", tc.q, r.ScopedServers, r.MissingEnvs)
		}
	}
	for _, q := range []string{"查套餐1套券", "这两套环境", "另一套环境", "一个订单有5套", "给一套配置", "整理 2 套方案", "一套房", "查 1 套餐", "5套装", "dev 分支", "分支：dev", "rev5套日志", "一共五套服务"} {
		if got := detectSingleEnvironment(cfg, q); got != "" {
			t.Errorf("%s unexpectedly routed to %q", q, got)
		}
	}
	for label, want := range map[string]string{"第5套": "sit5", "一套": "sit1", "4套": "sit4", "三套": "custom"} {
		if environmentKey(cfg, label) != want || groupEnvironmentHint(cfg, "环境："+label, "") != want {
			t.Errorf("lost alias %q", label)
		}
	}
	cfg.ReadOnlyMCP = map[string]config.ReadOnlyServer{"other": {Scopes: []string{"blue"}}}
	if environmentKey(cfg, "五套") != "" || detectSingleEnvironment(cfg, "查五套") != "" {
		t.Error("invented numbered targets for unnumbered deployment")
	}
}
