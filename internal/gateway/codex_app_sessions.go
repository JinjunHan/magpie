package gateway

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"sync"
	"time"
)

// The local session id is opaque, including for a stateless upstream.
// Short-lived, bounded memory only. No access token, audio, prompt or
// download URL belongs here. A job can outlive the Apps connection.
type codexAppSessions struct {
	mu   sync.Mutex
	open map[string]*codexAppSession
	jobs map[soundRef]soundJob
}

type codexAppSession struct {
	login, upstream string
	until           time.Time
	mu              sync.Mutex
	sound           soundSeat
}

type soundSeat struct {
	account, sid, version string
	tools                 []json.RawMessage
}

func (a *codexAppSessions) start(login, sid string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.open == nil {
		a.open = make(map[string]*codexAppSession)
	}
	now := time.Now()
	var oldest string
	for k, v := range a.open {
		if !now.Before(v.until) {
			delete(a.open, k)
			continue
		}
		if oldest == "" || v.until.Before(a.open[oldest].until) {
			oldest = k
		}
	}
	if len(a.open) >= 256 {
		delete(a.open, oldest)
	}
	key := rand.Text()
	a.open[key] = &codexAppSession{login: login, upstream: sid, until: now.Add(time.Hour)}
	return key
}

func (a *codexAppSessions) find(login, key string, close bool) *codexAppSession {
	a.mu.Lock()
	defer a.mu.Unlock()
	v := a.open[key]
	if v == nil || v.login != login {
		return nil
	}
	now := time.Now()
	if !now.Before(v.until) {
		delete(a.open, key)
		return nil
	}
	if close {
		delete(a.open, key)
	} else {
		v.until = now.Add(time.Hour)
	}
	return v
}

// The sign-in, account and any registration stay local. A task can be
// polled in a later session. A continuation file is usable only after
// ChatGPT confirmed it and only with the download URL it returned.
type soundRef struct{ login, kind, id string }

type soundJob struct {
	account  string
	download [32]byte
	until    time.Time
}

func (a *codexAppSessions) lookup(ref soundRef) soundJob {
	a.mu.Lock()
	defer a.mu.Unlock()
	j := a.jobs[ref]
	if !time.Now().Before(j.until) {
		return soundJob{}
	}
	return j
}

func (a *codexAppSessions) remember(ref soundRef, account, download string) {
	if ref.id == "" || len(ref.id) > 512 {
		return
	}
	j := soundJob{account: account, until: time.Now().Add(24 * time.Hour)}
	if download != "" {
		j.download = sha256.Sum256([]byte(download))
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.jobs == nil {
		a.jobs = make(map[soundRef]soundJob)
	}
	now := time.Now()
	if old, ok := a.jobs[ref]; ok && old.account != account && ref.kind != "thread" && now.Before(old.until) {
		// A collision must not transfer ownership of an existing task.
		j.account = ""
	}
	if len(a.jobs) >= 4096 {
		var oldest soundRef
		for k, v := range a.jobs {
			if !now.Before(v.until) {
				delete(a.jobs, k)
				continue
			}
			if oldest.id == "" || v.until.Before(a.jobs[oldest].until) {
				oldest = k
			}
		}
		if len(a.jobs) >= 4096 {
			delete(a.jobs, oldest)
		}
	}
	a.jobs[ref] = j
}
