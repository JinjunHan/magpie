package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/agent"
	"github.com/yetone/magpie/internal/gateway"
)

func TestAccountsSound(t *testing.T) {
	codexSignedIn(t)
	t.Setenv("MAGPIE_ADDR", "")
	run := func(args ...string) (string, error) {
		return said(t, func() error { return accountsCmd(append([]string{"accounts", "sound"}, args...)) })
	}
	for _, args := range [][]string{nil, {"claude"}, {"codex", "yes"}, {"codex", "on", "more"}} {
		if _, err := run(args...); err == nil || !strings.Contains(err.Error(), "usage:") {
			t.Fatalf("accepted %v: %v", args, err)
		}
	}
	if out, err := run("codex"); err != nil || !strings.HasPrefix(out, "off") {
		t.Fatalf("before: %v %q", err, out)
	}
	if _, err := run("codex", "on"); err == nil {
		t.Fatal("turned on before connecting Codex")
	}
	path := filepath.Join(os.Getenv("HOME"), ".codex", "config.toml")
	config := "openai_base_url = \"" + gateway.URL() + "/backend-api/codex\"\n"
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"codex", "on"}, {"codex"}} {
		out, err := run(args...)
		if err != nil || !agent.CodexSoundOn() || !strings.HasPrefix(out, "on") || strings.Contains(out, "local-") {
			t.Fatalf("Sound did not turn on quietly: %v", err)
		}
	}
	if out, err := run("codex", "off"); err != nil || !strings.HasPrefix(out, "off") || agent.CodexSoundOn() {
		t.Fatalf("off: %v %q", err, out)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != config {
		t.Fatal("off changed the Codex config")
	}
}
