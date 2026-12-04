package admin

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/crypto/bcrypt"
)

type credentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type Identity struct {
	name         string
	passwordHash []byte
	checks       chan struct{}
	mu           sync.Mutex
	sessions     map[string]time.Time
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
		return nil, errors.New("账号配置须为只含 username 和 password 的 JSON 对象")
	}
	if cfg.Username == "" || strings.TrimSpace(cfg.Username) != cfg.Username || strings.IndexFunc(cfg.Username, unicode.IsControl) >= 0 || strings.TrimSpace(cfg.Password) == "" {
		return nil, errors.New("管理员名称或密码无效")
	}
	sum := sha256.Sum256([]byte(cfg.Password))
	hash, err := bcrypt.GenerateFromPassword(sum[:], bcrypt.DefaultCost)
	if err != nil {
		return nil, err
	}
	return &Identity{name: cfg.Username, passwordHash: hash, checks: make(chan struct{}, 8), sessions: make(map[string]time.Time)}, nil
}

func (id *Identity) verify(name, password string) (bool, error) {
	select {
	case id.checks <- struct{}{}:
		defer func() { <-id.checks }()
	default:
		return false, errors.New("登录请求较多，请稍后重试")
	}
	sum := sha256.Sum256([]byte(password))
	valid := bcrypt.CompareHashAndPassword(id.passwordHash, sum[:]) == nil
	return valid && name == id.name, nil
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
