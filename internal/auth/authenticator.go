// Package auth 提供网关统一认证抽象与可插拔驱动注册表。
//
// 内置驱动：jwt、api_key、oauth2。
// 项目派生的网关仓库只需在本包下新增一个 .go 文件，实现 Authenticator 与 Driver 接口
// 并在 init() 中调用 Register("<type>", driver) 即可接入专属认证方式，无需修改配置、路由或中间件主流程。
package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/textproto"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/go-viper/mapstructure/v2"
	"github.com/goairix/gateway/internal/config"
	"golang.org/x/net/http/httpguts"
)

// 标准认证错误哨兵，供中间件映射统一 HTTP 状态码。
var (
	ErrUnauthorized = errors.New("认证失败")
	ErrForbidden    = errors.New("无权访问")
	ErrUnavailable  = errors.New("认证服务不可用")
)

// StatusError 允许自定义认证驱动返回精确的 HTTP 状态码、错误消息或自定义响应体（例如项目标准 JSON 错误码）。
type StatusError struct {
	Code        int
	Message     string
	ContentType string
	Body        []byte
}

func (e *StatusError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return http.StatusText(e.Code)
}

// Identity 表示单次请求认证通过后的可信身份上下文。
type Identity struct {
	// Subject 可选主体标识（例如用户 ID、应用 ID）。
	Subject string
	// Claims 验签/验证后的可信声明，中间件会自动写入请求 Context（供 key_by=claim 限流读取，防客户端伪造）。
	Claims map[string]string
	// Headers 认证通过后需要注入上游的受控请求头（中间件会校验头名/头值合法性，并在入口先行清洗同名入站头）。
	Headers map[string]string
}

// Authenticator 统一认证器接口。
type Authenticator interface {
	// Authenticate 校验入站请求凭据：
	// - 返回 (*Identity, nil)：认证通过；
	// - 返回 (nil, nil)：请求未提供凭据（由中间件按 optional/required 决定放行或返回 401）；
	// - 返回 (nil, err)：认证失败（按 StatusError / ErrForbidden / ErrUnavailable / ErrUnauthorized 响应）。
	Authenticate(r *http.Request) (*Identity, error)

	// ManagedHeaders 返回所有可能由该认证器注入的上游请求头列表。
	// 中间件在入口无条件删除这些入站头（无论路由鉴权模式是 none/optional/required），防止客户端伪造可信身份头。
	ManagedHeaders() []string
}

// CacheBypassProvider 是可选扩展接口：声明该认证器读取凭据所依赖的入站请求头，
// 响应缓存中间件会自动绕过携带这些头的请求，防止跨用户缓存泄露。
type CacheBypassProvider interface {
	BypassCacheHeaders() []string
}

// Closer 是可选扩展接口：认证器若持有连接池（如 HTTP/Redis/DB 客户端），可在配置热更新或网关停机时释放资源。
type Closer interface {
	Close() error
}

// Driver 认证驱动工厂，负责配置校验与认证器构造。
type Driver interface {
	// Validate 校验 AuthSchemeConfig 是否完整可用（用于启动加载、热更新校验与管理端展示）。
	Validate(scheme config.AuthSchemeConfig) error
	// Build 根据配置构造 Authenticator 实例（每次加载/热更新按路由构建）。
	Build(scheme config.AuthSchemeConfig) (Authenticator, error)
}

var (
	registryMu sync.RWMutex
	drivers    = make(map[string]Driver)
)

// ClaimsSupportDriver 是可选扩展接口，允许驱动显式声明是否产生可信 Claims（默认 true）。
type ClaimsSupportDriver interface {
	SupportsClaims() bool
}

// Register 按 schemeType 注册认证驱动，并自动向配置层同步校验器。
// 一般在各认证驱动文件的 init() 中调用。
func Register(schemeType string, driver Driver) {
	key := strings.ToLower(strings.TrimSpace(schemeType))
	if key == "" {
		panic("auth: schemeType 不能为空")
	}
	if driver == nil {
		panic("auth: driver 不能为空")
	}
	registryMu.Lock()
	drivers[key] = driver
	registryMu.Unlock()

	supportsClaims := true
	if csd, ok := driver.(ClaimsSupportDriver); ok {
		supportsClaims = csd.SupportsClaims()
	}
	config.RegisterAuthValidator(key, func(scheme config.AuthSchemeConfig) bool {
		return driver.Validate(scheme) == nil
	}, supportsClaims)
}

// Build 根据配置查找已注册驱动并构建 Authenticator 实例。
func Build(scheme config.AuthSchemeConfig) (Authenticator, error) {
	key := strings.ToLower(strings.TrimSpace(scheme.Type))
	if key == "" {
		return nil, errors.New("认证方案 type 不能为空")
	}
	registryMu.RLock()
	driver, ok := drivers[key]
	registryMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("未注册的认证方案类型: %s", scheme.Type)
	}
	return driver.Build(scheme)
}

// Validate 使用已注册驱动校验认证方案配置。
func Validate(scheme config.AuthSchemeConfig) error {
	key := strings.ToLower(strings.TrimSpace(scheme.Type))
	if key == "" {
		return errors.New("认证方案 type 不能为空")
	}
	registryMu.RLock()
	driver, ok := drivers[key]
	registryMu.RUnlock()
	if !ok {
		return fmt.Errorf("未注册的认证方案类型: %s", scheme.Type)
	}
	return driver.Validate(scheme)
}

// RegisteredTypes 返回当前所有已注册的认证类型名（有序）。
func RegisteredTypes() []string {
	registryMu.RLock()
	out := make([]string, 0, len(drivers))
	for k := range drivers {
		out = append(out, k)
	}
	registryMu.RUnlock()
	slices.Sort(out)
	return out
}

// DecodeOptions 将自定义认证方案在 YAML 中填写的配置段解码到强类型结构体中。
//
// 支持两种 YAML 写法：
//  1. 按类型名嵌套子块（推荐，与内置 jwt/api_key/oauth2 风格一致）：
//     my_sso:
//       type: my_sso
//       my_sso:
//         endpoint: "..."
//  2. 直接平铺在 auth_schemes.<name> 下：
//     my_sso:
//       type: my_sso
//       endpoint: "..."
func DecodeOptions(scheme config.AuthSchemeConfig, dst any) error {
	if len(scheme.Options) == 0 {
		return nil
	}
	raw := any(scheme.Options)
	if sub, ok := scheme.Options[strings.ToLower(strings.TrimSpace(scheme.Type))]; ok && isMapValue(sub) {
		raw = sub
	} else if sub, ok := scheme.Options[scheme.Type]; ok && isMapValue(sub) {
		raw = sub
	}
	decoder, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{
		DecodeHook: mapstructure.ComposeDecodeHookFunc(
			mapstructure.StringToTimeDurationHookFunc(),
			mapstructure.StringToSliceHookFunc(","),
		),
		WeaklyTypedInput: true,
		Result:           dst,
	})
	if err != nil {
		return err
	}
	return decoder.Decode(raw)
}

func isMapValue(v any) bool {
	if v == nil {
		return false
	}
	return reflect.TypeOf(v).Kind() == reflect.Map
}

// FormatClaimValue 将任意 JSON/JWT claim 安全格式化为合法 HTTP 请求头值。
// 跳过 nil 与含非法控制字符（如 \r\n）的值，大整数不转为科学计数法。
func FormatClaimValue(val any) (string, bool) {
	if val == nil {
		return "", false
	}
	var s string
	switch v := val.(type) {
	case string:
		s = v
	case json.Number:
		s = v.String()
	case bool:
		s = strconv.FormatBool(v)
	case float64:
		if v == float64(int64(v)) {
			s = strconv.FormatInt(int64(v), 10)
		} else {
			s = strconv.FormatFloat(v, 'f', -1, 64)
		}
	default:
		s = fmt.Sprintf("%v", v)
	}
	if s == "" || !httpguts.ValidHeaderFieldValue(s) {
		return "", false
	}
	return s, true
}

// BuildIdentityFromClaims 根据原始 claims 映射与 ClaimsToHeaders 规则构造标准 *Identity。
func BuildIdentityFromClaims(rawClaims map[string]any, mapping map[string]string) *Identity {
	id := &Identity{
		Claims:  make(map[string]string, len(rawClaims)+len(mapping)),
		Headers: make(map[string]string, len(mapping)),
	}
	for claimKey, val := range rawClaims {
		if formatted, ok := FormatClaimValue(val); ok {
			id.Claims[claimKey] = formatted
		}
	}
	if sub, ok := id.Claims["sub"]; ok {
		id.Subject = sub
	}
	for claimKey, headerKey := range mapping {
		val, exists := rawClaims[claimKey]
		if !exists {
			continue
		}
		formatted, ok := FormatClaimValue(val)
		if !ok {
			continue
		}
		id.Headers[headerKey] = formatted
		id.Claims[textproto.CanonicalMIMEHeaderKey(headerKey)] = formatted
	}
	return id
}

func collectMappedHeaders(m map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for _, h := range m {
		if h != "" {
			out = append(out, h)
		}
	}
	return out
}
