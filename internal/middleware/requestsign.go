package middleware

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"hash"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/goairix/gateway/internal/config"
)

const defaultRequestSignMaxBodySize int64 = 10 << 20 // 10 MiB

// ComputeRequestSignature 计算网关标准请求签名：
// HMAC(secret, METHOD + "\n" + PATH + "\n" + RAW_QUERY + "\n" + TIMESTAMP + "\n" + SHA256_HEX(BODY))。
func ComputeRequestSignature(algorithm, secret, method, path, rawQuery, timestamp string, body []byte) (string, bool) {
	hashFunc := resolveHMACAlgorithm(algorithm)
	if hashFunc == nil {
		return "", false
	}
	bodySum := sha256.Sum256(body)
	var bodyHex [sha256.Size * 2]byte
	hex.Encode(bodyHex[:], bodySum[:])

	mac := hmac.New(hashFunc, []byte(secret))
	mac.Write([]byte(method))
	mac.Write([]byte{'\n'})
	mac.Write([]byte(path))
	mac.Write([]byte{'\n'})
	mac.Write([]byte(rawQuery))
	mac.Write([]byte{'\n'})
	mac.Write([]byte(timestamp))
	mac.Write([]byte{'\n'})
	mac.Write(bodyHex[:])
	return hex.EncodeToString(mac.Sum(nil)), true
}

func resolveHMACAlgorithm(algorithm string) func() hash.Hash {
	switch strings.ToLower(strings.TrimSpace(algorithm)) {
	case "", "hmac-sha256":
		return sha256.New
	case "hmac-sha512":
		return sha512.New
	default:
		return nil
	}
}

// NewRequestSign 创建请求签名验证中间件。
// 验证流程：检查密钥与算法 -> 检查请求头 -> 验证时间戳有效期 -> 限制并读取请求体 -> 验证规范化 HMAC 签名。
func NewRequestSign(cfg config.RequestSignConfig) Middleware {
	if !cfg.Enabled {
		return func(next http.Handler) http.Handler { return next }
	}

	hashFunc := resolveHMACAlgorithm(cfg.Algorithm)
	if strings.TrimSpace(cfg.Secret) == "" || hashFunc == nil {
		return func(http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "请求签名配置无效", http.StatusInternalServerError)
			})
		}
	}

	signHeader := cfg.SignHeader
	if signHeader == "" {
		signHeader = "X-Signature"
	}
	timestampHeader := cfg.TimestampHeader
	if timestampHeader == "" {
		timestampHeader = "X-Timestamp"
	}
	expire := int64(cfg.Expire)
	if expire <= 0 {
		expire = 300
	}
	maxBody := cfg.MaxBodySize
	if maxBody <= 0 {
		maxBody = defaultRequestSignMaxBodySize
	}
	secretBytes := []byte(cfg.Secret)

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			signature := r.Header.Get(signHeader)
			timestampStr := r.Header.Get(timestampHeader)
			if signature == "" || timestampStr == "" {
				http.Error(w, "缺少签名或时间戳请求头", http.StatusForbidden)
				return
			}

			timestamp, err := strconv.ParseInt(timestampStr, 10, 64)
			if err != nil {
				http.Error(w, "时间戳格式错误", http.StatusForbidden)
				return
			}

			now := time.Now().Unix()
			if abs(now-timestamp) > expire {
				http.Error(w, "请求已过期", http.StatusForbidden)
				return
			}

			// 限制可读取的最大请求体，防止未配置 server.max_request_body_size 时的 OOM 攻击。
			var body bytes.Buffer
			if r.ContentLength > 0 {
				body.Grow(int(min(r.ContentLength, min(maxBody, 1<<20))) + bytes.MinRead)
			}
			origBody := r.Body
			limited := io.LimitReader(origBody, maxBody+1)
			n, err := body.ReadFrom(limited)
			_ = origBody.Close()
			if err != nil || n > maxBody {
				http.Error(w, "请求体超限或读取失败", http.StatusForbidden)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body.Bytes()))

			bodySum := sha256.Sum256(body.Bytes())
			var bodyHex [sha256.Size * 2]byte
			hex.Encode(bodyHex[:], bodySum[:])

			mac := hmac.New(hashFunc, secretBytes)
			mac.Write([]byte(r.Method))
			mac.Write([]byte{'\n'})
			mac.Write([]byte(r.URL.Path))
			mac.Write([]byte{'\n'})
			mac.Write([]byte(r.URL.RawQuery))
			mac.Write([]byte{'\n'})
			mac.Write([]byte(timestampStr))
			mac.Write([]byte{'\n'})
			mac.Write(bodyHex[:])
			expectedSig := hex.EncodeToString(mac.Sum(nil))

			if !hmac.Equal([]byte(signature), []byte(expectedSig)) {
				http.Error(w, "签名验证失败", http.StatusForbidden)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

func abs(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}
