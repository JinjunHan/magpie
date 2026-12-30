package agent

// Codex connects its own Apps at chatgpt_base_url + /ps/mcp, separately
// from openai_base_url (codex-rs/codex-mcp/src/mcp/mod.rs). The setting
// also moves other ChatGPT requests, so it takes an explicit opt-in even
// when Codex's turns already go through magpie. No mcp_servers entry.

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/yetone/magpie/internal/appdir"
	"github.com/yetone/magpie/internal/edit"
	"github.com/yetone/magpie/internal/filememo"
	"github.com/yetone/magpie/internal/gateway"
	"github.com/yetone/magpie/internal/provider"
)

const (
	codexSoundKey  = "chatgpt_base_url"
	codexSoundMark = "codex.sound" + wiredAt
)

func codexSoundURL(gw, key string) string {
	if !loopbackAuthority(gw) || !gateway.LocalKeySegment(key) {
		return ""
	}
	return gateway.CodexAppsURL(gw, key)
}

// Codex can show the complete Apps URL in mcpServerStatus/list. Give
// this connection a fresh, narrowly scoped local secret on each opt-in,
// never the general local key that would authorize model calls too.
func soundKeyAt(address string) string {
	u, err := url.Parse(address)
	if err != nil {
		return ""
	}
	key, _, _ := strings.Cut(strings.TrimPrefix(u.Path, "/"), "/")
	if address == "" || address != codexSoundURL(u.Scheme+"://"+u.Host, key) {
		return ""
	}
	return key
}

// CodexSoundKey is the key while Codex still has the exact address
// magpie wrote for this gateway. A hand edit ends its authority too.
func CodexSoundKey() string {
	// Opt-out can come from a different process while a window holds
	// a snapshot. ReadNow for both, even then: this authorizes a call.
	m, err := stashReadChecked(filememo.ReadNow[map[string]string])
	was := m[codexSoundMark]
	if err != nil || !codexSoundAt(was) {
		return ""
	}
	doc, err := codexTopOf(filepath.Join(appdir.CodexHome(), "config.toml"))
	if err != nil || doc.ChatGPTBaseURL != was {
		return ""
	}
	return soundKeyAt(was)
}

func CodexSoundOn() bool { return CodexSoundKey() != "" }

// SetCodexSound changes this computer's Codex only. Use the agent's
// ordinary once/stash transaction to avoid losing a concurrent edit.
func SetCodexSound(on bool) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	at := here(home)
	dir := at.codexHome()
	if on {
		if !loopbackAuthority(at.gw()) {
			return errors.New("Codex Sound needs a gateway on loopback")
		}
		if provider.SwitchOnly("codex") {
			return errors.New("Codex Sound needs account routing, which switch-only turns off")
		}
		if signed, _ := codexChatGPTKnown(dir); !signed {
			return errors.New("sign Codex in to ChatGPT before enabling Sound")
		}
		if !codex(home).Routed() {
			return errors.New("connect Codex to magpie before enabling Sound")
		}
	}
	return at.once(func(at place, files []string) error {
		path := files[0]
		was, err := at.stashLoadChecked()
		if err != nil {
			return err
		}
		cur, set := edit.GetTOMLTop(path, codexSoundKey)
		if on && set && (cur == "" || cur != was[codexSoundMark]) {
			return errors.New("Codex already has a chatgpt_base_url of its own; magpie left it in place")
		}
		if !on {
			return codexSoundSync(at, path, false)
		}
		key := soundKeyAt(cur)
		if key == "" {
			var buf [24]byte
			if _, err := rand.Read(buf[:]); err != nil {
				return err
			}
			key = "local-" + hex.EncodeToString(buf[:])
		}
		want := codexSoundURL(at.gw(), key)
		if want == "" {
			return errors.New("could not prepare a local address for Codex Sound")
		}
		return codexManagedURL(at, path, codexSoundKey, codexSoundMark, want)
	}, filepath.Join(dir, "config.toml"))
}

// Follow changes of port only while the marked value is still there.
// A URL removed by the user must stay removed through Sync and reconnect.
func codexSoundSync(at place, path string, connected bool) error {
	if at.spell != nil || at.id != "" {
		return nil
	}
	was := at.stashShared()[codexSoundMark]
	if was == "" {
		return nil
	}
	cur, _ := edit.GetTOMLTop(path, codexSoundKey)
	if cur != was {
		at.forgetValues(map[string]string{codexSoundMark: was})
		return nil
	}
	if !connected || !loopbackAuthority(at.gw()) || provider.SwitchOnly("codex") {
		if err := edit.DelTOMLTop(path, codexSoundKey); err != nil {
			return err
		}
		at.forgetValues(map[string]string{codexSoundMark: was})
		return nil
	}
	want := codexSoundURL(at.gw(), soundKeyAt(was))
	if want == "" {
		return errors.New("could not read the local key for Codex Sound")
	}
	return codexManagedURL(at, path, codexSoundKey, codexSoundMark, want)
}

// Only the exact local path this adapter writes is recognized
// if its stash is gone and the user asks to take leftovers out.
func codexSoundAt(u string) bool {
	return u != "" && u == codexSoundURL(gateway.URL(), soundKeyAt(u))
}
