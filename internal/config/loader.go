package config

import (
	"fmt"
	"os"
	"strings"
	"time"

	configclient "github.com/goairix/config"
	"github.com/joho/godotenv"
	"github.com/spf13/viper"
)

// LoadResult 持有初始配置和远端监听连接。
type LoadResult = configclient.Result[Config]

var centerKeys = []string{
	"config_center.type",
	"config_center.etcd.endpoints",
	"config_center.etcd.key",
	"config_center.etcd.timeout",
	"config_center.etcd.username",
	"config_center.etcd.password",
	"config_center.etcd.allow_insecure_auth",
}

func centerEnvName(key string) string {
	return strings.ToUpper(strings.ReplaceAll(key, ".", "_"))
}

// Load 加载本地配置，并在启用配置中心时合并远端配置。
func Load(path string) (*LoadResult, error) {
	if err := LoadCenterEnv(); err != nil {
		return nil, err
	}
	return configclient.Load(path, decodeConfig)
}

// LoadCenterEnv resolves legacy configuration-center variables for both executables.
func LoadCenterEnv() error {
	// 共享库在调用网关解码器前选源，先补齐旧版 .env 使用的配置中心变量。
	_ = godotenv.Load()
	for _, key := range centerKeys {
		name := centerEnvName(key)
		legacy := os.Getenv("GATEWAY_" + name)
		if _, set := os.LookupEnv(name); set || legacy == "" {
			continue
		}
		if err := os.Setenv(name, legacy); err != nil {
			return fmt.Errorf("设置配置中心环境变量 %s: %w", name, err)
		}
	}
	return nil
}

func decodeConfig(v *viper.Viper) (*Config, error) {
	return decodeSettings(v, true)
}

func decodeSettings(v *viper.Viper, fullDocument bool) (*Config, error) {
	v.SetEnvPrefix("GATEWAY")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.AutomaticEnv()
	for _, key := range centerKeys {
		// 保证快照与选源时一致，显式的 CONFIG_CENTER_* 值优先。
		if value, ok := os.LookupEnv(centerEnvName(key)); ok {
			v.Set(key, value)
		}
	}
	for _, key := range []string{
		"server.route_prefix",
		"log.debug", "log.otlp_enabled", "log.exporter.protocol", "log.exporter.endpoint",
		"telemetry.enabled", "telemetry.service_name", "telemetry.exporter.type",
		"telemetry.exporter.protocol", "telemetry.exporter.endpoint", "telemetry.sampler.type", "telemetry.sampler.ratio",
		"metrics.enabled", "metrics.admin_traffic_enabled", "metrics.exporter.type", "metrics.exporter.protocol", "metrics.exporter.endpoint",
	} {
		_ = v.BindEnv(key)
	}
	setDefaults(v)
	cfg := &Config{}
	if err := v.Unmarshal(cfg); err != nil {
		return nil, fmt.Errorf("解析网关配置失败: %w", err)
	}
	if cfg.Discovery.Type == "static" {
		if err := validateStaticControlIDs(cfg.Discovery.Static); err != nil {
			return nil, err
		}
	}
	if err := ValidateServiceControls(cfg.ServiceControls); err != nil {
		return nil, err
	}
	if fullDocument {
		if err := cfg.validateRoutePolicies(); err != nil {
			return nil, err
		}
	}
	applyRouteDefaults(cfg)
	return cfg, nil
}

// setDefaults 设置配置默认值
func setDefaults(v *viper.Viper) {
	v.SetDefault("server.listen", ":8080")
	v.SetDefault("server.shutdown_timeout", 30*time.Second)
	v.SetDefault("server.read_header_timeout", 5*time.Second)
	v.SetDefault("server.read_timeout", 15*time.Second)
	v.SetDefault("server.write_timeout", 30*time.Second)
	v.SetDefault("server.idle_timeout", 120*time.Second)
	v.SetDefault("server.max_request_body_size", int64(10<<20)) // 默认 10 MiB，防止大请求体 OOM
	v.SetDefault("log.level", "info")
	v.SetDefault("health.path", "/health")
	v.SetDefault("rate_limit.storage", "local")
	v.SetDefault("rate_limit.algorithm", "sliding_window")
	v.SetDefault("rate_limit.max_keys", 100000)
}

// applyRouteDefaults 为路由设置默认值
func applyRouteDefaults(cfg *Config) {
	for i := range cfg.Routes {
		if cfg.Routes[i].Timeout == 0 {
			cfg.Routes[i].Timeout = 30 * time.Second
		}
		if cfg.Routes[i].LoadBalancer == "" {
			cfg.Routes[i].LoadBalancer = "round_robin"
		}
	}
}
