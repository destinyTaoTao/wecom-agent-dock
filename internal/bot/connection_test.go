package bot

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

func TestFirstSubscriptionStartsOneSharedPairingWindow(t *testing.T) {
	b, _, _ := newScenarioHarness(t, nil, func(cfg *config.Config) { cfg.Admins = nil })
	now := time.Now()
	var announced atomic.Int32
	b.pairNow = func() time.Time { return now }
	b.pairNotify = func(code string) {
		if len(code) != 6 || code != b.PairCode() {
			t.Error("unexpected pairing code")
		}
		announced.Add(1)
	}
	now = now.Add(time.Hour)
	b.onConnectionStatus("first", "reconnecting", errors.New("never-print-diagnostic"))
	if b.PairCode() != "" || announced.Load() != 0 || b.pairCode == "" {
		t.Fatal("pairing activated before subscription")
	}
	if got := b.handlePairCommand("person", b.pairCode); !strings.Contains(got, "尚未开启") || b.IsAdmin("person") {
		t.Fatal("accepted an inactive code")
	}
	var wg sync.WaitGroup
	for _, name := range []string{"second", "third"} {
		wg.Go(func() { b.onConnectionStatus(name, "connected", nil) })
	}
	wg.Wait()
	code := b.PairCode()
	if len(code) != 6 || announced.Load() != 1 || !b.pairExpiresAt.Equal(now.Add(pairCodeTTL)) {
		t.Fatal("expected a single 15 minute window")
	}
	raw, err := os.ReadFile(filepath.Join(b.cfg.DataDir, "status.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(raw), "订阅成功") != 2 || !strings.Contains(string(raw), "重连") || strings.Contains(string(raw), "never-print") || strings.Contains(string(raw), code) {
		t.Fatal("unsafe or incomplete status file")
	}
	now = now.Add(10 * time.Minute)
	b.onConnectionStatus("first", "connected", nil)
	now = now.Add(5 * time.Minute)
	if b.PairCode() != "" {
		t.Fatal("another subscription extended the window")
	}
	for i := 0; i < 2; i++ {
		if got := b.handlePairCommand("person", code); !strings.Contains(got, "已过期") || b.IsAdmin("person") {
			t.Fatal("expiry state was lost")
		}
		b.onConnectionStatus("second", "connected", nil)
	}
	if announced.Load() != 1 || b.PairCode() != "" {
		t.Fatal("expired pairing was reopened")
	}
}

func TestRedirectedPairAnnouncementGivesRecoveryStepsWithoutCode(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	writePairAnnouncement(w, "123456", time.Now(), false)
	writePairAnnouncement(w, "654321", time.Now(), true)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	got := string(raw)
	for _, secret := range []string{"123456", "654321", "/pair"} {
		if strings.Contains(got, secret) {
			t.Fatal("pairing command leaked to redirected output")
		}
	}
	for _, hint := range []string{"隐藏", "PowerShell", "start.cmd", "start.command", "bots"} {
		if strings.Count(got, hint) != 2 {
			t.Errorf("missing recovery hint %q for initial or rotated code", hint)
		}
	}
}

func TestConfiguredAdminNeverAnnouncesPairCode(t *testing.T) {
	b, _, _ := newScenarioHarness(t, nil)
	b.pairNotify = func(string) { t.Fatal("unexpected pairing prompt") }
	b.onConnectionStatus("main", "connected", nil)
	if b.PairCode() != "" || !strings.Contains(b.handlePairCommand("other", "unused"), "已有管理员") {
		t.Fatal("configured admin ignored")
	}
}
