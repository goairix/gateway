package admin

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/crypto/bcrypt"
)

const (
	adminAuthWindow        = time.Minute
	adminMaxAttemptsPerIP  = 10
	adminMaxTrackedAuthIPs = 4096
)

type credentials struct {
	Username     string `json:"username"`
	Password     string `json:"password,omitempty"`
	PasswordHash string `json:"password_hash,omitempty"` // 可选：直接存储 bcrypt($2a$/$2b$) 哈希，避免在 Secret 中存明文密码
}

type authRateEntry struct {
	windowStart time.Time
	count       int
}

type Identity struct {
	name         string
	passwordHash []byte
	preHashed    bool // true 表示 passwordHash 是对明文密码直接做 bcrypt，false 表示对 sha256(password) 做 bcrypt
	checks       chan struct{}
	mu           sync.Mutex
	sessions     map[string]time.Time
	attempts     map[string]*authRateEntry
}

// OpenIdentity reads the mounted account once. The file and its directory can be read-only.
func OpenIdentity(path string) (*Identity, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var cfg credentials
	dec := json.NewDecoder(file)
	dec.DisallowUnknownFields()
	if dec.Decode(&cfg) != nil || dec.Decode(&struct{}{}) != io.EOF {
		return nil, errors.New("账号配置须为只含 username 与 password/password_hash 的 JSON 对象")
	}
	if cfg.Username == "" || strings.TrimSpace(cfg.Username) != cfg.Username || strings.IndexFunc(cfg.Username, unicode.IsControl) >= 0 {
		return nil, errors.New("管理员名称或密码无效")
	}
	hasPlain := strings.TrimSpace(cfg.Password) != ""
	hasHash := strings.TrimSpace(cfg.PasswordHash) != ""
	if hasPlain == hasHash {
		return nil, errors.New("管理员密码配置无效：请二选一提供 password 或 password_hash")
	}

	var hash []byte
	var preHashed bool
	if hasHash {
		if _, err := bcrypt.Cost([]byte(cfg.PasswordHash)); err != nil {
			return nil, errors.New("管理员 password_hash 不是有效的 bcrypt 哈希")
		}
		hash = []byte(cfg.PasswordHash)
		preHashed = true
	} else {
		sum := sha256.Sum256([]byte(cfg.Password))
		hash, err = bcrypt.GenerateFromPassword(sum[:], bcrypt.DefaultCost)
		if err != nil {
			return nil, err
		}
	}

	return &Identity{
		name:         cfg.Username,
		passwordHash: hash,
		preHashed:    preHashed,
		checks:       make(chan struct{}, 8),
		sessions:     make(map[string]time.Time),
		attempts:     make(map[string]*authRateEntry),
	}, nil
}

func (id *Identity) isLockedOut(clientIP string) bool {
	if clientIP == "" {
		return false
	}
	now := time.Now()
	id.mu.Lock()
	defer id.mu.Unlock()
	entry, ok := id.attempts[clientIP]
	if !ok {
		return false
	}
	if now.Sub(entry.windowStart) >= adminAuthWindow {
		delete(id.attempts, clientIP)
		return false
	}
	return entry.count >= adminMaxAttemptsPerIP
}

func (id *Identity) recordFailure(clientIP string) {
	if clientIP == "" {
		return
	}
	now := time.Now()
	id.mu.Lock()
	defer id.mu.Unlock()
	if id.attempts == nil {
		id.attempts = make(map[string]*authRateEntry)
	}
	if entry, ok := id.attempts[clientIP]; ok {
		if now.Sub(entry.windowStart) >= adminAuthWindow {
			entry.windowStart = now
			entry.count = 1
			return
		}
		entry.count++
		return
	}
	if len(id.attempts) >= adminMaxTrackedAuthIPs {
		var oldestKey string
		var oldestTime time.Time
		for k, e := range id.attempts {
			if now.Sub(e.windowStart) >= adminAuthWindow {
				delete(id.attempts, k)
				continue
			}
			if oldestKey == "" || e.windowStart.Before(oldestTime) {
				oldestKey = k
				oldestTime = e.windowStart
			}
		}
		// 达到容量上限时淘汰最旧条目而非全局锁死合法管理员，防止随机源 IP 洪泛导致 DoS。
		if len(id.attempts) >= adminMaxTrackedAuthIPs && oldestKey != "" {
			delete(id.attempts, oldestKey)
		}
	}
	id.attempts[clientIP] = &authRateEntry{windowStart: now, count: 1}
}

func (id *Identity) clearFailures(clientIP string) {
	if clientIP == "" {
		return
	}
	id.mu.Lock()
	delete(id.attempts, clientIP)
	id.mu.Unlock()
}

func (id *Identity) verify(name, password string) (bool, error) {
	return id.verifyForIP("", name, password)
}

func (id *Identity) verifyForIP(remoteAddr, name, password string) (bool, error) {
	clientIP := remoteAddr
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		clientIP = host
	}
	if id.isLockedOut(clientIP) {
		return false, errors.New("登录尝试过于频繁，请稍后重试")
	}

	select {
	case id.checks <- struct{}{}:
		defer func() { <-id.checks }()
	default:
		return false, errors.New("登录请求较多，请稍后重试")
	}
	var valid bool
	if id.preHashed {
		valid = bcrypt.CompareHashAndPassword(id.passwordHash, []byte(password)) == nil
	} else {
		sum := sha256.Sum256([]byte(password))
		valid = bcrypt.CompareHashAndPassword(id.passwordHash, sum[:]) == nil
	}
	authenticated := valid && name == id.name
	if authenticated {
		id.clearFailures(clientIP)
	} else {
		id.recordFailure(clientIP)
	}
	return authenticated, nil
}

func (id *Identity) newSession() string {
	id.mu.Lock()
	defer id.mu.Unlock()
	now := time.Now()
	var oldest string
	for key, expiry := range id.sessions {
		if !now.Before(expiry) {
			delete(id.sessions, key)
			continue
		}
		if oldest == "" || expiry.Before(id.sessions[oldest]) {
			oldest = key
		}
	}
	if len(id.sessions) >= 16 {
		delete(id.sessions, oldest)
	}
	key := rand.Text()
	id.sessions[key] = now.Add(sessionLifetime)
	return key
}
