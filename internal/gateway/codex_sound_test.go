package gateway

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/settings"
)

const soundTestKey = "local-0123456789abcdef0123456789abcdef0123456789abcdef"
const soundInit = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"codex","version":"0.180.0"}}}`
const soundReady = `{"jsonrpc":"2.0","method":"notifications/initialized"}`
const soundList = `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`
const soundMake = `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"sound.generate_audio","arguments":{"caption":{"description":"test"}}}}`
const soundPoll = `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"sound.get_audio_result","arguments":{"task_id":"task-test"}}}`

// The same sign-ins the Codex model tests use, with the plans discovery needs.
func soundLogins(t *testing.T, plan string, extras ...string) {
	oldOn := CodexSoundKey
	CodexSoundKey = func() string { return soundTestKey }
	t.Cleanup(func() { CodexSoundKey = oldOn })
	t.Helper()
	names := []string{"two@example.org", "three@example.org", "four@example.org"}
	codexSignedIn(t, names[:len(extras)]...)
	infinitaryNamed(t) // register the Codex agent as the app does
	claims := func(p string, auth map[string]any) {
		tok := auth["tokens"].(map[string]any)
		parts := strings.Split(tok["id_token"].(string), ".")
		b, _ := base64.RawURLEncoding.DecodeString(parts[1])
		var id map[string]any
		if err := json.Unmarshal(b, &id); err != nil {
			t.Fatal(err)
		}
		id["https://api.openai.com/auth"] = map[string]any{"chatgpt_plan_type": p, "chatgpt_account_id": tok["account_id"]}
		tok["id_token"] = "h." + base64.RawURLEncoding.EncodeToString(mustJSON(id)) + ".s"
	}
	path := filepath.Join(os.Getenv("HOME"), ".codex", "auth.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var a map[string]any
	if err = json.Unmarshal(b, &a); err != nil {
		t.Fatal(err)
	}
	claims(plan, a)
	if err = os.WriteFile(path, mustJSON(a), 0600); err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(filepath.Dir(provider.Path()), "logins.json")
	b, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved []map[string]any
	if err = json.Unmarshal(b, &saved); err != nil {
		t.Fatal(err)
	}
	for i, p := range extras {
		saved[i]["plan"] = p
		saved[i]["order"] = i + 2 // numeric in this test, not alphabetical
		claims(p, saved[i]["auth"].(map[string]any))
	}
	if err = os.WriteFile(path, mustJSON(saved), 0600); err != nil {
		t.Fatal(err)
	}
	provider.ForgetAccounts()
}

type soundVisit struct{ path, body, account, session string }

func soundUp(t *testing.T, respond func(http.ResponseWriter, *http.Request, soundVisit)) func() []soundVisit {
	t.Helper()
	var mu sync.Mutex
	var seen []soundVisit
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		v := soundVisit{r.URL.RequestURI(), string(body), r.Header.Get("Chatgpt-Account-Id"), r.Header.Get("Mcp-Session-Id")}
		mu.Lock()
		seen = append(seen, v)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		respond(w, r, v)
	}))
	t.Cleanup(up.Close)
	old := provider.CodexBase
	provider.CodexBase = up.URL + "/backend-api/codex"
	t.Cleanup(func() { provider.CodexBase = old })
	return func() []soundVisit { mu.Lock(); defer mu.Unlock(); return append([]soundVisit(nil), seen...) }
}

func soundRequest(h http.Handler, method, path, body, sid string, more ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://127.0.0.1:3425"+path, strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:40000"
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("X-OpenAI-Product-Sku", "codex")
	r.Header.Set("User-Agent", "codex_cli_rs/0.180.0")
	if sid != "" {
		r.Header.Set("Mcp-Session-Id", sid)
		r.Header.Set("Mcp-Protocol-Version", "2025-06-18")
	}
	for i := 0; i < len(more); i += 2 {
		r.Header.Set(more[i], more[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// The checked JSON envelope may have a different member order.
func soundMessageIs(got, want string) bool {
	var a, b any
	return json.Unmarshal([]byte(got), &a) == nil && json.Unmarshal([]byte(want), &b) == nil && reflect.DeepEqual(a, b)
}

func TestCodexSoundNative(t *testing.T) {
	soundLogins(t, "plus")
	seen := soundUp(t, func(w http.ResponseWriter, r *http.Request, v soundVisit) {
		if v.path != "/backend-api/ps/mcp" || v.account != "acct-1" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer h.") || r.Header.Get("X-OpenAI-Product-Sku") != "codex" {
			t.Errorf("wrong destination or sign-in %q %q", v.path, v.account)
		}
		if soundMessageIs(v.body, soundInit) {
			w.Header().Set("Mcp-Session-Id", "s1")
			io.WriteString(w, `{"id":1,"jsonrpc":"2.0","result":{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"test","version":"1"}}}`)
			return
		}
		if v.session != "s1" {
			t.Errorf("upstream session %q", v.session)
		}
		switch {
		case soundMessageIs(v.body, soundReady):
			w.WriteHeader(202)
		case soundMessageIs(v.body, soundList):
			io.WriteString(w, `{"id":2,"jsonrpc":"2.0","result":{"tools":[{"name":"sound.generate_audio","inputSchema":{"type":"object"}}]}}`)
		case soundMessageIs(v.body, soundMake):
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "event: message\ndata: "+`{"id":3,"jsonrpc":"2.0","result":{"content":[{"type":"text","text":"Task ID: task-test"}]}}`+"\n\n")
		case soundMessageIs(v.body, soundPoll):
			io.WriteString(w, `{"id":4,"jsonrpc":"2.0","result":{"content":[]}}`)
		default:
			t.Errorf("unexpected call: %s", v.body)
		}
	})
	h := nativeServe(t)
	path := "/" + soundTestKey + "/agent/codex/backend-api/ps/mcp"
	sid := ""
	for _, body := range []string{soundInit, soundReady, soundList, soundMake, soundPoll} {
		w := soundRequest(h, "POST", path, body, sid)
		if w.Code != 200 && w.Code != 202 {
			t.Fatalf("%s: %d %.160s", body, w.Code, w.Body.String())
		}
		if body == soundInit {
			sid = w.Header().Get("Mcp-Session-Id")
			if sid == "" {
				t.Fatal("no session")
			}
		}
		if body == soundMake && (!strings.Contains(w.Body.String(), "Task ID: task-test") || w.Header().Get("Content-Type") != "text/event-stream") {
			t.Fatal("lost event stream")
		}
	}
	if len(seen()) != 5 {
		t.Errorf("forwarded %d requests, want 5", len(seen()))
	}
}

func soundPath() string { return "/" + soundTestKey + "/agent/codex/backend-api/ps/mcp" }

// Codex 0.180 coalesces the tools/list of simultaneous threads unless
// initialize says the catalog is per connection. Each local session must
// run discovery to select an account and open that account's own session.
func TestCodexSoundPerConnection(t *testing.T) {
	soundLogins(t, "plus")
	const hello = `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18","capabilities":{"tools":{"listChanged":true},"experimental":{"other":{"value":1234567890123456789},"codex/tool-catalog-cache":{"cacheable":true}}}}}`
	soundUp(t, func(w http.ResponseWriter, r *http.Request, v soundVisit) {
		if r.Header.Get("Accept") == "text/event-stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, ": ping\n\ndata: "+hello+"\n\n")
			return
		}
		io.WriteString(w, hello)
	})
	h := nativeServe(t)
	for _, ct := range []string{"application/json", "text/event-stream"} {
		w := soundRequest(h, "POST", soundPath(), soundInit, "", "Accept", ct)
		b := w.Body.String()
		for _, want := range []string{`"cacheable":false`, `"value":1234567890123456789`, `"listChanged":true`} {
			if w.Code != 200 || !strings.Contains(b, want) {
				t.Errorf("%s: missing %s in %.280s", ct, want, b)
			}
		}
	}
}

func TestCodexSoundSharedAppNames(t *testing.T) {
	soundLogins(t, "free", "plus")
	soundUp(t, func(w http.ResponseWriter, r *http.Request, v soundVisit) {
		var m mcpMessage
		json.Unmarshal([]byte(v.body), &m)
		switch m.Method {
		case "initialize":
			io.WriteString(w, `{"id":1,"jsonrpc":"2.0","result":{"protocolVersion":"2025-06-18","capabilities":{"tools":{}}}}`)
		case "notifications/initialized":
			w.WriteHeader(202)
		case "tools/list":
			if v.account == "acct-1" {
				io.WriteString(w, `{"id":2,"jsonrpc":"2.0","result":{"tools":[],"_meta":{"openai/apps":[{"connectorId":"mine"}]}}}`)
				return
			}
			io.WriteString(w, `{"id":2,"jsonrpc":"2.0","result":{"tools":[{"name":"sound.get_voice","_meta":{"connector_id":"connector_openai_audiogen","other":true}}],"_meta":{"openai/apps":[{"connectorId":"secret"},{"connectorId":"connector_openai_audiogen","connectorName":"Sound","connectorDescription":"Audio tools","owner":"secret"}]}}}`)
		default:
			t.Errorf("unexpected call %s", m.Method)
		}
	})
	_, list := soundOpen(t, nativeServe(t))
	for _, want := range []string{`"connector_name":"Sound"`, `"connector_description":"Audio tools"`, `"other":true`, `"connectorId":"mine"`} {
		if !strings.Contains(list, want) || strings.Contains(list, "secret") {
			t.Fatalf("lost app metadata or imported another login's metadata: %.300s", list)
		}
	}
}

// Each account lists one private app and the five same Sound tools.
// Deferred results come back as SSE. No request may mix two sessions.
func soundBackend(t *testing.T, fail int) func() []soundVisit {
	t.Helper()
	return soundUp(t, func(w http.ResponseWriter, r *http.Request, v soundVisit) {
		var m mcpMessage
		json.Unmarshal([]byte(v.body), &m)
		if v.path != "/backend-api/ps/mcp" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer h.") || v.account == "" {
			t.Errorf("unexpected path or sign-in %s %q", v.path, v.account)
		}
		sid := "session-" + v.account
		if m.Method == "initialize" {
			if v.session != "" {
				t.Errorf("initialized with someone else's session")
			}
			w.Header().Set(appSessionHeader, sid)
			io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"test","version":"1"}}}`)
			return
		}
		if v.session != sid {
			t.Errorf("account %s received a different session", v.account)
		}
		if r.Method == "DELETE" {
			w.WriteHeader(204)
			return
		}
		if r.Method == "GET" {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, ": ping\n\n")
			return
		}
		switch m.Method {
		case "notifications/initialized":
			w.WriteHeader(202)
		case "tools/list":
			var tools []map[string]any
			for _, name := range []string{"private." + v.account, "sound.generate_audio", "sound.extend_audio", "sound.get_audio_result", "sound.list_voices", "sound.get_voice"} {
				tools = append(tools, map[string]any{"name": name, "inputSchema": map[string]string{"type": "object"}, "description": "from-" + v.account})
			}
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, ": ping\n\nevent: message\ndata: "+string(mustJSON(map[string]any{"id": m.ID, "jsonrpc": "2.0", "result": map[string]any{"tools": tools}}))+"\n\n")
		case "tools/call":
			if fail != 0 {
				w.WriteHeader(fail)
				return
			}
			if !soundTool(mcpCallName(m.Params)) && v.account != "acct-1" {
				t.Error("a private app moved to another account")
			}
			w.Write(mustJSON(map[string]any{"id": m.ID, "jsonrpc": "2.0", "result": map[string]any{"structuredContent": map[string]string{"task_id": "task-test"}, "content": []any{}}}))
		default:
			t.Errorf("unexpected method %s", m.Method)
		}
	})
}

func soundOpen(t *testing.T, h http.Handler) (string, string) {
	t.Helper()
	w := soundRequest(h, "POST", soundPath(), soundInit, "")
	sid := w.Header().Get(appSessionHeader)
	if w.Code != 200 || sid == "" {
		t.Fatalf("initialize: %d %.120s", w.Code, w.Body.String())
	}
	if got := soundRequest(h, "POST", soundPath(), soundReady, sid); got.Code != 202 {
		t.Fatalf("ready: %d", got.Code)
	}
	w = soundRequest(h, "POST", soundPath(), soundList, sid)
	if w.Code != 200 {
		t.Fatalf("list: %d %.120s", w.Code, w.Body.String())
	}
	return sid, w.Body.String()
}

func TestCodexSoundPool(t *testing.T) {
	soundLogins(t, "free", "trial", "plus", "pro")
	if err := provider.SetRouting("codex", provider.Ordered); err != nil {
		t.Fatal(err)
	}
	seen := soundBackend(t, 0)
	h := nativeServe(t)
	sid, list := soundOpen(t, h)
	if !strings.Contains(list, "private.acct-1") || strings.Contains(list, "private.acct-3") || !strings.Contains(list, "from-acct-3") || strings.Count(list, "sound.") != 5 {
		t.Fatalf("expected only the sign-in's apps and paid Sound: %.260s", list)
	}
	for _, v := range seen() {
		if v.account == "acct-2" || v.account == "acct-4" {
			t.Errorf("asked an ineligible or later account %s", v.account)
		}
	}
	if w := soundRequest(h, "POST", soundPath(), soundList, sid); strings.Count(w.Body.String(), "sound.") != 5 {
		t.Fatal("lost Sound on the second list")
	}
	call := func(body, acct string) {
		t.Helper()
		w := soundRequest(h, "POST", soundPath(), body, sid, "Chatgpt-Account-Id", "other", "Authorization", "Bearer at-client")
		if w.Code != 200 {
			t.Fatalf("call %d %.130s", w.Code, w.Body.String())
		}
		visits := seen()
		if v := visits[len(visits)-1]; v.account != acct || v.session != "session-"+acct {
			t.Errorf("want %s, got %s", acct, v.account)
		}
	}
	call(soundMake, "acct-3")
	call(soundPoll, "acct-3")
	call(strings.Replace(soundMake, "sound.generate_audio", "private.acct-1", 1), "acct-1")
	for _, name := range []string{"sound.list_voices", "sound.get_voice", "sound.extend_audio"} {
		call(strings.Replace(soundMake, "sound.generate_audio", name, 1), "acct-3")
	}
	if w := soundRequest(h, "GET", soundPath(), "", sid); w.Code != 200 || w.Body.String() != ": ping\n\n" {
		t.Fatal("lost the sign-in's event stream")
	}
	if w := soundRequest(h, "DELETE", soundPath(), "", sid); w.Code != 204 {
		t.Fatal("failed to end both sessions")
	}
	if w := soundRequest(h, "POST", soundPath(), soundPoll, sid); w.Code != 404 {
		t.Fatal("accepted an ended session")
	}
	// A spent cap or a removed account must not send an existing task to a spare.
	sid, _ = soundOpen(t, h)
	if err := provider.SetLoginOn("codex", "three@example.org", false); err != nil {
		t.Fatal(err)
	}
	n := len(seen())
	if w := soundRequest(h, "POST", soundPath(), soundPoll, sid); w.Code != 403 || len(seen()) != n {
		t.Fatalf("polled a disabled account: %d", w.Code)
	}
	w := soundRequest(h, "POST", soundPath(), soundList, sid)
	if w.Code != 200 || strings.Contains(w.Body.String(), "from-acct-3") || !strings.Contains(w.Body.String(), "from-acct-4") {
		t.Fatal("a refreshed list kept the disabled account")
	}
	n = len(seen())
	if w := soundRequest(h, "POST", soundPath(), soundPoll, sid); w.Code != 403 || len(seen()) != n {
		t.Fatal("opening the next account transferred a task")
	}
}

func TestCodexSoundRespectsRouting(t *testing.T) {
	soundLogins(t, "plus", "plus", "pro")
	if err := provider.SetRouting("codex", provider.Ordered); err != nil {
		t.Fatal(err)
	}
	if err := provider.SetAccountCap("codex", "me@example.com", 70); err != nil {
		t.Fatal(err)
	}
	capUsage(t, map[string]float64{"me@example.com": 80, "two@example.org": 10, "three@example.org": 10})
	seen := soundBackend(t, 0)
	h := nativeServe(t)
	sid, list := soundOpen(t, h)
	if !strings.Contains(list, "from-acct-2") {
		t.Fatalf("didn't apply the usage cap %.200s", list)
	}
	if w := soundRequest(h, "POST", soundPath(), soundMake, sid); w.Code != 200 {
		t.Fatalf("make %d", w.Code)
	}
	if err := provider.SetAccountCap("codex", "me@example.com", 0); err != nil {
		t.Fatal(err)
	}
	sid, list = soundOpen(t, h)
	if strings.Contains(list, "from-acct-2") {
		t.Fatal("didn't return to the first account after lifting the cap")
	}
	if w := soundRequest(h, "POST", soundPath(), soundPoll, sid); w.Code != 200 {
		t.Fatalf("poll %d %.110s", w.Code, w.Body.String())
	}
	calls := 0
	for _, v := range seen() {
		if strings.Contains(v.body, "tools/call") {
			calls++
			if v.account != "acct-2" {
				t.Errorf("moved the task to %q", v.account)
			}
		}
	}
	if calls != 2 {
		t.Errorf("asked %d times", calls)
	}
	if err := provider.SetAccountModels("codex", "two@example.org", []string{"gpt-5.5"}); err != nil {
		t.Fatal(err)
	}
	n := len(seen())
	if w := soundRequest(h, "POST", soundPath(), soundPoll, sid); w.Code != 403 || n != len(seen()) {
		t.Fatalf("ignored account models %d", w.Code)
	}
}

// Rotation is per native connection. Re-listing tools or following a
// task must neither reassign the connection nor take another turn.
func TestCodexSoundRotation(t *testing.T) {
	soundLogins(t, "plus", "pro")
	if err := provider.SetRouting("codex", provider.Rotate); err != nil {
		t.Fatal(err)
	}
	seen := soundBackend(t, 0)
	h := nativeServe(t)
	sid, first := soundOpen(t, h)
	owner := "acct-1"
	if strings.Contains(first, "from-acct-2") {
		owner = "acct-2"
	}
	for _, body := range []string{soundList, soundMake, soundPoll} {
		if w := soundRequest(h, "POST", soundPath(), body, sid); w.Code != 200 {
			t.Fatalf("first connection: %d", w.Code)
		}
	}
	_, second := soundOpen(t, h)
	if !strings.Contains(second, "sound.generate_audio") || strings.Contains(second, "from-acct-2") == (owner == "acct-2") {
		t.Fatal("a new connection didn't take the next account")
	}
	for _, v := range seen() {
		if strings.Contains(v.body, "tools/call") && v.account != owner {
			t.Fatal("rotated a call within the connection")
		}
	}
}

func TestCodexSoundNoPaidAccount(t *testing.T) {
	soundLogins(t, "free", "", "trial", "unknown")
	seen := soundBackend(t, 0)
	h := nativeServe(t)
	sid, list := soundOpen(t, h)
	if strings.Contains(list, "sound.") || !strings.Contains(list, "private.acct-1") {
		t.Fatal("advertised Sound without a paid account or removed other apps")
	}
	n := len(seen())
	if w := soundRequest(h, "POST", soundPath(), soundMake, sid); w.Code < 400 || len(seen()) != n {
		t.Fatal("generated without an eligible subscription")
	}
}

func TestCodexSoundNoReplay(t *testing.T) {
	soundLogins(t, "plus", "pro")
	if err := provider.SetRouting("codex", provider.Ordered); err != nil {
		t.Fatal(err)
	}
	seen := soundBackend(t, 503)
	h := nativeServe(t)
	sid, _ := soundOpen(t, h)
	n := len(seen())
	if w := soundRequest(h, "POST", soundPath(), soundMake, sid); w.Code != 503 || len(seen()) != n+1 {
		t.Fatal("resubmitted a possibly billed generation")
	}
	if w := soundRequest(h, "POST", soundPath(), soundPoll, sid); w.Code != 404 || len(seen()) != n+1 {
		t.Fatal("guessed the owner of an unknown task")
	}
}

func TestCodexSoundLocalOnly(t *testing.T) {
	soundLogins(t, "plus")
	seen := soundBackend(t, 0)
	h := nativeServe(t)
	for _, path := range []string{codexAppsPath, "/agent/codex" + codexAppsPath, "/" + LocalKey() + codexAppsPath, "/local-wrong/agent/codex" + codexAppsPath} {
		if w := soundRequest(h, "POST", path, soundInit, ""); w.Code < 400 {
			t.Errorf("accepted an unkeyed or unnamed request: %d", w.Code)
		}
	}
	for _, headers := range [][]string{{"Origin", "http://localhost"}, {"Sec-Fetch-Site", "same-origin"}, {"X-Forwarded-For", "192.0.2.1"}, {PagePortHeader, "1"}} {
		if w := soundRequest(h, "POST", soundPath(), soundInit, "", headers...); w.Code < 400 {
			t.Errorf("accepted %s", headers[0])
		}
	}
	if w := nativeDo(h, "POST", "http://127.0.0.1:3425"+soundPath(), "192.0.2.1:4444", soundInit); w.Code < 400 {
		t.Fatal("accepted LAN access")
	}
	CodexSoundKey = func() string { return "" }
	if w := soundRequest(h, "POST", soundPath(), soundInit, ""); w.Code != 404 || len(seen()) != 0 {
		t.Fatal("reached a subscription without permission")
	}
}

func TestCodexSoundCompanion(t *testing.T) {
	soundLogins(t, "plus", "plus")
	seen := soundUp(t, func(w http.ResponseWriter, r *http.Request, v soundVisit) {
		if v.path != "/backend-api/ps/plugins/installed?kind=apps" || v.account != "client" || r.Header.Get("Authorization") != "Bearer at-client" ||
			r.Header.Get("Cookie") != "" || r.Header.Get("X-Magpie-Account") != "" || r.Header.Get("X-Api-Key") != "" {
			t.Errorf("changed identity or leaked a header on %s", v.path)
		}
		w.Header().Set("Location", "https://example.invalid/")
		w.Header().Set("Set-Cookie", "private=1")
		w.WriteHeader(307)
	})
	h := nativeServe(t)
	path := "/" + soundTestKey + "/agent/codex/backend-api/ps/plugins/installed?kind=apps&key=local-wrong"
	for _, auth := range []string{"", "Bearer magpie"} {
		if w := soundRequest(h, "GET", path, "", "", "Authorization", auth); w.Code < 400 {
			t.Fatal("lent credentials to an unsigned companion request")
		}
	}
	w := soundRequest(h, "GET", path, "", "", "Authorization", "Bearer at-client", "Chatgpt-Account-Id", "client", "Cookie", "private=1", "X-Api-Key", "anything", "X-Magpie-Account", "two@example.org")
	if w.Code != 307 || w.Header().Get("Location") != "" || w.Header().Get("Set-Cookie") != "" || len(seen()) != 1 {
		t.Fatalf("redirect or cookie escaped: %d", w.Code)
	}
}

func TestCodexSoundKeyIsScoped(t *testing.T) {
	soundLogins(t, "plus")
	setKeyHere(t, true)
	seen := soundBackend(t, 0)
	h := nativeServe(t)
	sid, _ := soundOpen(t, h)
	if w := soundRequest(h, "POST", soundPath(), soundMake, sid); w.Code != 200 {
		t.Fatalf("Apps key rejected: %d", w.Code)
	}
	n := len(seen())
	for _, path := range []string{"/" + soundTestKey + "/agent/codex/v1/models", "/" + soundTestKey + "/agent/codex/backend-api/codex/models", "/" + soundTestKey + "/v1/models", "/" + LocalKey() + "/agent/codex" + codexAppsPath} {
		if w := soundRequest(h, "GET", path, "", ""); w.Code != 401 && w.Code != 404 {
			t.Errorf("access outside the key scope: %d", w.Code)
		}
	}
	if n != len(seen()) {
		t.Fatal("called another endpoint with the Apps key")
	}
}

// Sound may appear only on a later page of the sign-in's tools.
func TestCodexSoundNextPage(t *testing.T) {
	soundLogins(t, "plus", "pro")
	if err := provider.SetRouting("codex", provider.Ordered); err != nil {
		t.Fatal(err)
	}
	const next = `{"jsonrpc":"2.0","id":9,"method":"tools/list","params":{"cursor":"more"}}`
	soundUp(t, func(w http.ResponseWriter, r *http.Request, v soundVisit) {
		if v.account != "acct-1" {
			t.Error("left the first account before the end of the list")
		}
		switch {
		case soundMessageIs(v.body, soundInit):
			io.WriteString(w, `{"id":1,"jsonrpc":"2.0","result":{"protocolVersion":"2025-06-18"}}`)
		case soundMessageIs(v.body, soundReady):
			w.WriteHeader(202)
		case soundMessageIs(v.body, soundList):
			io.WriteString(w, `{"id":2,"jsonrpc":"2.0","result":{"tools":[{"name":"private.a"}],"nextCursor":"more"}}`)
		case soundMessageIs(v.body, next):
			io.WriteString(w, `{"id":9,"jsonrpc":"2.0","result":{"tools":[{"name":"sound.list_voices"}]}}`)
		default:
			t.Error("unexpected request while paging")
		}
	})
	h := nativeServe(t)
	sid, first := soundOpen(t, h)
	if !strings.Contains(first, "private.a") || !strings.Contains(first, "nextCursor") || strings.Contains(first, "sound.") {
		t.Fatal("changed the first page")
	}
	w := soundRequest(h, "POST", soundPath(), next, sid)
	if w.Code != 200 || strings.Count(w.Body.String(), "sound.list_voices") != 1 {
		t.Fatal("lost a Sound tool from the next page")
	}
}

func TestCodexSoundStateless(t *testing.T) {
	soundLogins(t, "plus")
	seen := soundUp(t, func(w http.ResponseWriter, r *http.Request, v soundVisit) {
		if v.session != "" {
			t.Error("a local session escaped")
		}
		switch {
		case soundMessageIs(v.body, soundInit):
			io.WriteString(w, `{"id":1,"jsonrpc":"2.0","result":{"protocolVersion":"2025-06-18"}}`)
		case soundMessageIs(v.body, soundReady):
			w.WriteHeader(202)
		case soundMessageIs(v.body, soundList):
			io.WriteString(w, `{"id":2,"jsonrpc":"2.0","result":{"tools":[{"name":"sound.generate_audio"}]}}`)
		default:
			t.Error("unexpected request on a stateless connection")
		}
	})
	h := nativeServe(t)
	sid, _ := soundOpen(t, h)
	if w := soundRequest(h, "GET", soundPath(), "", sid); w.Code != 405 {
		t.Fatal("stream on a stateless connection")
	}
	if w := soundRequest(h, "DELETE", soundPath(), "", sid); w.Code != 204 || len(seen()) != 3 {
		t.Fatal("delete did not stay local")
	}
}

func TestCodexSoundStateFile(t *testing.T) {
	soundLogins(t, "plus", "pro")
	if err := provider.SetRouting("codex", provider.Ordered); err != nil {
		t.Fatal(err)
	}
	if err := provider.SetAccountCap("codex", "me@example.com", 70); err != nil {
		t.Fatal(err)
	}
	capUsage(t, map[string]float64{"me@example.com": 80, "two@example.org": 10})
	const newFile = `{"file_name":"clip.dat","file_size":123,"use_case":"codex","codex_connector_id":"connector_openai_audiogen","codex_action_name":"extend_audio","codex_thread_id":"thread-a"}`
	const extend = `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"sound.extend_audio","arguments":{"source_state":{"file_id":"file-123","download_url":"https://example.invalid/state"}}}}`
	seen := soundUp(t, func(w http.ResponseWriter, r *http.Request, v soundVisit) {
		if v.path != "/backend-api/ps/mcp" {
			if v.account != "acct-2" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer h.") || v.session != "" {
				t.Error("the state file went to the wrong subscription")
			}
			switch v.path {
			case "/backend-api/files":
				io.WriteString(w, `{"file_id":"file-123","upload_url":"https://example.invalid/upload"}`)
			case "/backend-api/files/file-123/uploaded":
				io.WriteString(w, `{"status":"success","download_url":"https://example.invalid/state"}`)
			default:
				t.Errorf("unexpected upload path: %s", v.path)
			}
			return
		}
		var m mcpMessage
		json.Unmarshal([]byte(v.body), &m)
		switch m.Method {
		case "initialize":
			w.Header().Set(appSessionHeader, "sid-"+v.account)
			io.WriteString(w, `{"id":1,"result":{"protocolVersion":"2025-06-18"}}`)
		case "notifications/initialized":
			w.WriteHeader(202)
		case "tools/list":
			io.WriteString(w, `{"id":2,"result":{"tools":[{"name":"sound.extend_audio"}]}}`)
		case "tools/call":
			if v.account != "acct-2" || v.session != "sid-acct-2" {
				t.Error("extended using the wrong session")
			}
			io.WriteString(w, `{"id":5,"result":{"content":[{"type":"resource_link","uri":"sediment://file-234","name":"next.dat","_meta":{"openai/downloadUrl":"https://example.invalid/next"}}]}}`)
		default:
			t.Errorf("unexpected method: %q", m.Method)
		}
	})
	h := nativeServe(t)
	sid, _ := soundOpen(t, h)
	file := func(path, body string) {
		t.Helper()
		w := soundRequest(h, "POST", "/"+soundTestKey+"/agent/codex/backend-api/files"+path, body, "", "Authorization", "Bearer at-client", "Chatgpt-Account-Id", "acct-1")
		if w.Code != 200 {
			t.Fatalf("file record: %d %.120s", w.Code, w.Body.String())
		}
	}
	rejected := func(body string) {
		t.Helper()
		n := len(seen())
		if w := soundRequest(h, "POST", soundPath(), body, sid); w.Code < 400 || len(seen()) != n {
			t.Fatal("accepted an unknown or unconfirmed state file")
		}
	}
	rejected(extend)
	file("", newFile)
	rejected(extend)
	file("/file-123/uploaded", "{}")
	rejected(strings.Replace(extend, "invalid/state", "invalid/other", 1))
	if w := soundRequest(h, "POST", soundPath(), extend, sid); w.Code != 200 {
		t.Fatalf("extend: %d %.140s", w.Code, w.Body.String())
	}
	next := strings.NewReplacer("file-123", "file-234", "invalid/state", "invalid/next").Replace(extend)
	if w := soundRequest(h, "POST", soundPath(), next, sid); w.Code != 200 {
		t.Fatalf("returned resource link: %d", w.Code)
	}

	// Codex 0.180 can re-upload that .dat without a thread id. Even
	// with room on the first account again, keep the file on the second.
	if err := provider.SetAccountCap("codex", "me@example.com", 0); err != nil {
		t.Fatal(err)
	}
	file("", strings.NewReplacer("clip.dat", "next.dat", `,"codex_thread_id":"thread-a"`, "").Replace(newFile))
}

func TestCodexSoundTasks(t *testing.T) {
	for _, tc := range []struct{ reply, want string }{
		{`{"id":"x","result":{"structuredContent":{"task_id":"a"}}}`, "a"},
		{`{"id":"x","result":{"content":[{"type":"text","text":"{\"task_id\":\"b\"}"}]}}`, "b"},
		{`{"id":"x","result":{"content":[{"type":"text","text":"ready\nTask ID: c"}]}}`, "c"},
		{`{"id":"y","result":{"structuredContent":{"task_id":"d"}}}`, ""},
		{`{"id":"x","result":{"isError":true,"structuredContent":{"task_id":"e"}}}`, ""},
	} {
		var state codexAppSessions
		state.soundReceipt([]byte(tc.reply), []byte(`"x"`), "one", "acct", "", true)
		if tc.want == "" && len(state.jobs) != 0 || tc.want != "" && state.lookup(soundRef{"one", "task", tc.want}).account != "acct" {
			t.Errorf("unexpected task, want %q", tc.want)
		}
	}
	var a codexAppSessions
	ref := soundRef{"one", "task", "secret"}
	a.remember(ref, "a", "")
	if a.lookup(ref).account != "a" || a.lookup(soundRef{"other", "task", "secret"}).account != "" || a.lookup(soundRef{"one", "file", "secret"}).account != "" {
		t.Error("task scope")
	}
	a.remember(ref, "b", "")
	if a.lookup(ref).account != "" {
		t.Error("transferred ownership on collision")
	}
}

func TestCodexSoundLoginChange(t *testing.T) {
	soundLogins(t, "free", "pro")
	seen := soundBackend(t, 0)
	h := nativeServe(t)
	sid, _ := soundOpen(t, h)
	if w := soundRequest(h, "POST", soundPath(), soundMake, sid); w.Code != 200 {
		t.Fatal("could not start the task")
	}
	path := filepath.Join(os.Getenv("HOME"), ".codex", "auth.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.ReplaceAll(string(b), "acct-1", "new-workspace")), 0600); err != nil {
		t.Fatal(err)
	}
	provider.ForgetAccounts()
	n := len(seen())
	for _, body := range []string{soundList, soundPoll, soundMake} {
		if w := soundRequest(h, "POST", soundPath(), body, sid); w.Code < 400 || len(seen()) != n {
			t.Fatal("used the previous workspace's session")
		}
	}
	if err := provider.SetSwitchOnly("codex", true); err != nil {
		t.Fatal(err)
	}
	if w := soundRequest(h, "POST", soundPath(), soundInit, ""); w.Code != 403 || len(seen()) != n {
		t.Fatal("used account routing in switch-only mode")
	}
}

func TestCodexSoundAmbiguous(t *testing.T) {
	soundLogins(t, "free", "pro")
	seen := soundBackend(t, 0)
	h := nativeServe(t)
	sid, _ := soundOpen(t, h)
	for _, body := range []string{
		"[" + soundMake + "," + soundList + "]",
		strings.Replace(soundMake, `"name"`, `"Name":"private.a","name"`, 1),
		strings.Replace(soundMake, `"method"`, `"Method":"tools/list","method"`, 1),
		strings.Replace(soundMake, `"caption"`, `"retry_task_id":"not-mine","caption"`, 1),
		soundPoll,
	} {
		n := len(seen())
		if w := soundRequest(h, "POST", soundPath(), body, sid); w.Code < 400 || len(seen()) != n {
			t.Fatal("forwarded a mixed message or an unknown task")
		}
	}
	body := strings.Replace(soundMake, `"name"`, `"name":"private.a","name"`, 1)
	if w := soundRequest(h, "POST", soundPath(), body, sid); w.Code != 200 {
		t.Fatalf("normalized call: %d", w.Code)
	}
	visits := seen()
	if v := visits[len(visits)-1]; v.account != "acct-2" || strings.Contains(v.body, "private.a") || strings.Count(v.body, `"name"`) != 1 {
		t.Fatal("a second name got through to the spare account")
	}
}

func TestCodexSoundRedaction(t *testing.T) {
	soundLogins(t, "free", "pro")
	if err := settings.Save(settings.Settings{Redact: true, RedactWords: []string{"Nightjar", "task-test"}}); err != nil {
		t.Fatal(err)
	}
	seen := soundBackend(t, 0)
	h := nativeServe(t)
	sid, _ := soundOpen(t, h)
	body := strings.Replace(soundMake, `"test"`, `"Nightjar"`, 1)
	if w := soundRequest(h, "POST", soundPath(), body, sid); w.Code != 200 {
		t.Fatalf("make: %d", w.Code)
	}
	visits := seen()
	if v := visits[len(visits)-1]; v.account != "acct-2" || strings.Contains(v.body, "Nightjar") || !strings.Contains(v.body, "sound.generate_audio") {
		t.Fatal("Sound sent an unmasked prompt or changed the tool")
	}
	if w := soundRequest(h, "POST", soundPath(), soundPoll, sid); w.Code != 200 {
		t.Fatal("lost the task after masking")
	}
	visits = seen()
	if !soundMessageIs(visits[len(visits)-1].body, soundPoll) {
		t.Fatal("changed a task id while masking a Sound request")
	}
}

func TestCodexSoundSessionExpiry(t *testing.T) {
	var a codexAppSessions
	id := a.start("primary", "upstream")
	if a.find("other", id, true) != nil || a.find("primary", id, false) == nil {
		t.Fatal("a different sign-in closed the session")
	}
	a.open[id].until = time.Now().Add(-time.Minute)
	if a.find("primary", id, false) != nil {
		t.Fatal("used a stale session")
	}
	ref := soundRef{"primary", "task", "task"}
	a.jobs = map[soundRef]soundJob{ref: {account: "spare", until: time.Now().Add(-time.Minute)}}
	if a.lookup(ref).account != "" {
		t.Fatal("used stale affinity")
	}
}

func TestCodexSoundAccountLane(t *testing.T) {
	soundLogins(t, "free", "pro")
	limit := 1
	if err := provider.SetAccountConcurrency("codex", "two@example.org", &limit); err != nil {
		t.Fatal(err)
	}
	if err := provider.SetNoQueue("codex", true); err != nil {
		t.Fatal(err)
	}
	seen := soundBackend(t, 0)
	s := New()
	h := lanGuard(s.Handler())
	sid, _ := soundOpen(t, h)
	req := httptest.NewRequest("POST", soundPath(), nil)
	p, err := provider.Find("codex")
	if err != nil {
		t.Fatal(err)
	}
	cs := s.soundAccounts(req, *p, provider.LoginID("codex", "two@example.org"))
	if len(cs) != 1 {
		t.Fatal("missing account")
	}
	release, _, err := s.lanes.take(t.Context(), cs[0].who(), 1, -1, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	n := len(seen())
	w := soundRequest(h, "POST", soundPath(), soundMake, sid)
	release()
	if w.Code != 429 || len(seen()) != n {
		t.Fatalf("used a busy account: %d", w.Code)
	}
	if w := soundRequest(h, "POST", soundPath(), soundMake, sid); w.Code != 200 || len(seen()) != n+1 {
		t.Fatal("did not use the free lane")
	}
}
