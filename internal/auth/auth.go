package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"sync"
	"time"
)

const sessionTTL = 24 * time.Hour

// Login rate limiting: at most loginMaxPerWindow POST /login attempts per
// client address per loginWindow (M1). The cap is generous enough for
// fat-fingering a password but stops online brute-force against an 8-char
// password.
const (
	loginMaxPerWindow = 10
	loginWindow       = time.Minute
)

type Manager struct {
	mu       sync.Mutex
	password string
	sessions map[string]time.Time // token -> expiry
	login    map[string]*loginBucket
}

type loginBucket struct {
	count int
	reset time.Time
}

func NewManager(password string) *Manager {
	return &Manager{
		password: password,
		sessions: make(map[string]time.Time),
		login:    make(map[string]*loginBucket),
	}
}

// LoginAllowed reports whether the client identified by addr may attempt
// another login right now. It consumes one attempt from the fixed window.
func (m *Manager) LoginAllowed(addr string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	b, ok := m.login[addr]
	if !ok || now.After(b.reset) {
		b = &loginBucket{count: 0, reset: now.Add(loginWindow)}
		m.login[addr] = b
	}
	if b.count >= loginMaxPerWindow {
		return false
	}
	b.count++
	return true
}

// CheckPassword returns true if the submitted password matches.
func (m *Manager) CheckPassword(submitted string) bool {
	a := []byte(m.password)
	b := []byte(submitted)
	return subtle.ConstantTimeCompare(a, b) == 1
}

// CreateSession mints a random session token and stores it.
func (m *Manager) CreateSession() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	token := hex.EncodeToString(buf)
	m.mu.Lock()
	m.sessions[token] = time.Now().Add(sessionTTL)
	m.mu.Unlock()
	return token, nil
}

// SweepExpired removes expired session tokens (M4). ValidateSession already
// evicts a token lazily when it is presented, but tokens that are never
// presented again (browser closed, laptop asleep) would otherwise leak
// map entries — one per login — for the lifetime of the process.
func (m *Manager) SweepExpired() {
	now := time.Now()
	m.mu.Lock()
	for tok, exp := range m.sessions {
		if now.After(exp) {
			delete(m.sessions, tok)
		}
	}
	m.mu.Unlock()
}

// ValidateSession returns true and refreshes TTL if the token is valid.
func (m *Manager) ValidateSession(token string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	exp, ok := m.sessions[token]
	if !ok || time.Now().After(exp) {
		delete(m.sessions, token)
		return false
	}
	m.sessions[token] = time.Now().Add(sessionTTL)
	return true
}

// DeleteSession removes a session token.
func (m *Manager) DeleteSession(token string) {
	m.mu.Lock()
	delete(m.sessions, token)
	m.mu.Unlock()
}
