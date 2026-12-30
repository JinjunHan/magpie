package gateway

// Codex's hosted Apps use chatgpt_base_url, independently of its model
// provider. Codex 0.180 sends its own sign-in to the companion APIs but
// deliberately omits it at a loopback /ps/mcp (codex-mcp/src/mcp/mod.rs).
// Only Sound and its continuation-file records draw on the pool. Other
// paths stay on the credentials Codex actually sent.

import (
	"bytes"
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/appdir"
	"github.com/yetone/magpie/internal/provider"
)

const (
	codexChatGPTPath = "/backend-api"
	codexAppsPath    = codexChatGPTPath + "/ps/mcp"
	appSessionHeader = "Mcp-Session-Id"
)

// CodexSoundKey is set by the agent adapter while this computer's Codex
// has opted in. Its key is good only on the Apps and companion paths.
// In particular CodexPath (turns, images and models) has its own rules.
var CodexSoundKey func() string

// CodexAppsURL is Codex's separate ChatGPT base, never its model
// provider address. Its path key is scoped to these native APIs.
func CodexAppsURL(gw, key string) string {
	return AgentURL(strings.TrimRight(gw, "/")+"/"+key, "codex") + codexChatGPTPath
}

func codexAppsPrefix(path string) bool {
	return strings.HasPrefix(path, codexChatGPTPath+"/") && !strings.HasPrefix(path, CodexPath)
}

func codexAppsHere(r *http.Request) bool {
	key, _ := r.Context().Value(localPathKeyCtx{}).(string)
	return key != "" && pathAgent(r) == "codex" && codexAppsPrefix(r.URL.Path) &&
		local(r) && !fromWSL(r) && r.Header.Get("Origin") == "" && r.Header.Get("Sec-Fetch-Site") == "" &&
		access.Caller(r.Context()).KeyID == "" && CodexSoundKey != nil &&
		subtle.ConstantTimeCompare([]byte(key), []byte(CodexSoundKey())) == 1
}

func (s *Server) codexCompanion(w http.ResponseWriter, r *http.Request) {
	if !codexAppsHere(r) || !ownOpenAISignIn(r.Header.Get("Authorization")) {
		http.NotFound(w, r)
		return
	}
	rest := strings.TrimPrefix(r.URL.EscapedPath(), codexChatGPTPath+"/")
	if rest == "" || strings.HasPrefix(rest, "ps/mcp") || !strings.HasPrefix(r.URL.EscapedPath(), codexChatGPTPath+"/") {
		http.NotFound(w, r)
		return
	}
	// Keep the host fixed, including on redirects. No gateway credentials,
	// cookies or local addresses go on to a plugin or an account endpoint.
	target, err := nativeTarget(provider.CodexBase, "backend-api/"+rest, nativeQuery(r.URL.RawQuery))
	if err != nil || !strings.HasPrefix(target.Path, codexChatGPTPath+"/") || strings.HasPrefix(target.Path, codexAppsPath) {
		http.Error(w, "invalid ChatGPT path", http.StatusBadRequest)
		return
	}
	var body []byte
	if r.Body != nil && r.Method != http.MethodGet && r.Method != http.MethodHead {
		var ok bool
		body, ok = s.requestBody(w, r, provider.Responses)
		if !ok {
			return
		}
	}
	if s.soundFile(w, r, rest, body) {
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target.String(), bytes.NewReader(body))
	if err != nil {
		http.Error(w, "invalid ChatGPT request", 400)
		return
	}
	for k, vs := range r.Header {
		if !nativeHeaderDropped(k) {
			req.Header[k] = vs
		}
	}
	req.Header.Set("Authorization", r.Header.Get("Authorization"))
	req.Header.Set("User-Agent", r.UserAgent())
	res, err := s.codexAppDo(req, provider.Provider{})
	codexAppAnswer(w, res, err)
}

// No redirect can forward a sign-in or a POST body to another service.
func (s *Server) codexAppDo(req *http.Request, p provider.Provider) (*http.Response, error) {
	return p.Do(&http.Client{
		Transport:     s.client.Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, req)
}

func (s *Server) codexAppAsk(ctx context.Context, in http.Header, p provider.Provider, method, sid string, body []byte) (*http.Response, error) {
	return s.codexAppSigned(ctx, in, p, method, "/ps/mcp", sid, body)
}

// Keep the expected sign-in through discovery, signing and any wait in
// the account queue. A live ChatGPT sign-in may change in the meantime.
type appLoginKey struct{}

func currentAppLogin() (account, workspace string) {
	user, _, _ := strings.Cut(provider.CodexSignInWho(), "\x00")
	_, workspace, _ = provider.CodexSignedInAs(appdir.CodexHome())
	if user == "" || workspace == "" {
		return "", ""
	}
	return provider.LoginID("codex", user), workspace
}

func (s *Server) codexAppSigned(ctx context.Context, in http.Header, p provider.Provider, method, path, sid string, body []byte) (*http.Response, error) {
	ctx = s.metered(p.Via(ctx), p, "")
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(provider.CodexBase, "/codex")+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for _, k := range []string{"User-Agent", "Version", "Accept", "Content-Type", "Mcp-Protocol-Version", "Last-Event-Id", "X-OpenAI-Product-Sku", "Originator", "Traceparent", "Tracestate"} {
		if v := in.Get(k); v != "" {
			req.Header.Set(k, v)
		}
	}
	if sid != "" {
		req.Header.Set(appSessionHeader, sid)
	}
	// Sign with this candidate's subscription. A JSON-RPC request is not
	// a Responses turn and does not have a model or conversation to rewrite.
	if err = p.Sign(ctx, req, provider.Responses, nil); err != nil {
		return nil, err
	}
	// Never send a session obtained for one subscriber under another's
	// credentials, including a workspace change under the same login.
	want, _ := ctx.Value(appLoginKey{}).(string)
	account, workspace := currentAppLogin()
	if account == "" || want != account+"\x00"+workspace ||
		p.AccountID() == account && req.Header.Get("Chatgpt-Account-Id") != workspace {
		return nil, errAppReply
	}
	return s.codexAppDo(req, p)
}

func codexAppAnswer(w http.ResponseWriter, res *http.Response, err error) {
	if err != nil || res == nil {
		http.Error(w, "ChatGPT did not answer", http.StatusBadGateway)
		return
	}
	defer res.Body.Close()
	passHead(w, res.Header, func(k string) bool {
		return nativeAnswerDropped[k] || k == "Location" || k == "Authorization" || k == "Www-Authenticate" ||
			k == "Proxy-Authorization" || k == "Chatgpt-Account-Id" || k == "Openai-Organization"
	})
	w.WriteHeader(res.StatusCode)
	rc := http.NewResponseController(w)
	var b [32 << 10]byte
	for {
		n, e := res.Body.Read(b[:])
		if n > 0 {
			if _, err = w.Write(b[:n]); err != nil {
				return
			}
			rc.Flush()
		}
		if e != nil {
			return
		}
	}
}

var errAppReply = errors.New("no complete ChatGPT Apps reply")

// Read only the replies whose content decides routing. A streaming
// session's GET and an ordinary tool result are copied as they arrive.
func appRead(res *http.Response, limit int64) ([]byte, error) {
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || int64(len(b)) > limit {
		return nil, errAppReply
	}
	res.Body = io.NopCloser(bytes.NewReader(b))
	return b, nil
}
