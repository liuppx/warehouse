package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/spf13/pflag"
	"gopkg.in/yaml.v3"
)

// Loader 配置加载器
type Loader struct {
	defaultConfig *Config
}

// NewLoader 创建配置加载器
func NewLoader() *Loader {
	return &Loader{
		defaultConfig: DefaultConfig(),
	}
}

// Load 加载配置
func (l *Loader) Load(configFile string, flags *pflag.FlagSet) (*Config, error) {
	config := l.defaultConfig

	// 1. 从文件加载
	if configFile != "" {
		if err := l.LoadFromFile(configFile, config); err != nil {
			return nil, fmt.Errorf("failed to load config file: %w", err)
		}
	}

	// 2. 从命令行参数覆盖
	if flags != nil {
		l.overrideFromFlags(config, flags)
	}

	// 3. 从环境变量覆盖
	l.overrideFromEnv(config)

	// 4. 验证配置
	if err := l.validate(config); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}

	return config, nil
}

// loadFromFile 从文件加载配置
func (l *Loader) LoadFromFile(filename string, config *Config) error {
	data, err := os.ReadFile(filename)
	if err != nil {
		return err
	}

	return yaml.Unmarshal(data, config)
}

// overrideFromFlags 从命令行参数覆盖配置
func (l *Loader) overrideFromFlags(config *Config, flags *pflag.FlagSet) {
	if flags.Changed("address") {
		config.Server.Address, _ = flags.GetString("address")
	}
	if flags.Changed("port") {
		config.Server.Port, _ = flags.GetInt("port")
	}
	if flags.Changed("tls") {
		config.Server.TLS, _ = flags.GetBool("tls")
	}
	if flags.Changed("cert") {
		config.Server.CertFile, _ = flags.GetString("cert")
	}
	if flags.Changed("key") {
		config.Server.KeyFile, _ = flags.GetString("key")
	}
	if flags.Changed("prefix") {
		config.WebDAV.Prefix, _ = flags.GetString("prefix")
	}
	if flags.Changed("directory") {
		config.WebDAV.Directory, _ = flags.GetString("directory")
	}
}

// overrideFromEnv 从环境变量覆盖配置
func (l *Loader) overrideFromEnv(config *Config) {
	if v := os.Getenv("WEBDAV_ADDRESS"); v != "" {
		config.Server.Address = v
	}
	if v := os.Getenv("WEBDAV_PORT"); v != "" {
		if port, err := strconv.Atoi(v); err == nil {
			config.Server.Port = port
		}
	}
	if v := os.Getenv("WEBDAV_NODE_ID"); v != "" {
		config.Node.ID = v
	}
	if v := os.Getenv("WEBDAV_NODE_ROLE"); v != "" {
		config.Node.Role = v
	}
	if v := os.Getenv("WEBDAV_NODE_ADVERTISE_URL"); v != "" {
		config.Node.AdvertiseURL = v
	}
	if v := os.Getenv("WEBDAV_NODE_FORWARDING_SECRET"); v != "" {
		config.Node.ForwardingSecret = v
	}
	if v, ok := os.LookupEnv("WEBDAV_NODE_REPLICA_DIRECTORY"); ok {
		config.Node.ReplicaDirectory = v
	}
	if v := os.Getenv("WEBDAV_QUOTA_AUTO_RECONCILE_ENABLED"); v != "" {
		config.Quota.AutoReconcileEnabled = parseEnvBool(v)
	}
	if v := os.Getenv("WEBDAV_QUOTA_AUTO_RECONCILE_INTERVAL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			config.Quota.AutoReconcileInterval = d
		}
	}
	if v := os.Getenv("WEBDAV_QUOTA_AUTO_RECONCILE_BATCH_SIZE"); v != "" {
		if size, err := strconv.Atoi(v); err == nil {
			config.Quota.AutoReconcileBatchSize = size
		}
	}
	if v := os.Getenv("WEBDAV_QUOTA_AUTO_RECONCILE_BATCH_PAUSE"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			config.Quota.AutoReconcileBatchPause = d
		}
	}
	if v := os.Getenv("WAREHOUSE_S3_ENABLED"); v != "" {
		// Environment variables intentionally override the YAML deployment default.
		config.S3.Enabled = parseEnvBool(v)
	}
	if v := os.Getenv("WAREHOUSE_S3_ADDRESS"); v != "" {
		config.S3.Address = v
	}
	if v := os.Getenv("WAREHOUSE_S3_PORT"); v != "" {
		if port, err := strconv.Atoi(v); err == nil {
			config.S3.Port = port
		}
	}
	if v := os.Getenv("WAREHOUSE_S3_TLS"); v != "" {
		config.S3.TLS = parseEnvBool(v)
	}
	if v := os.Getenv("WAREHOUSE_S3_CERT_FILE"); v != "" {
		config.S3.CertFile = v
	}
	if v := os.Getenv("WAREHOUSE_S3_KEY_FILE"); v != "" {
		config.S3.KeyFile = v
	}
	if v := os.Getenv("WAREHOUSE_S3_REGION"); v != "" {
		config.S3.Region = v
	}
	if v := os.Getenv("WEBDAV_PREFIX"); v != "" {
		config.WebDAV.Prefix = v
	}
	if v := os.Getenv("WEBDAV_DIRECTORY"); v != "" {
		config.WebDAV.Directory = v
	}
	if v := os.Getenv("WEBDAV_AUTO_CREATE_DIRECTORY"); v != "" {
		config.WebDAV.AutoCreateDirectory = parseEnvBool(v)
	}
	if v := os.Getenv("WEBDAV_BEHIND_PROXY"); v != "" {
		config.Security.BehindProxy = parseEnvBool(v)
	}
	if v := os.Getenv("WEBDAV_DB_HOST"); v != "" {
		config.Database.Host = v
	}
	if v := os.Getenv("WEBDAV_DB_PORT"); v != "" {
		if port, err := strconv.Atoi(v); err == nil {
			config.Database.Port = port
		}
	}
	if v := os.Getenv("WEBDAV_DB_NAME"); v != "" {
		config.Database.Database = v
	}
	if v := os.Getenv("WEBDAV_DB_USER"); v != "" {
		config.Database.Username = v
	}
	if v := os.Getenv("WEBDAV_DB_PASSWORD"); v != "" {
		config.Database.Password = v
	}
	if v := os.Getenv("WEBDAV_DB_SSL_MODE"); v != "" {
		config.Database.SSLMode = v
	}
	if v := os.Getenv("WEBDAV_JWT_SECRET"); v != "" {
		config.Web3.JWTSecret = v
	}
	if v := os.Getenv("WEBDAV_UCAN_ENABLED"); v != "" {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "1", "true", "yes", "on":
			config.Web3.UCAN.Enabled = true
		default:
			config.Web3.UCAN.Enabled = false
		}
	}
	if v := os.Getenv("WEBDAV_UCAN_AUDIENCE"); v != "" {
		config.Web3.UCAN.Audience = v
	}
	if v := os.Getenv("WEBDAV_UCAN_RESOURCE"); v != "" {
		config.Web3.UCAN.RequiredResource = v
	}
	if v := os.Getenv("WEBDAV_UCAN_ACTION"); v != "" {
		config.Web3.UCAN.RequiredAction = v
	}
	if v := os.Getenv("WEBDAV_UCAN_APP_SCOPE_PATH_PREFIX"); v != "" {
		config.Web3.UCAN.AppScope.PathPrefix = v
	}
	if v := os.Getenv("WEBDAV_ADMIN_ADDRESSES"); v != "" {
		config.Security.AdminAddresses = strings.Split(v, ",")
	}

}

func parseEnvBool(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// validate 验证配置
func (l *Loader) validate(config *Config) error {
	l.normalizeAdminAddresses(config)
	if err := l.validateDeprecatedReplication(config); err != nil {
		return fmt.Errorf("deprecated configuration: %w", err)
	}
	if err := validateSharedLoginState(config); err != nil {
		return err
	}

	if err := l.validateServer(config); err != nil {
		return fmt.Errorf("server config: %w", err)
	}
	if err := l.validateNode(config); err != nil {
		return fmt.Errorf("node config: %w", err)
	}
	if err := l.validateQuota(config); err != nil {
		return fmt.Errorf("quota config: %w", err)
	}
	if err := l.validateS3(config); err != nil {
		return fmt.Errorf("s3 config: %w", err)
	}
	if err := l.validateWebDAV(config); err != nil {
		return fmt.Errorf("webdav config: %w", err)
	}
	if err := l.validateWeb3(config); err != nil {
		return fmt.Errorf("web3 config: %w", err)
	}
	if err := l.validateIdentity(config); err != nil {
		return fmt.Errorf("identity config: %w", err)
	}
	if err := l.validateIntegrations(config); err != nil {
		return fmt.Errorf("integrations config: %w", err)
	}
	if err := l.validateEmail(config); err != nil {
		return fmt.Errorf("email config: %w", err)
	}
	if err := l.validateDatabase(config); err != nil {
		return fmt.Errorf("database config: %w", err)
	}
	return nil
}

func (l *Loader) validateIntegrations(config *Config) error {
	integrations := &config.Integrations
	integrations.PublicURL = strings.TrimRight(strings.TrimSpace(integrations.PublicURL), "/")
	if len(integrations.Clients) == 0 {
		return nil
	}
	publicURL, err := url.Parse(integrations.PublicURL)
	if err != nil || publicURL.Host == "" || publicURL.User != nil || (publicURL.Scheme != "https" && publicURL.Scheme != "http") || publicURL.Path != "" || publicURL.RawQuery != "" || publicURL.Fragment != "" {
		return errors.New("public_url must be an absolute HTTP(S) origin without a path")
	}
	if publicURL.Scheme != "https" && publicURL.Hostname() != "localhost" && publicURL.Hostname() != "127.0.0.1" {
		return errors.New("public_url must use HTTPS outside localhost")
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(integrations.ExchangeMasterKey))
	if err != nil || len(key) != 32 {
		return errors.New("integrations.exchange_master_key must be a base64-encoded 32-byte AES key in config.yaml")
	}
	seenClients := make(map[string]struct{}, len(integrations.Clients))
	for index := range integrations.Clients {
		client := &integrations.Clients[index]
		client.ID = strings.TrimSpace(client.ID)
		client.Name = strings.TrimSpace(client.Name)
		if client.ID == "" || client.Name == "" {
			return errors.New("each client requires id and name")
		}
		for _, character := range client.ID {
			if !(character >= 'a' && character <= 'z') && !(character >= '0' && character <= '9') && character != '.' {
				return fmt.Errorf("client id %q must contain lowercase letters, digits, or dots", client.ID)
			}
		}
		if _, exists := seenClients[client.ID]; exists {
			return fmt.Errorf("duplicate client id %q", client.ID)
		}
		seenClients[client.ID] = struct{}{}
		secretHash, decodeErr := base64.StdEncoding.DecodeString(strings.TrimSpace(client.SecretHash))
		if decodeErr != nil || len(secretHash) != 32 {
			return fmt.Errorf("client %q secret_hash must be a base64-encoded SHA-256 digest", client.ID)
		}
		if len(client.RedirectURIs) == 0 {
			return fmt.Errorf("client %q requires at least one redirect URI", client.ID)
		}
		seenRedirects := map[string]struct{}{}
		for _, rawRedirect := range client.RedirectURIs {
			redirect, parseErr := url.Parse(strings.TrimSpace(rawRedirect))
			if parseErr != nil || redirect.Host == "" || redirect.User != nil || redirect.Fragment != "" || (redirect.Scheme != "https" && redirect.Scheme != "http") {
				return fmt.Errorf("client %q has an invalid redirect URI", client.ID)
			}
			if redirect.Scheme != "https" && redirect.Hostname() != "localhost" && redirect.Hostname() != "127.0.0.1" {
				return fmt.Errorf("client %q redirect URI must use HTTPS outside localhost", client.ID)
			}
			if _, exists := seenRedirects[rawRedirect]; exists {
				return fmt.Errorf("client %q has a duplicate redirect URI", client.ID)
			}
			seenRedirects[rawRedirect] = struct{}{}
		}
		if len(client.AllowedScopes) == 0 {
			return fmt.Errorf("client %q requires at least one allowed scope", client.ID)
		}
		seenScopes := map[string]struct{}{}
		for _, scope := range client.AllowedScopes {
			if scope != "asset:read" && scope != "asset:write" {
				return fmt.Errorf("client %q has unsupported scope %q", client.ID, scope)
			}
			if _, exists := seenScopes[scope]; exists {
				return fmt.Errorf("client %q has duplicate scope %q", client.ID, scope)
			}
			seenScopes[scope] = struct{}{}
		}
	}
	return nil
}

func validateSharedLoginState(config *Config) error {
	config.Redis.URL = strings.TrimSpace(config.Redis.URL)
	if config.Redis.URL == "" {
		return nil
	}
	u, err := url.Parse(config.Redis.URL)
	if err != nil || (u.Scheme != "redis" && u.Scheme != "rediss") || u.Hostname() == "" {
		return errors.New("redis.url must be a redis:// or rediss:// URL")
	}
	if _, err := redis.ParseURL(config.Redis.URL); err != nil {
		return errors.New("redis.url is invalid")
	}
	config.Redis.KeyPrefix = strings.TrimSpace(config.Redis.KeyPrefix)
	if config.Redis.KeyPrefix == "" {
		return errors.New("redis.key_prefix is required when shared login state is configured")
	}
	return nil
}

func (l *Loader) validateQuota(config *Config) error {
	if config.Quota.NotificationThresholdPercent <= 0 || config.Quota.NotificationThresholdPercent > 100 {
		return errors.New("quota.notification_threshold_percent must be greater than 0 and less than or equal to 100")
	}
	if !config.Quota.AutoReconcileEnabled {
		return nil
	}
	if config.Quota.AutoReconcileInterval <= 0 {
		return errors.New("quota.auto_reconcile_interval must be greater than zero when auto_reconcile_enabled is true")
	}
	if config.Quota.AutoReconcileBatchSize <= 0 {
		return errors.New("quota.auto_reconcile_batch_size must be greater than zero when auto_reconcile_enabled is true")
	}
	if config.Quota.AutoReconcileBatchPause < 0 {
		return errors.New("quota.auto_reconcile_batch_pause must be greater than or equal to zero")
	}
	return nil
}

func (l *Loader) validateS3(config *Config) error {
	s3 := &config.S3
	s3.Address = strings.TrimSpace(s3.Address)
	if s3.Address == "" {
		s3.Address = "127.0.0.1"
	}
	if s3.Port < 1 || s3.Port > 65535 {
		return errors.New("invalid port number")
	}
	if s3.Port == config.Server.Port {
		return errors.New("s3 port must be different from server port")
	}
	s3.Region = strings.TrimSpace(s3.Region)
	if s3.Region == "" {
		s3.Region = "us-east-1"
	}
	if s3.TLS {
		if s3.CertFile == "" || s3.KeyFile == "" {
			return errors.New("cert_file and key_file are required when TLS is enabled")
		}
		if _, err := os.Stat(s3.CertFile); err != nil {
			return fmt.Errorf("s3 cert file not found: %w", err)
		}
		if _, err := os.Stat(s3.KeyFile); err != nil {
			return fmt.Errorf("s3 key file not found: %w", err)
		}
	}
	if s3.Enabled {
		encodedKey := strings.TrimSpace(s3.CredentialMasterKey)
		if encodedKey == "" {
			return errors.New("s3.credential_master_key is required in config.yaml when S3 is enabled")
		}
		key, err := base64.StdEncoding.DecodeString(encodedKey)
		if err != nil || len(key) != 32 {
			return errors.New("s3.credential_master_key must be a base64-encoded 32-byte AES key in config.yaml")
		}
	}
	return nil
}

func (l *Loader) validateNode(config *Config) error {
	role := strings.ToLower(strings.TrimSpace(config.Node.Role))
	switch role {
	case "", "standalone":
		config.Node.Role = "standalone"
	case "cluster":
		config.Node.Role = role
	default:
		return fmt.Errorf("unsupported role %q", config.Node.Role)
	}

	config.Node.ID = strings.TrimSpace(config.Node.ID)
	config.Node.LoginNodeID = strings.TrimSpace(config.Node.LoginNodeID)
	config.Node.AdvertiseURL = strings.TrimSpace(config.Node.AdvertiseURL)
	config.Node.ReplicaDirectory = strings.TrimSpace(config.Node.ReplicaDirectory)
	if config.Node.ReplicaDirectory != "" {
		if role != "cluster" || config.Node.ReplicaInterval < 0 || config.Node.ReplicaTimeout < 0 {
			return errors.New("node.replica_directory requires cluster role and positive sync durations")
		}
		if config.Node.ReplicaInterval == 0 {
			config.Node.ReplicaInterval = 10 * time.Second
		}
		if config.Node.ReplicaTimeout == 0 {
			config.Node.ReplicaTimeout = 15 * time.Minute
		}
	}
	if config.Node.AdvertiseURL != "" {
		parsed, err := url.Parse(config.Node.AdvertiseURL)
		if err != nil {
			return fmt.Errorf("invalid node.advertise_url: %w", err)
		}
		if parsed.Scheme == "" || parsed.Host == "" {
			return errors.New("node.advertise_url must include scheme and host")
		}
	}
	if role == "cluster" {
		config.Node.ForwardingSecret = strings.TrimSpace(config.Node.ForwardingSecret)
		if config.Redis.URL == "" {
			return errors.New("cluster role requires redis.url for shared login state")
		}
		if config.Node.ID == "" || len(config.Node.ForwardingSecret) < 32 {
			return errors.New("cluster role requires node.id and a forwarding secret of at least 32 characters")
		}
		if err := ValidateClusterNodeURL(config.Node.AdvertiseURL); err != nil {
			return err
		}
	}
	return nil
}

func ValidateClusterNodeURL(addr string) error {
	u, err := url.Parse(addr)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return errors.New("cluster node advertise URL must be a direct HTTP(S) origin")
	}
	return nil
}

func (l *Loader) validateDeprecatedReplication(config *Config) error {
	if config.Replication.Enabled {
		return errors.New("replication.enabled is no longer supported; use node.role: cluster for clustered storage replication")
	}
	return nil
}

// validateServer 验证服务器配置
func (l *Loader) validateServer(config *Config) error {
	if config.Server.Port < 1 || config.Server.Port > 65535 {
		return errors.New("invalid port number")
	}

	if config.Server.TLS {
		if config.Server.CertFile == "" {
			return errors.New("cert_file is required when TLS is enabled")
		}
		if config.Server.KeyFile == "" {
			return errors.New("key_file is required when TLS is enabled")
		}
		// 检查证书文件是否存在
		if _, err := os.Stat(config.Server.CertFile); err != nil {
			return fmt.Errorf("cert file not found: %w", err)
		}
		if _, err := os.Stat(config.Server.KeyFile); err != nil {
			return fmt.Errorf("key file not found: %w", err)
		}
	}

	return nil
}

// validateWebDAV 验证 WebDAV 配置
func (l *Loader) validateWebDAV(config *Config) error {
	if config.WebDAV.Directory == "" {
		return errors.New("directory is required")
	}

	// 检查目录是否存在
	info, err := os.Stat(config.WebDAV.Directory)
	if err != nil {
		if !config.WebDAV.AutoCreateDirectory {
			return fmt.Errorf("directory does not exist: %w", err)
		}
		if err := os.MkdirAll(config.WebDAV.Directory, 0755); err != nil {
			return fmt.Errorf("failed to create directory: %w", err)
		}
		info, _ = os.Stat(config.WebDAV.Directory)
	}

	if !info.IsDir() {
		return errors.New("directory is not a directory")
	}

	return nil
}

// validateWeb3 验证 Web3 配置
func (l *Loader) validateWeb3(config *Config) error {
	if config.Web3.JWTSecret == "" {
		return errors.New("jwt_secret is required when web3 is enabled")
	}
	if len(config.Web3.JWTSecret) < 32 {
		return errors.New("jwt_secret must be at least 32 characters")
	}

	return nil
}

func (l *Loader) validateIdentity(config *Config) error {
	identity := &config.Identity
	identity.NodeURL = strings.TrimRight(strings.TrimSpace(identity.NodeURL), "/")
	identity.ClientID = strings.TrimSpace(identity.ClientID)
	identity.Scope = strings.TrimSpace(identity.Scope)
	identity.IdentityTrustDir = strings.TrimSpace(identity.IdentityTrustDir)
	if identity.Scope == "" {
		identity.Scope = "identity.basic identity.username identity.email identity.wallet identity.avatar"
	}
	if identity.SessionTTL <= 0 {
		identity.SessionTTL = 5 * time.Minute
	}
	if !identity.Enabled {
		return nil
	}
	if identity.NodeURL == "" {
		return errors.New("node_url is required when identity login is enabled")
	}
	parsed, err := url.Parse(identity.NodeURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return errors.New("node_url must include scheme and host")
	}
	if identity.ClientID == "" {
		return errors.New("client_id is required when identity login is enabled")
	}
	return nil
}

// validateEmail 验证邮箱登录配置
func (l *Loader) validateEmail(config *Config) error {
	if config.Email.CodeTTL <= 0 {
		return errors.New("code_ttl must be positive")
	}
	if config.Email.SendInterval < 0 {
		return errors.New("send_interval must be non-negative")
	}
	if config.Email.CodeLength < 4 || config.Email.CodeLength > 10 {
		return errors.New("code_length must be between 4 and 10")
	}
	if config.Email.RequestTimeout <= 0 {
		return errors.New("request_timeout must be positive")
	}
	if !config.Email.NodeEmailEnabled {
		return nil
	}
	if strings.TrimSpace(config.Email.NodeURL) == "" {
		return errors.New("node_url is required when node email delivery is enabled")
	}
	parsed, err := url.Parse(config.Email.NodeURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return errors.New("node_url is invalid")
	}
	if strings.TrimSpace(config.Email.PusherAppID) == "" {
		return errors.New("pusher_app_id is required when node email delivery is enabled")
	}
	if strings.TrimSpace(config.Email.PusherKey) == "" {
		return errors.New("pusher_key is required when node email delivery is enabled")
	}
	if strings.TrimSpace(config.Email.PusherSecret) == "" {
		return errors.New("pusher_secret is required when node email delivery is enabled")
	}
	return nil
}

func (l *Loader) normalizeAdminAddresses(config *Config) {
	if len(config.Security.AdminAddresses) == 0 {
		return
	}

	normalized := make([]string, 0, len(config.Security.AdminAddresses))
	seen := make(map[string]struct{}, len(config.Security.AdminAddresses))

	for _, raw := range config.Security.AdminAddresses {
		addr := strings.ToLower(strings.TrimSpace(raw))
		if addr == "" {
			continue
		}
		if _, ok := seen[addr]; ok {
			continue
		}
		seen[addr] = struct{}{}
		normalized = append(normalized, addr)
	}

	config.Security.AdminAddresses = normalized
}

// validateDatabase 验证数据库配置（仅支持 PostgreSQL）
func (l *Loader) validateDatabase(config *Config) error {
	t := strings.ToLower(strings.TrimSpace(config.Database.Type))
	if t != "postgres" && t != "postgresql" {
		return fmt.Errorf("database.type must be 'postgres' or 'postgresql'")
	}
	if config.Database.Host == "" {
		return errors.New("host is required")
	}
	if config.Database.Port <= 0 || config.Database.Port > 65535 {
		return errors.New("invalid port")
	}
	if config.Database.Database == "" {
		return errors.New("database name is required")
	}
	if config.Database.Username == "" {
		return errors.New("username is required")
	}
	// password 可为空，取决于连接策略/环境
	return nil
}
