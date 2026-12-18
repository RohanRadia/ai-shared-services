package bridge

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/proto/waWa6"
	wastore "go.mau.fi/whatsmeow/store"

	"github.com/example-org/ai-context-layer/internal/testutil"
)

// AC7: companion metadata (v2.1 section 3.2). MS-00 spike 7 has not recorded a
// better verified label, so these are the default proposal.
func TestAC7_CompanionMetadataIsADesktopWindowsAndNotContextLayer(t *testing.T) {
	versionBefore := wastore.GetWAVersion()
	webSubBefore := wastore.BaseClientPayload.WebInfo.WebSubPlatform
	applyCompanion()
	dp := wastore.DeviceProps
	if dp.GetOs() != "Windows" {
		t.Fatalf("OS name %q", dp.GetOs())
	}
	if v := dp.GetVersion(); v.GetPrimary() != 10 || v.GetSecondary() != 0 || v.GetTertiary() != 0 {
		t.Fatalf("OS version %v", v)
	}
	if dp.GetPlatformType() != waCompanionReg.DeviceProps_DESKTOP {
		t.Fatalf("platform type %v", dp.GetPlatformType())
	}
	if got := wastore.BaseClientPayload.GetUserAgent().GetLocaleCountryIso31661Alpha2(); got != "GB" {
		t.Fatalf("locale country %q", got)
	}
	// Not touched: the web version and the web sub-platform.
	if wastore.GetWAVersion() != versionBefore {
		t.Fatal("the WhatsApp web version was changed")
	}
	if wastore.BaseClientPayload.WebInfo.WebSubPlatform != webSubBefore || webSubBefore.String() != waWa6.ClientPayload_WebInfo_WEB_BROWSER.String() {
		t.Fatal("WebSubPlatform was changed")
	}
	// And the code says so: no SetWAVersion call and no "context-layer" name.
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		src := string(b)
		if strings.Contains(src, "SetWAVersion(") || strings.Contains(src, "WebSubPlatform =") {
			t.Errorf("%s changes the version or web sub-platform", f)
		}
		if strings.Contains(src, `SetOSInfo("context-layer"`) {
			t.Errorf("%s still presents the context-layer name", f)
		}
	}
}

// AC12: 2 s, 4 s, 8 s, ... capped at 15 minutes.
func TestAC12_ReconnectDelayIsExponentialAndCapped(t *testing.T) {
	want := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second, 64 * time.Second}
	for i, w := range want {
		if got := ReconnectDelay(i + 1); got != w {
			t.Errorf("ReconnectDelay(%d) = %v, want %v", i+1, got, w)
		}
	}
	for _, n := range []int{10, 11, 20, 1000} {
		if got := ReconnectDelay(n); got != 15*time.Minute {
			t.Errorf("ReconnectDelay(%d) = %v, want 15m", n, got)
		}
	}
	if ReconnectDelay(0) != 2*time.Second || ReconnectDelay(-3) != 2*time.Second {
		t.Error("a failure count below 1 is 2 s")
	}
	// The library adds n*2 s after the hook returns; hook + library = the schedule.
	for n := 1; n <= 12; n++ {
		if total := reconnectExtra(n) + time.Duration(n)*2*time.Second; total < ReconnectDelay(n) && ReconnectDelay(n) > time.Duration(n)*2*time.Second {
			t.Errorf("n=%d: hook plus library wait %v is shorter than %v", n, total, ReconnectDelay(n))
		}
	}
}

func TestAC12_HookStopsAndAlertsAfterTenFailuresAndResetsOnConnect(t *testing.T) {
	var slept []time.Duration
	sleep := func(_ context.Context, d time.Duration) bool { slept = append(slept, d); return true }
	r := &Runner{}
	failures := 0
	hook := r.reconnectHook(context.Background(), func() int { return failures }, sleep)
	for failures = 1; failures <= 9; failures++ {
		if !hook(errors.New("x")) {
			t.Fatalf("stopped at failure %d", failures)
		}
	}
	logs := testutil.CaptureLogs(t)
	failures = 10
	if hook(errors.New("x")) {
		t.Fatal("still reconnecting after 10 failures")
	}
	if !logs.Has(t, "whatsapp_reconnect_gave_up") {
		t.Fatalf("no alert: %s", logs)
	}
	// Reset on Connected: the library zeroes its count, and the backoff starts over.
	failures = 1
	slept = nil
	if !hook(errors.New("x")) {
		t.Fatal("did not reconnect after the count reset")
	}
	if len(slept) > 0 && slept[0] > 2*time.Second {
		t.Fatalf("first wait after a reset is %v", slept[0])
	}
	// A context that ends is not a reason to keep going.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h2 := (&Runner{}).reconnectHook(ctx, func() int { return 8 }, sleepCtxBool)
	if h2(errors.New("x")) {
		t.Fatal("reconnected after shutdown")
	}
}

func TestAC12_ClientHooksAreInstalledForTheWorkerAndNotForPairing(t *testing.T) {
	var attached *whatsmeow.Client
	r := &Runner{Attach: func(c *whatsmeow.Client) { attached = c }}
	c := &whatsmeow.Client{}
	r.installClientHooks(context.Background(), c)
	if c.AutoReconnectHook == nil || attached != c {
		t.Fatal("hook or attach missing")
	}
	b, err := os.ReadFile("run.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if !strings.Contains(src, "client.EnableAutoReconnect = true") || !strings.Contains(src, "if !r.Pair {\n\t\tr.installClientHooks") {
		t.Fatal("EnableAutoReconnect is gone, or the hook is installed for a pairing run")
	}
}

// AC2: the library does not auto-reconnect through a temporary ban (or a 409): its
// connect-failure handler calls expectDisconnect for every reason except the
// three it retries. A library upgrade that changes that fails here, and then our
// noReconnect flag (set on the event) is the only guard, which is not enough.
func TestAC2_LibraryDoesNotReconnectThroughATemporaryBan(t *testing.T) {
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "go.mau.fi/whatsmeow").Output()
	if err != nil {
		t.Skipf("module directory unavailable: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(strings.TrimSpace(string(out)), "connectionevents.go"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	i := strings.Index(src, "func (cli *Client) handleConnectFailure(")
	if i < 0 {
		t.Fatal("handleConnectFailure not found")
	}
	body := src[i:]
	sw := body[strings.Index(body, "switch {"):strings.Index(body, "if reason == 403")]
	def := sw[strings.Index(sw, "default:"):strings.Index(sw, "case reason ==")]
	if !strings.Contains(def, "cli.expectDisconnect()") || !strings.Contains(def, "willAutoReconnect = false") {
		t.Fatalf("the default branch no longer expects a disconnect:\n%s", def)
	}
	cases := 0
	for _, line := range strings.Split(sw, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "case ") {
			cases++
			if strings.Contains(line, "TempBanned") || strings.Contains(line, "BadUserAgent") || strings.Contains(line, "ClientOutdated") {
				t.Fatalf("the library now auto-reconnects on: %s", line)
			}
		}
	}
	if cases != 2 {
		t.Fatalf("the set of auto-reconnect reasons changed (%d cases): review before upgrading", cases)
	}
	// Stream-level conflicts: replaced and device_removed both expect a disconnect.
	if !strings.Contains(src, "conflictType == \"replaced\"") {
		t.Fatal("stream replaced handling moved")
	}
}
