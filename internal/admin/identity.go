package admin

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gofrs/flock"
	"golang.org/x/crypto/bcrypt"
)

const (
	routesWrite   = "routes.publish"
	servicesWrite = "services.control"
	rollbackWrite = "config.rollback"
	casesWrite    = "cases.manage"
	accessWrite   = "access.manage"
)

var grants = []string{routesWrite, servicesWrite, rollbackWrite, casesWrite, accessWrite}
var builtinRoles = map[string][]string{"管理员": grants, "运维": {routesWrite, servicesWrite, rollbackWrite, casesWrite}, "只读": {}}

type account struct {
	Role     string `json:"role"`
	Disabled bool   `json:"disabled"`
	Hash     string `json:"hash"`
}

type directory struct {
	Revision string              `json:"revision"`
	Users    map[string]account  `json:"users"`
	Roles    map[string][]string `json:"roles"`
}

type principal struct {
	Name        string   `json:"name"`
	Role        string   `json:"role"`
	Permissions []string `json:"permissions"`
}

func (p principal) can(permission string) bool { return slices.Contains(p.Permissions, permission) }

type loginSession struct {
	name    string
	expires time.Time
}

type Identity struct {
	mu        sync.RWMutex
	path      string
	lock      *flock.Flock
	data      directory
	sessions  map[string]loginSession
	checks    chan struct{}
	dummyHash string
}

// OpenIdentity seeds credentials only when creating a new directory on disk.
func OpenIdentity(path, operator, password, viewer, viewerPassword string) (*Identity, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	lock := flock.New(path + ".lock")
	ok, err := lock.TryLock()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("账号库已由另一个管理端使用")
	}
	id := &Identity{path: path, lock: lock, sessions: make(map[string]loginSession), checks: make(chan struct{}, 8)}
	if err := id.load(operator, password, viewer, viewerPassword); err != nil {
		lock.Close()
		return nil, err
	}
	for _, account := range id.data.Users {
		if !account.Disabled {
			id.dummyHash = account.Hash
			break
		}
	}
	return id, nil
}

func (id *Identity) Close() error { return id.lock.Close() }
func validName(s string) bool {
	return s != "" && strings.TrimSpace(s) == s && utf8.RuneCountInString(s) <= 64 && strings.IndexFunc(s, unicode.IsControl) < 0
}

func hashPassword(password string) (string, error) {
	sum := sha256.Sum256([]byte(password))
	b, err := bcrypt.GenerateFromPassword(sum[:], bcrypt.DefaultCost)
	return string(b), err
}

func (id *Identity) load(operator, password, viewer, viewerPassword string) error {
	b, err := os.ReadFile(id.path)
	if err == nil {
		if err = json.Unmarshal(b, &id.data); err != nil {
			return err
		}
		if id.data.Revision == "" || !id.data.hasAdministrator() {
			return errors.New("账号库无有效管理员")
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if !validName(operator) || password == "" {
		return errors.New("首次启动需要有效的管理员名称和 GATEWAY_ADMIN_PASSWORD")
	}
	d := directory{Revision: rand.Text(), Users: map[string]account{}, Roles: maps.Clone(builtinRoles)}
	h, err := hashPassword(password)
	if err != nil {
		return err
	}
	d.Users[operator] = account{Role: "管理员", Hash: h}
	if viewerPassword != "" {
		if viewer == operator || !validName(viewer) {
			return errors.New("只读账号名称无效或与管理员重名")
		}
		h, err = hashPassword(viewerPassword)
		if err != nil {
			return err
		}
		d.Users[viewer] = account{Role: "只读", Hash: h}
	}
	return id.save(d)
}

func (d directory) hasAdministrator() bool {
	for _, u := range d.Users {
		if !u.Disabled && slices.Contains(d.Roles[u.Role], accessWrite) {
			return true
		}
	}
	return false
}

// Publish the in-memory revision only after its replacement file is complete.
func (id *Identity) save(d directory) error {
	f, err := os.CreateTemp(filepath.Dir(id.path), ".accounts-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(d)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(f.Name(), id.path); err != nil {
		return err
	}
	id.data = d
	return nil
}

func (id *Identity) user(name string) (principal, bool) {
	u, ok := id.data.Users[name]
	permissions, exists := id.data.Roles[u.Role]
	return principal{name, u.Role, permissions}, ok && exists && !u.Disabled
}

var errLoginBusy = errors.New("登录请求较多，请稍后重试")

func (id *Identity) verify(name, password string) (account, bool, error) {
	select {
	case id.checks <- struct{}{}:
		defer func() { <-id.checks }()
	default:
		return account{}, false, errLoginBusy
	}
	id.mu.RLock()
	u, ok := id.data.Users[name]
	id.mu.RUnlock()
	hash := u.Hash
	if !ok || u.Disabled {
		hash = id.dummyHash
	}
	sum := sha256.Sum256([]byte(password))
	valid := bcrypt.CompareHashAndPassword([]byte(hash), sum[:]) == nil
	return u, valid && ok && !u.Disabled, nil
}

func (id *Identity) passwordLogin(name, password string, browser bool) (principal, string, error) {
	u, ok, err := id.verify(name, password)
	if !ok {
		return principal{}, "", err
	}
	id.mu.Lock()
	defer id.mu.Unlock()
	p, ok := id.user(name)
	if !ok || id.data.Users[name] != u {
		return principal{}, "", nil
	}
	if !browser {
		return p, "", nil
	}
	now := time.Now()
	var oldestKey string
	var oldest time.Time
	count := 0
	for k, s := range id.sessions {
		if !now.Before(s.expires) {
			delete(id.sessions, k)
			continue
		}
		if s.name == name {
			count++
			if oldestKey == "" || s.expires.Before(oldest) {
				oldestKey, oldest = k, s.expires
			}
		}
	}
	if count >= 16 {
		delete(id.sessions, oldestKey)
	}
	key := rand.Text()
	id.sessions[key] = loginSession{name, now.Add(sessionLifetime)}
	return p, key, nil
}

type accessChange struct {
	Revision    string   `json:"revision"`
	Action      string   `json:"action"`
	Name        string   `json:"name"`
	Password    string   `json:"password"`
	Role        string   `json:"role"`
	Disabled    bool     `json:"disabled"`
	Permissions []string `json:"permissions"`
}

func (id *Identity) changeAccess(actor string, c accessChange) (int, error) {
	id.mu.Lock()
	defer id.mu.Unlock()
	p, ok := id.user(actor)
	if !ok || !p.can(accessWrite) {
		return 403, errors.New("缺少账号管理权限")
	}
	if c.Revision != id.data.Revision {
		return 409, errors.New("账号或角色已变化，请刷新后重试")
	}
	if !validName(c.Name) {
		return 400, errors.New("名称须为 1 至 64 个可显示字符，首尾不能是空格")
	}
	d := directory{Revision: rand.Text(), Roles: maps.Clone(id.data.Roles), Users: maps.Clone(id.data.Users)}
	user, userExists := d.Users[c.Name]
	_, roleExists := d.Roles[c.Name]
	switch c.Action {
	case "create_user", "update_user":
		if (c.Action == "create_user") == userExists {
			return 409, errors.New("账号已存在或已被删除")
		}
		if _, ok := d.Roles[c.Role]; !ok {
			return 400, errors.New("角色不存在")
		}
		if c.Password != "" || !userExists {
			if utf8.RuneCountInString(c.Password) < 10 || len(c.Password) > 1024 {
				return 400, errors.New("密码至少 10 个字符，最多 1024 字节")
			}
			h, err := hashPassword(c.Password)
			if err != nil {
				return 500, err
			}
			user.Hash = h
		}
		user.Role, user.Disabled = c.Role, c.Disabled
		d.Users[c.Name] = user
	case "delete_user":
		if !userExists {
			return 404, errors.New("账号不存在")
		}
		delete(d.Users, c.Name)
	case "create_role", "update_role", "delete_role":
		if _, builtin := builtinRoles[c.Name]; builtin {
			return 400, errors.New("内置角色只读")
		}
		if (c.Action == "create_role") == roleExists {
			return 409, errors.New("角色已存在或已被删除")
		}
		if c.Action == "delete_role" {
			for _, u := range d.Users {
				if u.Role == c.Name {
					return 409, errors.New("请先为使用此角色的账号分配其他角色")
				}
			}
			delete(d.Roles, c.Name)
		} else {
			for _, g := range c.Permissions {
				if !slices.Contains(grants, g) {
					return 400, fmt.Errorf("无效权限 %q", g)
				}
			}
			d.Roles[c.Name] = append([]string{}, c.Permissions...)
		}
	default:
		return 400, errors.New("未知账号管理操作")
	}
	if !d.hasAdministrator() {
		return 409, errors.New("必须保留至少一个启用的账号管理员")
	}
	if err := id.save(d); err != nil {
		return 500, errors.New("账号库保存失败")
	}
	if userExists && (c.Action == "update_user" || c.Action == "delete_user") {
		for k, s := range id.sessions {
			if s.name == c.Name {
				delete(id.sessions, k)
			}
		}
	}
	return 200, nil
}
