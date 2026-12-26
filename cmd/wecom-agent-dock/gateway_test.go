package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// Exercise the packaged command, both guarded CLI calls and the actual stream
// via loopback only. No model, user config, directory or WeCom account required.
func TestGatewayMemberAccess(t *testing.T) {
	testGatewayVisibility(t, false)
}

func TestGatewayTrustedQAAndCredentialFile(t *testing.T) {
	testGatewayVisibility(t, true)
}

func testGatewayVisibility(t *testing.T, rawQA bool) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "wecom-agent-dock.exe")
	if err := exec.Command("go", "build", "-trimpath", "-o", binary, ".").Run(); err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(dir, "fixture.go")
	if err := os.WriteFile(fixture, []byte(`package main
import ("fmt";"os";"io")
func main(){
    if os.Args[1]=="contact" && os.Args[2]=="users" && os.Args[3]=="search" && os.Args[4]=="--json" {
        fmt.Println("{\"users\":[{\"userid\":\"other\",\"position\":\"开发\"},{\"userid\":\"test\",\"position\":\"测试\"},{\"userid\":\"engineer\",\"position\":\"开发\"}]}")
        return
    }
    if os.Args[1]!="-p"{os.Exit(1)}
    io.Copy(io.Discard,os.Stdin)
    fmt.Println("{\"type\":\"result\",\"is_error\":false,\"session_id\":\"fixture-id\",\"result\":\"case 13800000001 fixture-bot synthetic-test-only token=fake-credentials-for-check\"}")
}`), 0600); err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(dir, "fixture.exe")
	if err := exec.Command("go", "build", "-o", cli, fixture).Run(); err != nil {
		t.Fatal(err)
	}
	ready := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := websocket.Upgrader{}
		if c, err := u.Upgrade(w, r, nil); err == nil {
			ready <- c
		}
	}))
	defer srv.Close()
	cfg := map[string]any{
		"data_dir": filepath.Join(dir, "data"), "project_root": dir, "admins": []string{"owner"}, "group_mode": "trusted", "default_agent": "claude",
		"access":        map[string]any{"wecom_cli": cli, "positions": map[string]string{"开发": "dev", "测试": "qa"}, "raw_roles": []string{"admin", "dev"}},
		"bots":          []any{map[string]string{"name": "synthetic", "ws_url": "ws" + strings.TrimPrefix(srv.URL, "http"), "bot_id": "fixture-bot", "bot_secret": "synthetic-test-only"}},
		"agents":        map[string]any{"claude": map[string]string{"binary": cli}},
		"concurrency":   map[string]int{"max_warm_sessions": 0, "merge_window_ms": 0},
		"observability": map[string]string{"health_addr": "off"},
	}
	qaWant := "138****0001"
	if rawQA {
		qaWant = "13800000001"
		cfg["access"].(map[string]any)["raw_roles"] = []string{"admin", "dev", "qa"}
		bot := cfg["bots"].([]any)[0].(map[string]string)
		delete(bot, "bot_id")
		delete(bot, "bot_secret")
		bot["credentials_file"] = "private.yaml"
		if err := os.WriteFile(filepath.Join(dir, "private.yaml"), []byte("bot_id: fixture-bot\nbot_secret: synthetic-test-only\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(dir, "fixture.yaml")
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, raw, 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "run", "-config", file)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "USERPROFILE="+dir, "HOME="+dir)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	var ws *websocket.Conn
	select {
	case ws = <-ready:
	case <-time.After(10 * time.Second):
		t.Fatal("local gateway failed to subscribe")
	}
	defer ws.Close()
	type frame struct {
		Cmd     string
		Headers map[string]string
		Body    struct {
			Stream struct {
				Content string
				Finish  bool
			}
		}
	}
	read := func() frame {
		t.Helper()
		var f frame
		_ = ws.SetReadDeadline(time.Now().Add(12 * time.Second))
		if err := ws.ReadJSON(&f); err != nil {
			t.Fatal(err)
		}
		if err := ws.WriteJSON(map[string]any{"headers": f.Headers, "errcode": 0, "errmsg": "ok"}); err != nil {
			t.Fatal(err)
		}
		return f
	}
	if read().Cmd != "aibot_subscribe" {
		t.Fatal("missing subscription")
	}
	for i, tc := range []struct{ user, kind, text, want string }{
		{"owner", "group", "/init", "开启"},
		{"owner", "group", "查询订单", "13800000001"},
		{"engineer", "group", "/whoami", "企微通讯录"},
		{"engineer", "group", "查询订单", "13800000001"},
		{"test", "group", "/whoami", "测试"},
		{"test", "group", "查询订单", qaWant},
		{"test", "group", "/last", qaWant},
		{"test", "group", "/off", "管理员"},
		{"unknown", "group", "查询订单", "138****0001"},
		{"owner", "single", "/member unknown dev", "后备角色"},
		{"unknown", "group", "查询订单", "13800000001"},
		{"owner", "single", "/member unknown clear", "后备角色"},
		{"unknown", "group", "/last", "138****0001"},
		{"owner", "group", "/auth", "仅管理员可在私聊"},
		{"owner", "single", "/auth contact", "通讯录查询正常"},
	} {
		chat := "test-room"
		if tc.kind == "single" {
			chat = tc.user
		}
		id := fmt.Sprintf("req-%d", i)
		body := map[string]any{"msgid": id, "aibotid": "fixture-bot", "chatid": chat, "chattype": tc.kind, "create_time": time.Now().Unix(), "from": map[string]string{"userid": tc.user}, "msgtype": "text", "text": map[string]string{"content": tc.text}}
		if err := ws.WriteJSON(map[string]any{"cmd": "aibot_msg_callback", "headers": map[string]string{"req_id": id}, "body": body}); err != nil {
			t.Fatal(err)
		}
		for {
			out := read()
			if out.Cmd != "aibot_respond_msg" {
				continue
			}
			s := out.Body.Stream
			if strings.Contains(s.Content, "fixture-bot") || strings.Contains(s.Content, "synthetic-test-only") || strings.Contains(s.Content, "fake-credentials-for-check") || (tc.want == "138****0001" && strings.Contains(s.Content, "13800000001")) {
				t.Fatalf("unexpected raw data step %d", i)
			}
			if !s.Finish {
				continue
			}
			if out.Headers["req_id"] != id || !strings.Contains(s.Content, tc.want) {
				t.Fatalf("step %d mismatch: %q", i, s.Content)
			}
			break
		}
	}
}
