package discovery

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
)

// TLSConfig 描述服务发现客户端连接注册中心时的 TLS 配置。
type TLSConfig struct {
	Enabled            bool   `json:"enabled,omitempty" mapstructure:"enabled" yaml:"enabled,omitempty"`
	CAFile             string `json:"ca_file,omitempty" mapstructure:"ca_file" yaml:"ca_file,omitempty"`
	CertFile           string `json:"cert_file,omitempty" mapstructure:"cert_file" yaml:"cert_file,omitempty"`
	KeyFile            string `json:"key_file,omitempty" mapstructure:"key_file" yaml:"key_file,omitempty"`
	ServerName         string `json:"server_name,omitempty" mapstructure:"server_name" yaml:"server_name,omitempty"`
	InsecureSkipVerify bool   `json:"insecure_skip_verify,omitempty" mapstructure:"insecure_skip_verify" yaml:"insecure_skip_verify,omitempty"`
}

// BuildTLSConfig 根据配置构造 *tls.Config。未启用且未指定任何证书参数时返回 (nil, nil)。
func (c *TLSConfig) BuildTLSConfig() (*tls.Config, error) {
	if c == nil {
		return nil, nil
	}
	hasCertMaterial := c.CAFile != "" || c.CertFile != "" || c.KeyFile != "" || c.ServerName != "" || c.InsecureSkipVerify
	if !c.Enabled && !hasCertMaterial {
		return nil, nil
	}
	if (c.CertFile == "") != (c.KeyFile == "") {
		return nil, fmt.Errorf("tls cert_file 和 key_file 必须同时配置")
	}
	tlsCfg := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		ServerName:         c.ServerName,
		InsecureSkipVerify: c.InsecureSkipVerify, //nolint:gosec // operator explicitly requested
	}
	if c.CertFile != "" && c.KeyFile != "" {
		cert, err := tls.LoadX509KeyPair(c.CertFile, c.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("加载客户端 TLS 证书失败: %w", err)
		}
		tlsCfg.Certificates = []tls.Certificate{cert}
	}
	if c.CAFile != "" {
		pemBytes, err := os.ReadFile(c.CAFile)
		if err != nil {
			return nil, fmt.Errorf("读取 TLS CA 证书失败: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("解析 TLS CA 证书失败: %s", c.CAFile)
		}
		tlsCfg.RootCAs = pool
	}
	return tlsCfg, nil
}
