package gateway

// Codex uploads a Sound continuation itself (codex-rs/codex-api/src/files.rs).
// It asks ChatGPT for a file id, PUTs the bytes directly to the storage
// service, and asks ChatGPT to confirm the upload. Only the two metadata
// requests of a Sound continuation can use a pooled sign-in. In particular
// magpie never opens a file path, upload URL or download URL it is handed.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
)

// Codex 0.180 can re-upload a returned .dat without a thread id. An
// unchanged, unambiguous name is a routing hint for the new upload only.
// It never proves ownership of a file or authorizes its use in a call.
func soundFileName(login, name string) soundRef {
	sum := sha256.Sum256([]byte(name))
	return soundRef{login, "filename", hex.EncodeToString(sum[:])}
}

func (s *Server) soundFile(w http.ResponseWriter, r *http.Request, rest string, body []byte) bool {
	if r.Method != http.MethodPost || !(rest == "files" || strings.HasPrefix(rest, "files/") && strings.HasSuffix(rest, "/uploaded")) {
		return false
	}
	var add struct {
		Name      string `json:"file_name"`
		Size      int64  `json:"file_size"`
		Use       string `json:"use_case"`
		Connector string `json:"codex_connector_id"`
		Action    string `json:"codex_action_name"`
		Model     string `json:"codex_model,omitempty"`
		Thread    string `json:"codex_thread_id,omitempty"`
	}
	create := rest == "files"
	var file string
	if create {
		if json.Unmarshal(body, &add) != nil || add.Connector != soundConnector || add.Action != "extend_audio" {
			return false
		}
		if add.Use != "codex" || add.Size <= 0 || !strings.HasSuffix(strings.ToLower(add.Name), ".dat") || strings.ContainsAny(add.Name, "/\\") {
			http.Error(w, "expected a Sound continuation file", 400)
			return true
		}
		body, _ = json.Marshal(add)
	} else {
		file = strings.TrimSuffix(strings.TrimPrefix(rest, "files/"), "/uploaded")
		if !voiceCallID(file) {
			return false
		}
	}
	p, login := codexAppLogin(r)
	if p == nil {
		if !create {
			return false
		}
		http.Error(w, "Codex needs an enabled ChatGPT sign-in", 403)
		return true
	}
	owner := ""
	ref := soundRef{login, "file", file}
	if create {
		owner = s.codexApps.lookup(soundRef{login, "thread", add.Thread}).account
		if owner == "" {
			named := s.codexApps.lookup(soundFileName(login, add.Name))
			if named.account == "" && !named.until.IsZero() {
				http.Error(w, "ambiguous Sound continuation file", http.StatusConflict)
				return true
			}
			owner = named.account
		}
	} else {
		owner = s.codexApps.lookup(ref).account
		if owner == "" {
			return false // another app, never lend it an account
		}
		// Only the ordinary state-file confirmation is ours. The PDF
		// reservation payload is a different upload.
		var fields map[string]json.RawMessage
		if json.Unmarshal(body, &fields) != nil || fields == nil || len(fields) != 0 {
			http.Error(w, "invalid Sound file confirmation", 400)
			return true
		}
		body = []byte("{}")
	}
	if id := r.Header.Get("Chatgpt-Account-Id"); id != "" && !strings.HasSuffix(login, "\x00"+id) {
		http.Error(w, "the Codex sign-in changed", 403)
		return true
	}
	cs := s.soundAccounts(r, *p, owner)
	if len(cs) == 0 {
		http.Error(w, "no enabled paid Codex account for Sound", 403)
		return true
	}
	q := cs[0].p
	// Only these fixed paths, never the caller's raw URL or query.
	path := "/files"
	if !create {
		path += "/" + file + "/uploaded"
	}
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "application/json")
	ctx := context.WithValue(r.Context(), appLoginKey{}, login)
	res, err := s.codexAppSigned(ctx, h, q, http.MethodPost, path, "", body)
	if err == nil && res.StatusCode >= 200 && res.StatusCode < 300 {
		var b []byte
		b, err = appRead(res, 1<<20)
		var receipt struct {
			ID     string `json:"file_id"`
			Status string `json:"status"`
			URL    string `json:"download_url"`
		}
		if err == nil && json.Unmarshal(b, &receipt) == nil {
			if create && voiceCallID(receipt.ID) {
				ref.id = receipt.ID
				s.codexApps.remember(ref, q.AccountID(), "")
			} else if !create && receipt.Status == "success" && receipt.URL != "" {
				s.codexApps.remember(ref, q.AccountID(), receipt.URL)
			}
		}
	}
	codexAppAnswer(w, res, err)
	return true
}
