package config

import (
	"time"
)

// Config 应用配置
type Config struct {
	Server      ServerConfig      `yaml:"server"`
	Redis       RedisConfig       `yaml:"redis"`
	Database    DatabaseConfig    `yaml:"database"` // 新增
	Node        NodeConfig        `yaml:"node"`
	Replication ReplicationConfig `yaml:"replication"`
	Quota       QuotaConfig       `yaml:"quota"`
	S3          S3Config          `yaml:"s3"`
	WebDAV      WebDAVConfig      `yaml:"webdav"`
	Web3        Web3Config        `yaml:"web3"`
	Identity    IdentityConfig    `yaml:"identity"`
	Email       EmailConfig       `yaml:"email"`
	Security    SecurityConfig    `yaml:"security"`
	CORS        CORSConfig        `yaml:"cors"`
	Log         LogConfig         `yaml:"log"`
}

// RedisConfig controls optional shared authentication state.
type RedisConfig struct {
	URL       string `yaml:"url"`
	KeyPrefix string `yaml:"key_prefix"`
}

// DatabaseConfig 数据库配置
type DatabaseConfig struct {
	Type         string        `yaml:"type"` // 仅支持 "postgres"/"postgresql"
	Host         string        `yaml:"host"`
	Port         int           `yaml:"port"`
	Database     string        `yaml:"database"`
	Username     string        `yaml:"username"`
	Password     string        `yaml:"password"`
	SSLMode      string        `yaml:"ssl_mode"`
	MaxOpenConns int           `yaml:"max_open_conns"`
	MaxIdleConns int           `yaml:"max_idle_conns"`
	MaxLifetime  time.Duration `yaml:"max_lifetime"`
}

// ServerConfig 服务器配置
type ServerConfig struct {
	Address         string        `yaml:"address"`
	Port            int           `yaml:"port"`
	TLS             bool          `yaml:"tls"`
	CertFile        string        `yaml:"cert_file"`
	KeyFile         string        `yaml:"key_file"`
	ReadTimeout     time.Duration `yaml:"read_timeout"`
	WriteTimeout    time.Duration `yaml:"write_timeout"`
	IdleTimeout     time.Duration `yaml:"idle_timeout"`
	ShutdownTimeout time.Duration `yaml:"shutdown_timeout"`
}

// NodeConfig 节点配置
type NodeConfig struct {
	ID               string        `yaml:"id"`
	Role             string        `yaml:"role"`
	AdvertiseURL     string        `yaml:"advertise_url"`
	LoginNodeID      string        `yaml:"login_node_id"`
	ForwardingSecret string        `yaml:"forwarding_secret"`
	ReplicaDirectory string        `yaml:"replica_directory"`
	ReplicaInterval  time.Duration `yaml:"replica_interval"`
	ReplicaTimeout   time.Duration `yaml:"replica_timeout"`
}

// ReplicationConfig active / standby 复制配置
type ReplicationConfig struct {
	Enabled                    bool          `yaml:"enabled"`
	FileVersionDirectory       string        `yaml:"file_version_directory"`
	SharedSecret               string        `yaml:"shared_secret"`
	AllowedClockSkew           time.Duration `yaml:"allowed_clock_skew"`
	DispatchInterval           time.Duration `yaml:"dispatch_interval"`
	RequestTimeout             time.Duration `yaml:"request_timeout"`
	BatchSize                  int           `yaml:"batch_size"`
	ReconcileMaxConcurrency    int           `yaml:"reconcile_max_concurrency"`
	ReconcileBandwidthLimitBPS int64         `yaml:"reconcile_bandwidth_limit_bytes_per_second"`
	RetryBackoffBase           time.Duration `yaml:"retry_backoff_base"`
	MaxRetryBackoff            time.Duration `yaml:"max_retry_backoff"`
	ReconcileAutoPauseFailures int           `yaml:"reconcile_auto_pause_failures"`
	LifecycleCleanupEnabled    bool          `yaml:"lifecycle_cleanup_enabled"`
	LifecycleCleanupInterval   time.Duration `yaml:"lifecycle_cleanup_interval"`
	OutboxRetention            time.Duration `yaml:"outbox_retention"`
	ReconcileItemRetention     time.Duration `yaml:"reconcile_item_retention"`
	ReconcileJobRetention      time.Duration `yaml:"reconcile_job_retention"`
}

// QuotaConfig 配额后台巡检配置
type QuotaConfig struct {
	AutoReconcileEnabled         bool          `yaml:"auto_reconcile_enabled"`
	AutoReconcileInterval        time.Duration `yaml:"auto_reconcile_interval"`
	AutoReconcileBatchSize       int           `yaml:"auto_reconcile_batch_size"`
	AutoReconcileBatchPause      time.Duration `yaml:"auto_reconcile_batch_pause"`
	NotificationThresholdPercent float64       `yaml:"notification_threshold_percent"`
}

// S3Config controls the optional S3-compatible endpoint. Values in the YAML
// file are loaded first; WAREHOUSE_S3_* environment variables override them.
type S3Config struct {
	Enabled             bool          `yaml:"enabled"`
	Address             string        `yaml:"address"`
	Port                int           `yaml:"port"`
	TLS                 bool          `yaml:"tls"`
	CertFile            string        `yaml:"cert_file"`
	KeyFile             string        `yaml:"key_file"`
	Region              string        `yaml:"region"`
	ReadTimeout         time.Duration `yaml:"read_timeout"`
	WriteTimeout        time.Duration `yaml:"write_timeout"`
	IdleTimeout         time.Duration `yaml:"idle_timeout"`
	ShutdownTimeout     time.Duration `yaml:"shutdown_timeout"`
	CredentialMasterKey string        `yaml:"-"`
}

// WebDAVConfig WebDAV 配置
type WebDAVConfig struct {
	Prefix              string `yaml:"prefix"`
	Directory           string `yaml:"directory"`
	AutoCreateDirectory bool   `yaml:"auto_create_directory"`
	NoSniff             bool   `yaml:"no_sniff"`
	Permissions         string `yaml:"permissions"`
}

// Web3Config Web3 配置
type Web3Config struct {
	JWTSecret              string        `yaml:"jwt_secret"`
	TokenExpiration        time.Duration `yaml:"token_expiration"`
	RefreshTokenExpiration time.Duration `yaml:"refresh_token_expiration"`
	AutoCreateOnChallenge  bool          `yaml:"auto_create_on_challenge"`
	AutoCreateOnUCAN       bool          `yaml:"auto_create_on_ucan"`
	UCAN                   UCANConfig    `yaml:"ucan"`
}

// IdentityConfig configures YeYing Identity QR-code login.
type IdentityConfig struct {
	Enabled          bool          `yaml:"enabled"`
	NodeURL          string        `yaml:"node_url"`
	ClientID         string        `yaml:"client_id"`
	Scope            string        `yaml:"scope"`
	SessionTTL       time.Duration `yaml:"session_ttl"`
	IdentityTrustDir string        `yaml:"identity_trust_dir"`
}

// EmailConfig 邮箱验证码登录配置
type EmailConfig struct {
	Enabled                bool          `yaml:"enabled"`
	NodeEmailEnabled       bool          `yaml:"node_email_enabled"`
	NodeURL                string        `yaml:"node_url"`
	PusherAppID            string        `yaml:"pusher_app_id"`
	PusherKey              string        `yaml:"pusher_key"`
	PusherSecret           string        `yaml:"pusher_secret"`
	RequestTimeout         time.Duration `yaml:"request_timeout"`
	QuotaWarningTemplateID string        `yaml:"quota_warning_template_id"`
	CodeTTL                time.Duration `yaml:"code_ttl"`
	SendInterval           time.Duration `yaml:"send_interval"`
	CodeLength             int           `yaml:"code_length"`
	AutoCreateOnLogin      bool          `yaml:"auto_create_on_login"`
}

// UCANConfig UCAN authentication configuration
type UCANConfig struct {
	Enabled              bool                     `yaml:"enabled"`
	Audience             string                   `yaml:"audience"`
	RequiredResource     string                   `yaml:"required_resource"`
	RequiredAction       string                   `yaml:"required_action"`
	RequiredCapabilities []UCANRequiredCapability `yaml:"required_capabilities"`
	TrustedIssuerDIDs    []string                 `yaml:"trusted_issuer_dids"`
	AppScope             AppScopeConfig           `yaml:"app_scope"`
}

// AppScopeConfig config for UCAN app scope enforcement.
type AppScopeConfig struct {
	PathPrefix string `yaml:"path_prefix"`
}

// UCANRequiredCapability declares a required capability entry in config.
// Canonical fields are with/can; resource/action are legacy aliases.
type UCANRequiredCapability struct {
	With     string `yaml:"with"`
	Can      string `yaml:"can"`
	Resource string `yaml:"resource"`
	Action   string `yaml:"action"`
}

// SecurityConfig 安全配置
type SecurityConfig struct {
	NoPassword     bool     `yaml:"no_password"`
	BehindProxy    bool     `yaml:"behind_proxy"`
	AdminAddresses []string `yaml:"admin_addresses"`
}

// CORSConfig CORS 配置
type CORSConfig struct {
	Enabled        bool     `yaml:"enabled"`
	Credentials    bool     `yaml:"credentials"`
	AllowedOrigins []string `yaml:"allowed_origins"`
	AllowedMethods []string `yaml:"allowed_methods"`
	AllowedHeaders []string `yaml:"allowed_headers"`
	ExposedHeaders []string `yaml:"exposed_headers"`
}

// LogConfig 日志配置
type LogConfig struct {
	Level   string   `yaml:"level"`
	Format  string   `yaml:"format"`
	Colors  bool     `yaml:"colors"`
	Outputs []string `yaml:"outputs"`
}

// DefaultConfig 默认配置
func DefaultConfig() *Config {
	return &Config{
		Server: ServerConfig{
			Address:         "0.0.0.0",
			Port:            6065,
			TLS:             false,
			ReadTimeout:     30 * time.Second,
			WriteTimeout:    30 * time.Second,
			IdleTimeout:     60 * time.Second,
			ShutdownTimeout: 10 * time.Second,
		},
		Redis: RedisConfig{KeyPrefix: "warehouse:login:v1"},
		Database: DatabaseConfig{
			Type:         "postgres", // 默认使用 PostgreSQL
			Host:         "localhost",
			Port:         5432,
			Database:     "warehouse",
			Username:     "warehouse",
			Password:     "",
			SSLMode:      "disable",
			MaxOpenConns: 25,
			MaxIdleConns: 5,
			MaxLifetime:  5 * time.Minute,
		},
		Node: NodeConfig{
			Role: "active",
		},
		Replication: ReplicationConfig{
			Enabled:                    false,
			AllowedClockSkew:           30 * time.Second,
			DispatchInterval:           2 * time.Second,
			RequestTimeout:             30 * time.Second,
			BatchSize:                  32,
			ReconcileMaxConcurrency:    1,
			ReconcileBandwidthLimitBPS: 0,
			RetryBackoffBase:           2 * time.Second,
			MaxRetryBackoff:            5 * time.Minute,
			ReconcileAutoPauseFailures: 3,
			LifecycleCleanupEnabled:    true,
			LifecycleCleanupInterval:   24 * time.Hour,
			OutboxRetention:            7 * 24 * time.Hour,
			ReconcileItemRetention:     7 * 24 * time.Hour,
			ReconcileJobRetention:      30 * 24 * time.Hour,
		},
		Quota: QuotaConfig{
			AutoReconcileEnabled:         false,
			AutoReconcileInterval:        6 * time.Hour,
			AutoReconcileBatchSize:       100,
			AutoReconcileBatchPause:      0,
			NotificationThresholdPercent: 80,
		},
		S3: S3Config{
			Enabled:         false,
			Address:         "127.0.0.1",
			Port:            6066,
			Region:          "us-east-1",
			ReadTimeout:     5 * time.Minute,
			WriteTimeout:    5 * time.Minute,
			IdleTimeout:     60 * time.Second,
			ShutdownTimeout: 10 * time.Second,
		},
		WebDAV: WebDAVConfig{
			Prefix:              "/dav",
			Directory:           "/data",
			AutoCreateDirectory: true,
			NoSniff:             true,
			Permissions:         "R",
		},
		Web3: Web3Config{
			TokenExpiration:        24 * time.Hour,
			RefreshTokenExpiration: 30 * 24 * time.Hour,
			AutoCreateOnChallenge:  true,
			AutoCreateOnUCAN:       true,
			UCAN: UCANConfig{
				AppScope: AppScopeConfig{
					PathPrefix: "/apps",
				},
			},
		},
		Identity: IdentityConfig{
			Enabled:          false,
			Scope:            "identity.basic identity.username identity.email identity.wallet identity.avatar",
			SessionTTL:       5 * time.Minute,
			IdentityTrustDir: "/data/node",
		},
		Email: EmailConfig{
			Enabled:                false,
			NodeEmailEnabled:       false,
			RequestTimeout:         10 * time.Second,
			QuotaWarningTemplateID: "warehouse-storage-quota-warning",
			CodeTTL:                5 * time.Minute,
			SendInterval:           60 * time.Second,
			CodeLength:             6,
			AutoCreateOnLogin:      true,
		},
		Security: SecurityConfig{
			NoPassword:     false,
			BehindProxy:    false,
			AdminAddresses: []string{},
		},
		CORS: CORSConfig{
			Enabled:     false,
			Credentials: false,
		},
		Log: LogConfig{
			Level:   "info",
			Format:  "console",
			Colors:  true,
			Outputs: []string{"stderr"},
		},
	}
}
