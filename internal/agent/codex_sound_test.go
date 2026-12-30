package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/edit"
	"github.com/yetone/magpie/internal/filememo"
	"github.com/yetone/magpie/internal/gateway"
)

const soundBeside = "openai_base_url = \"http://127.0.0.1:3425/backend-api/codex\"\nmodel = \"gpt-5.5\"\n"

func TestCodexSoundOptIn(t *testing.T) {
	for _, config := range []string{soundBeside, voiceOlderConfig} {
		t.Run(strings.Split(config, " ")[0], func(t *testing.T) {
			t.Setenv("MAGPIE_ADDR", "")
			home, read := codexHome(t, voiceSignedIn, config)
			if CodexSoundOn() || gateway.LocalKeyMade() != "" {
				t.Fatal("made a key before opt-in")
			}
			a := codex(home)
			if err := a.Sync(); err != nil {
				t.Fatal(err)
			}
			before := read()
			if strings.Contains(before, codexSoundKey) {
				t.Fatal("opted in on Sync")
			}
			if err := SetCodexSound(true); err != nil {
				t.Fatal(err)
			}
			after := read()
			previous := CodexSoundKey()
			if previous == gateway.LocalKeyMade() {
				t.Fatal("gave Codex Apps a general gateway key")
			}
			if !CodexSoundOn() || strings.Contains(after, "mcp_servers") || !strings.Contains(after, "/"+CodexSoundKey()+"/agent/codex/backend-api") {
				t.Fatal("did not use native Apps")
			}
			if err := SetCodexSound(true); err != nil || read() != after {
				t.Fatalf("second opt-in changed config: %v", err)
			}
			if err := SetCodexSound(false); err != nil {
				t.Fatal(err)
			}
			if read() != before || CodexSoundOn() {
				t.Fatal("opt-out did not restore config")
			}
			if err := SetCodexSound(true); err != nil {
				t.Fatal(err)
			}
			if previous == CodexSoundKey() {
				t.Fatal("opt-in reused the previous secret")
			}
			if err := a.Disconnect(); err != nil {
				t.Fatal(err)
			}
			if CodexSoundOn() || strings.Contains(read(), codexSoundKey) {
				t.Fatal("left the Apps route after Disconnect")
			}
		})
	}
}

func TestCodexSoundUsersOwn(t *testing.T) {
	t.Setenv("MAGPIE_ADDR", "")
	h, read := codexHome(t, voiceSignedIn, soundBeside)
	if err := SetCodexSound(true); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(h, ".codex", "config.toml")
	if err := edit.SetTOMLTop(path, edit.KV{Path: codexSoundKey, Value: "https://example.org/backend-api"}); err != nil {
		t.Fatal(err)
	}
	was := read()
	if CodexSoundOn() {
		t.Fatal("a hand edit kept native routing active")
	}
	if err := SetCodexSound(true); err == nil {
		t.Fatal("overrode the user's address")
	}
	if err := SetCodexSound(false); err != nil {
		t.Fatal(err)
	}
	if read() != was {
		t.Fatal("changed the user's address")
	}
	if err := codex(h).Disconnect(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(read(), "https://example.org/backend-api") {
		t.Fatal("removed the user's address on disconnect")
	}
}

// A separate CLI can turn Sound off while the gateway is serving Apps.
// Even when a window holds its snapshot, neither file may vouch for an
// opt-in another process already removed.
func TestCodexSoundExternalChange(t *testing.T) {
	for _, file := range []string{"config", "stash"} {
		t.Run(file, func(t *testing.T) {
			t.Setenv("MAGPIE_ADDR", "")
			h, _ := codexHome(t, voiceSignedIn, soundBeside)
			if err := SetCodexSound(true); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(h, ".codex", "config.toml")
			if file == "stash" {
				path = stashPath()
			}
			// Only a settled file can be held by filememo.
			old := time.Now().Add(-time.Hour)
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatal(err)
			}
			defer filememo.Hold()()
			if !CodexSoundOn() {
				t.Fatal("missing opt-in")
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if CodexSoundOn() {
				t.Fatal("accepted a revoked Apps key")
			}
		})
	}
}

func TestCodexSoundPort(t *testing.T) {
	t.Setenv("MAGPIE_ADDR", "")
	h, read := codexHome(t, voiceSignedIn, soundBeside)
	if err := SetCodexSound(true); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MAGPIE_ADDR", "127.0.0.1:4236")
	if err := codex(h).Sync(); err != nil {
		t.Fatal(err)
	}
	if !CodexSoundOn() || !strings.Contains(read(), "127.0.0.1:4236/local-") {
		t.Fatal("did not follow the port")
	}
	if err := edit.DelTOMLTop(filepath.Join(h, ".codex", "config.toml"), codexSoundKey); err != nil {
		t.Fatal(err)
	}
	if err := codex(h).Sync(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(read(), codexSoundKey) {
		t.Fatal("restored a removed setting")
	}
}

func TestCodexSoundRefusals(t *testing.T) {
	for _, tc := range []struct{ name, addr, auth, config string }{
		{"remote", "192.0.2.3:3425", voiceSignedIn, soundBeside},
		{"no account", "", "", soundBeside},
		{"API key", "", "{\"OPENAI_API_KEY\":\"sk-test\"}", soundBeside},
		{"forced API", "", voiceSignedIn, "forced_login_method='api'\n" + soundBeside},
		{"user address", "", voiceSignedIn, "chatgpt_base_url='https://example.org'\n" + soundBeside},
		{"invalid TOML", "", voiceSignedIn, soundBeside + "[broken"},
		{"unconnected", "", voiceSignedIn, "model = 'gpt-5.5'\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MAGPIE_ADDR", tc.addr)
			_, read := codexHome(t, tc.auth, tc.config)
			before := read()
			if err := SetCodexSound(true); err == nil || CodexSoundOn() || read() != before {
				t.Fatal("expected an unchanged refusal")
			}
		})
	}
}

func TestCodexSoundFollowsHome(t *testing.T) {
	t.Setenv("MAGPIE_ADDR", "")
	h, read := codexHome(t, voiceSignedIn, soundBeside)
	dir := filepath.Join(h, "codex-alt")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for path, text := range map[string]string{"auth.json": voiceSignedIn, "config.toml": soundBeside} {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("CODEX_HOME", dir)
	if err := SetCodexSound(true); err != nil {
		t.Fatal(err)
	}
	if !CodexSoundOn() || strings.Contains(read(), codexSoundKey) {
		t.Fatal("did not stay in CODEX_HOME")
	}
}
