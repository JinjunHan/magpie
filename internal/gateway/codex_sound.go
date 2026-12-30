package gateway

// Sound is one of the apps behind Codex's own Apps connection (#11836).
// The list, notifications and other apps belong to the sign-in, even if a
// different account serves Sound. In particular, never give Codex a spare
// account's whole list, nor pass a session id from one account to another.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"

	"github.com/yetone/magpie/internal/provider"
)

func soundTool(name string) bool {
	switch name {
	case "sound.generate_audio", "sound.extend_audio", "sound.get_audio_result", "sound.list_voices", "sound.get_voice":
		return true
	}
	return false
}

// Codex 0.180 can share one tools/list among simultaneous connections
// (codex-mcp/src/rmcp_client.rs). Tell it each connection has its own
// catalog: discovery here chooses an account and opens its session.
func codexAppHello(b []byte) ([]byte, bool) {
	var msg map[string]any
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if dec.Decode(&msg) != nil {
		return b, false
	}
	result, _ := msg["result"].(map[string]any)
	caps, _ := result["capabilities"].(map[string]any)
	if caps == nil || result["protocolVersion"] == nil {
		return b, false
	}
	exp, _ := caps["experimental"].(map[string]any)
	if exp == nil {
		exp = map[string]any{}
		caps["experimental"] = exp
	}
	exp["codex/tool-catalog-cache"] = map[string]bool{"cacheable": false}
	out, _ := json.Marshal(msg)
	return out, true
}

// The provider itself has the sign-in; a stand-in (a saved account in
// place of a missing sign-in) must never answer for the user's other apps.
func codexAppLogin(r *http.Request) (*provider.Provider, string) {
	p, err := provider.Find("codex")
	if err != nil || !p.On() || p.Account == nil || p.Account.Agent != "codex" || p.Account.StandIn() || p.OwnPaused() || p.ServesNone() || provider.SwitchOnly("codex") {
		return nil, ""
	}
	account, workspace := currentAppLogin()
	if account == "" || p.AccountID() != account {
		return nil, ""
	}
	if who, held := accountHolds(r); held && !accountAllowed(who, &candidate{p: *p, model: provider.CodexSound}) {
		return nil, ""
	}
	return p, account + "\x00" + workspace
}

// Plan a media request as a drawing is planned, including account holds,
// caps and rests. A follow-up checks that its account is still allowed,
// without advancing a round-robin pool or moving a job to another login.
func (s *Server) soundAccounts(r *http.Request, p provider.Provider, owner string) []candidate {
	const asked = "codex/" + provider.CodexSound
	if _, off := modelOff(p, provider.CodexSound, asked); off {
		return nil
	}
	if who, held := keyHolds(r); held && !modelAllowed(who, p, provider.CodexSound) {
		return nil
	}
	if owner != "" {
		p.Routing = provider.Ordered
	}
	cs, pl, status, _ := s.onKeysPlanned(r, p, provider.CodexSound, asked, planned{media: true})
	if status != 0 {
		return nil
	}
	if pin := strings.TrimSpace(r.Header.Get(AccountHeader)); pin != "" {
		cs, _, status, _ = pinTo(pin, cs, pl, provider.Chat, false, pinScopeOf(r))
		if status != 0 {
			return nil
		}
	}
	cs = slices.DeleteFunc(cs, func(c candidate) bool {
		a := c.p.Account
		if c.off || a == nil || a.Agent != "codex" || !c.p.AccountServes(a.User, provider.CodexSound) || !c.p.On() {
			return true
		}
		plan := strings.TrimSpace(a.Plan)
		return plan == "" || strings.EqualFold(plan, "unknown") || provider.FreePlan(plan) ||
			owner != "" && c.p.AccountID() != owner
	})
	return probeOne(cs)
}

func (s *Server) codexApp(w http.ResponseWriter, r *http.Request) {
	if !codexAppsHere(r) {
		http.NotFound(w, r)
		return
	}
	sid := r.Header.Get(appSessionHeader)
	if r.Method != http.MethodPost && (sid == "" || r.Method != http.MethodGet && r.Method != http.MethodDelete) {
		w.Header().Set("Allow", "POST, GET, DELETE")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	p, login := codexAppLogin(r)
	if p == nil {
		http.Error(w, "Codex needs an enabled ChatGPT sign-in", http.StatusForbidden)
		return
	}
	r = r.WithContext(context.WithValue(r.Context(), appLoginKey{}, login))
	var body []byte
	var msg mcpMessage
	if r.Method == http.MethodPost {
		var ok bool
		body, ok = readMCPBody(w, r, 32<<20)
		if !ok {
			return
		}
		var err error
		// Forward the same envelope and tool name we checked, even if
		// the sender tried to give a JSON field twice (mcp_key.go).
		body, msg, err = strictMCPMessage(body)
		if err != nil {
			http.Error(w, "expected one Codex Apps message", 400)
			return
		}
	}
	if msg.Method == "initialize" && sid == "" {
		res, err := s.codexAppAsk(r.Context(), r.Header, *p, r.Method, "", body)
		if err == nil && res.StatusCode == http.StatusOK {
			res.Header.Set(appSessionHeader, s.codexApps.start(login, res.Header.Get(appSessionHeader)))
			filter := &mcpToolsFilter{w: w, held: true, edit: codexAppHello}
			defer filter.finish()
			w = filter
		}
		codexAppAnswer(w, res, err)
		return
	}
	sess := s.codexApps.find(login, sid, r.Method == http.MethodDelete)
	if sess == nil || msg.Method == "initialize" {
		http.NotFound(w, r)
		return
	}
	if msg.Method == "tools/call" && soundTool(mcpCallName(msg.Params)) {
		s.codexSound(w, r, *p, sess, msg, body)
		return
	}
	if r.Method == http.MethodDelete {
		sess.mu.Lock()
		other := sess.sound
		sess.mu.Unlock()
		if other.account != "" && other.account != p.AccountID() && other.sid != "" {
			if cs := s.soundAccounts(r, *p, other.account); len(cs) > 0 {
				s.endSound(r, cs[0].p, other.sid)
			}
		}
	}
	if sess.upstream == "" && r.Method != http.MethodPost {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
		} else {
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
		return
	}
	res, err := s.codexAppAsk(r.Context(), r.Header, *p, r.Method, sess.upstream, body)
	if err == nil {
		res.Header.Del(appSessionHeader)
		if msg.Method == "tools/list" && res.StatusCode == 200 {
			filter := &mcpToolsFilter{w: w, held: true, edit: func(b []byte) ([]byte, bool) {
				return editListedTools(b, func(raw json.RawMessage) (json.RawMessage, bool) {
					return s.soundListFor(r, *p, sess, msg, raw, gjson.GetBytes(b, "result.nextCursor").String() != "")
				})
			}}
			defer filter.finish()
			w = filter
		}
	}
	codexAppAnswer(w, res, err)
}

func (s *Server) endSound(r *http.Request, p provider.Provider, sid string) {
	if sid == "" {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	res, err := s.codexAppAsk(ctx, r.Header, p, http.MethodDelete, sid, nil)
	if err == nil {
		res.Body.Close()
	}
}

const soundConnector = "connector_openai_audiogen"

// Codex also reads the name and description from _meta["openai/apps"]
// (rmcp-client/src/rmcp_client.rs). Carry just those two fields on the
// Sound tools. The rest of a second account's app list stays private.
type soundApp struct {
	ID          string `json:"connectorId"`
	Name        string `json:"connectorName"`
	Description string `json:"connectorDescription"`
}

func (a soundApp) named(tool json.RawMessage) json.RawMessage {
	if a.ID != soundConnector || gjson.GetBytes(tool, "_meta.connector_id").String() != soundConnector {
		return tool
	}
	var t, meta map[string]json.RawMessage
	if json.Unmarshal(tool, &t) != nil || json.Unmarshal(t["_meta"], &meta) != nil || meta == nil {
		return tool
	}
	if strings.TrimSpace(a.Name) != "" {
		meta["connector_name"], _ = json.Marshal(a.Name)
	}
	if strings.TrimSpace(a.Description) != "" {
		meta["connector_description"], _ = json.Marshal(a.Description)
	}
	t["_meta"], _ = json.Marshal(meta)
	out, _ := json.Marshal(t)
	return out
}

// When routing chose a second subscriber, open a second connection to
// the same hosted service. Its initialization and discovery are our own:
// no session, cursor, client's capabilities or metadata from the sign-in.
// Calls to that account are restricted to Sound tools it actually listed.
func (s *Server) startSound(r *http.Request, p provider.Provider) (soundSeat, error) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	h := r.Header.Clone()
	version := h.Get("Mcp-Protocol-Version")
	if version == "" {
		version = searchMCPVersions[0]
	}
	h.Del("Mcp-Protocol-Version")
	h.Del("Last-Event-Id")
	h.Set("Accept", "application/json, text/event-stream")
	h.Set("Content-Type", "application/json")
	seat := soundSeat{account: p.AccountID()}
	ask := func(id int, method string, params any, into any) error {
		call := map[string]any{"jsonrpc": "2.0", "method": method}
		if id != 0 {
			call["id"] = id
		}
		if params != nil {
			call["params"] = params
		}
		body, _ := json.Marshal(call)
		res, err := s.codexAppAsk(ctx, h, p, http.MethodPost, seat.sid, body)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			return errAppReply
		}
		if id == 0 {
			return nil
		}
		reply, err := glmReply(res, id)
		if err != nil || string(reply.ID) != strconv.Itoa(id) || len(reply.Error) != 0 || json.Unmarshal(reply.Result, into) != nil {
			return errAppReply
		}
		if method == "initialize" {
			seat.sid = res.Header.Get(appSessionHeader)
		}
		return nil
	}
	var hello struct {
		Version string `json:"protocolVersion"`
	}
	if err := ask(1, "initialize", map[string]any{
		"protocolVersion": version, "capabilities": struct{}{}, "clientInfo": map[string]string{"name": "magpie", "version": Version},
	}, &hello); err != nil {
		return soundSeat{}, err
	}
	defer func() {
		if len(seat.tools) == 0 {
			s.endSound(r, p, seat.sid)
		}
	}()
	if hello.Version == "" {
		return soundSeat{}, errAppReply
	}
	h.Set("Mcp-Protocol-Version", hello.Version)
	seat.version = hello.Version
	if err := ask(0, "notifications/initialized", nil, nil); err != nil {
		return soundSeat{}, err
	}
	params := map[string]string{}
	seen := map[string]bool{}
	var tools []json.RawMessage
	var app soundApp
	size := 0
	for page := 0; page < 16; page++ {
		var result struct {
			Tools []json.RawMessage `json:"tools"`
			Next  string            `json:"nextCursor"`
			Meta  struct {
				Apps []soundApp `json:"openai/apps"`
			} `json:"_meta"`
		}
		if err := ask(page+2, "tools/list", params, &result); err != nil {
			return soundSeat{}, err
		}
		for _, a := range result.Meta.Apps {
			if a.ID == soundConnector {
				app = a
				break
			}
		}
		for _, tool := range result.Tools {
			name := mcpCallName(tool)
			if !soundTool(name) || seen[name] {
				continue
			}
			tool = app.named(tool)
			size += len(tool)
			if size > 512<<10 {
				return soundSeat{}, errAppReply
			}
			seen[name] = true
			tools = append(tools, tool)
		}
		if result.Next == "" || len(tools) == 5 {
			if len(tools) == 0 {
				return soundSeat{}, errAppReply
			}
			seat.tools = tools
			return seat, nil
		}
		if params["cursor"] == result.Next {
			return soundSeat{}, errAppReply
		}
		params["cursor"] = result.Next
	}
	return soundSeat{}, errAppReply
}

// One choice per Apps session, made when Codex discovers tools. A new
// connection can land on another subscription. No lock shared between
// sessions is held while waiting on ChatGPT.
func (s *Server) soundListFor(r *http.Request, p provider.Provider, sess *codexAppSession, msg mcpMessage, raw json.RawMessage, more bool) (json.RawMessage, bool) {
	var own []json.RawMessage
	if json.Unmarshal(raw, &own) != nil {
		return []byte("[]"), true
	}
	first := gjson.GetBytes(msg.Params, "cursor").String() == ""
	isSound := func(t json.RawMessage) bool { return soundTool(mcpCallName(t)) }
	offers := slices.ContainsFunc(own, isSound)
	sess.mu.Lock()
	defer sess.mu.Unlock()
	// Refreshing a list must not keep advertising a disabled account.
	if id := sess.sound.account; id != "" && (len(s.soundAccounts(r, p, id)) == 0 || id == p.AccountID() && first && !more && !offers) {
		sess.sound = soundSeat{}
	}
	// Wait for the page offering Sound, or the end of the sign-in's
	// list. Discovering twice would also advance a round-robin pool.
	insert := first
	if sess.sound.account == "" {
		if more && !offers {
			return raw, false
		}
		insert = true
		ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
		defer cancel()
		for _, c := range s.soundAccounts(r, p, "") {
			if ctx.Err() != nil {
				break
			}
			if c.p.AccountID() == p.AccountID() {
				if offers {
					sess.sound = soundSeat{account: p.AccountID(), sid: sess.upstream}
					break
				}
				continue
			}
			if seat, err := s.startSound(r.WithContext(ctx), c.p); err == nil {
				sess.sound = seat
				break
			}
		}
	}
	if sess.sound.account == p.AccountID() {
		return raw, false
	}
	kept := slices.DeleteFunc(own, isSound)
	if insert {
		kept = append(kept, sess.sound.tools...)
	}
	if kept == nil {
		kept = []json.RawMessage{}
	}
	out, _ := json.Marshal(kept)
	return out, true
}

func (s *Server) codexSound(w http.ResponseWriter, r *http.Request, p provider.Provider, sess *codexAppSession, msg mcpMessage, body []byte) {
	var args struct {
		Meta struct {
			Thread string `json:"threadId"`
		} `json:"_meta"`
		Arguments struct {
			Task   string `json:"task_id"`
			Retry  string `json:"retry_task_id"`
			Source *struct {
				File string `json:"file_id"`
				URL  string `json:"download_url"`
			} `json:"source_state"`
		} `json:"arguments"`
	}
	name := mcpCallName(msg.Params)
	if json.Unmarshal(msg.Params, &args) != nil || len(msg.ID) == 0 {
		http.Error(w, "invalid Sound arguments", 400)
		return
	}
	sess.mu.Lock()
	seat := sess.sound
	sess.mu.Unlock()
	owner := seat.account
	id := args.Arguments.Retry
	if name == "sound.get_audio_result" {
		id = args.Arguments.Task
	}
	if id != "" || name == "sound.get_audio_result" {
		owner = s.codexApps.lookup(soundRef{sess.login, "task", id}).account
		if owner == "" {
			http.Error(w, "unknown Sound task", 404)
			return
		}
	}
	if source := args.Arguments.Source; source != nil {
		file := s.codexApps.lookup(soundRef{sess.login, "file", source.File})
		fileOwner := file.account
		if fileOwner == "" || source.URL == "" || sha256.Sum256([]byte(source.URL)) != file.download || id != "" && owner != fileOwner {
			http.Error(w, "unknown Sound continuation file", 404)
			return
		}
		owner = fileOwner
	}
	if owner == "" {
		http.Error(w, "list Sound tools first", 400)
		return
	}
	cs := s.soundAccounts(r, p, owner)
	if len(cs) == 0 {
		http.Error(w, "no enabled paid Codex account for Sound", 403)
		return
	}
	q := cs[0].p
	h := r.Header
	if owner == p.AccountID() {
		seat = soundSeat{account: owner, sid: sess.upstream}
	} else {
		if owner != seat.account {
			// A job created on an earlier connection. Never offer this
			// connection's session id to the account that owns that job.
			var err error
			seat, err = s.startSound(r, q)
			if err != nil {
				http.Error(w, "could not reach the Sound task's account", 502)
				return
			}
			defer s.endSound(r, q, seat.sid)
		}
		if !slices.ContainsFunc(seat.tools, func(t json.RawMessage) bool { return mcpCallName(t) == name }) {
			http.Error(w, "this account does not offer the Sound tool", 403)
			return
		}
		h = r.Header.Clone()
		h.Set("Mcp-Protocol-Version", seat.version)
		h.Del("Last-Event-Id")
	}
	if !q.SkipsRedaction() && redactionWantedFor(r.Context()) {
		var done func()
		var err error
		w, body, done, err = redacted(r.Context(), w, body)
		if err != nil {
			http.Error(w, "could not mask the Sound request", maskStatus(err))
			return
		}
		keepURLs(w)
		defer done()
	}
	create := name == "sound.generate_audio" || name == "sound.extend_audio"
	var side *sideRoute
	if create {
		queue := q.QueueLimit
		if q.NoQueue {
			queue = -1
		}
		release, _, err := s.lanes.take(r.Context(), cs[0].who(), q.LaneLimit(), queue, time.Duration(q.QueueWait)*time.Second, nil)
		if err != nil {
			http.Error(w, "the Sound account is busy", http.StatusTooManyRequests)
			return
		}
		defer release()
		side = s.beginMedia(r, time.Now(), "codex/"+provider.CodexSound, q.ID, nil)
	}
	finish := side.try(cs[0])
	res, err := s.codexAppAsk(r.Context(), h, q, r.Method, seat.sid, body)
	status := http.StatusBadGateway
	var failure error
	if err != nil {
		failure = errAppReply
	} else {
		status = res.StatusCode
		res.Header.Del(appSessionHeader)
		if (create || name == "sound.get_audio_result") && status == http.StatusOK {
			filter := &mcpToolsFilter{w: w, edit: func(b []byte) ([]byte, bool) {
				s.codexApps.soundReceipt(b, msg.ID, sess.login, seat.account, args.Meta.Thread, create)
				return b, false
			}}
			defer filter.finish()
			w = filter
		}
	}
	finish(status, failure)
	defer side.end(q, provider.CodexSound, status, failure, Usage{})
	codexAppAnswer(w, res, err)
}

// Only a matching successful reply can bind a task or continuation.
// The content can be in one event among progress events on an SSE stream.
type soundResult struct {
	IsError    bool `json:"isError"`
	Structured struct {
		Task string `json:"task_id"`
	} `json:"structuredContent"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
		Name string `json:"name"`
		URI  string `json:"uri"`
		Meta struct {
			URL string `json:"openai/downloadUrl"`
		} `json:"_meta"`
	} `json:"content"`
}

func (a *codexAppSessions) soundReceipt(b, id []byte, login, account, thread string, create bool) {
	var reply struct {
		ID     json.RawMessage `json:"id"`
		Result *soundResult    `json:"result"`
	}
	if json.Unmarshal(b, &reply) != nil || reply.Result == nil || reply.Result.IsError || !bytes.Equal(reply.ID, id) {
		return
	}
	a.remember(soundRef{login, "thread", thread}, account, "")
	if create {
		a.remember(soundRef{login, "task", reply.Result.task()}, account, "")
	}
	for _, f := range reply.Result.Content {
		file, ok := strings.CutPrefix(f.URI, "sediment://")
		if ok && voiceCallID(file) && f.Type == "resource_link" && strings.HasSuffix(strings.ToLower(f.Name), ".dat") && f.Meta.URL != "" {
			a.remember(soundRef{login, "file", file}, account, f.Meta.URL)
			a.remember(soundFileName(login, f.Name), account, "")
		}
	}
}

func (result *soundResult) task() string {
	if id := strings.TrimSpace(result.Structured.Task); id != "" {
		return id
	}
	for _, item := range result.Content {
		if item.Type != "text" {
			continue
		}
		var obj struct {
			Task string `json:"task_id"`
		}
		if json.Unmarshal([]byte(item.Text), &obj) == nil && obj.Task != "" {
			return obj.Task
		}
		for line := range strings.SplitSeq(item.Text, "\n") {
			if tail, ok := strings.CutPrefix(strings.TrimSpace(line), "Task ID:"); ok {
				return strings.TrimSpace(tail)
			}
		}
	}
	return ""
}
