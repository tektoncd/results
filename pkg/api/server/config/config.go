package config

import (
	"log"

	"github.com/spf13/viper"
)

type Config struct {
	DB_USER                 string `mapstructure:"DB_USER"`
	DB_PASSWORD             string `mapstructure:"DB_PASSWORD"`
	DB_HOST                 string `mapstructure:"DB_HOST"`
	DB_PORT                 string `mapstructure:"DB_PORT"`
	DB_NAME                 string `mapstructure:"DB_NAME"`
	DB_SSLMODE              string `mapstructure:"DB_SSLMODE"`
	DB_SSLROOTCERT          string `mapstructure:"DB_SSLROOTCERT"`
	DB_MAX_IDLE_CONNECTIONS int    `mapstructure:"DB_MAX_IDLE_CONNECTIONS"`
	DB_MAX_OPEN_CONNECTIONS int    `mapstructure:"DB_MAX_OPEN_CONNECTIONS"`
	// DB_SCHEMA_REQUIRED_VERSION_OVERRIDE replaces the schema version this
	// release requires when non-zero. It is an emergency setting for a release
	// whose required version is wrong; see docs/database-migrations.md.
	DB_SCHEMA_REQUIRED_VERSION_OVERRIDE uint   `mapstructure:"DB_SCHEMA_REQUIRED_VERSION_OVERRIDE"`
	SERVER_PORT                         string `mapstructure:"SERVER_PORT"`
	PROMETHEUS_PORT                     string `mapstructure:"PROMETHEUS_PORT"`
	PROMETHEUS_HISTOGRAM                bool   `mapstructure:"PROMETHEUS_HISTOGRAM"`
	LOG_LEVEL                           string `mapstructure:"LOG_LEVEL"`
	SQL_LOG_LEVEL                       string `mapstructure:"SQL_LOG_LEVEL"`
	TLS_PATH                            string `mapstructure:"TLS_PATH"`
	TLS_MIN_VERSION                     string `mapstructure:"TLS_MIN_VERSION"`
	TLS_CIPHER_SUITES                   string `mapstructure:"TLS_CIPHER_SUITES"`
	TLS_CURVE_PREFERENCES               string `mapstructure:"TLS_CURVE_PREFERENCES"`
	FEATURE_GATES                       string `mapstructure:"FEATURE_GATES"`

	GRPC_WORKER_POOL int `mapstructure:"GRPC_WORKER_POOL"`
	K8S_QPS          int `mapstructure:"K8S_QPS"`
	K8S_BURST        int `mapstructure:"K8S_BURST"`

	AUTH_DISABLE     bool `mapstructure:"AUTH_DISABLE"`
	AUTH_IMPERSONATE bool `mapstructure:"AUTH_IMPERSONATE"`

	AUTH_CACHE_ENABLED      bool   `mapstructure:"AUTH_CACHE_ENABLED"`
	AUTH_CACHE_POSITIVE_TTL string `mapstructure:"AUTH_CACHE_POSITIVE_TTL"`
	AUTH_CACHE_NEGATIVE_TTL string `mapstructure:"AUTH_CACHE_NEGATIVE_TTL"`

	LOGS_API         bool   `mapstructure:"LOGS_API"`
	LOGS_TYPE        string `mapstructure:"LOGS_TYPE"`
	LOGS_BUFFER_SIZE int    `mapstructure:"LOGS_BUFFER_SIZE"`
	LOGS_PATH        string `mapstructure:"LOGS_PATH"`
	LOGS_TIMESTAMPS  bool   `mapstructure:"LOGS_TIMESTAMPS"`

	PROFILING      bool   `mapstructure:"PROFILING"`
	PROFILING_PORT string `mapstructure:"PROFILING_PORT"`

	GCS_BUCKET_NAME       string `mapstructure:"GCS_BUCKET_NAME"`
	STORAGE_EMULATOR_HOST string `mapstructure:"STORAGE_EMULATOR_HOST"`

	S3_BUCKET_NAME        string `mapstructure:"S3_BUCKET_NAME"`
	S3_ENDPOINT           string `mapstructure:"S3_ENDPOINT"`
	S3_HOSTNAME_IMMUTABLE bool   `mapstructure:"S3_HOSTNAME_IMMUTABLE"`
	S3_REGION             string `mapstructure:"S3_REGION"`
	S3_ACCESS_KEY_ID      string `mapstructure:"S3_ACCESS_KEY_ID"`
	S3_SECRET_ACCESS_KEY  string `mapstructure:"S3_SECRET_ACCESS_KEY"`
	S3_MULTI_PART_SIZE    int64  `mapstructure:"S3_MULTI_PART_SIZE"`

	CONVERTER_ENABLE   bool `mapstructure:"CONVERTER_ENABLE"`
	CONVERTER_DB_LIMIT int  `mapstructure:"CONVERTER_DB_LIMIT"`

	LOGGING_PLUGIN_API_URL                  string `mapstructure:"LOGGING_PLUGIN_API_URL"`
	LOGGING_PLUGIN_NAMESPACE_KEY            string `mapstructure:"LOGGING_PLUGIN_NAMESPACE_KEY"`
	LOGGING_PLUGIN_CONTAINER_KEY            string `mapstructure:"LOGGING_PLUGIN_CONTAINER_KEY"`
	LOGGING_PLUGIN_STATIC_LABELS            string `mapstructure:"LOGGING_PLUGIN_STATIC_LABELS"`
	LOGGING_PLUGIN_TOKEN_PATH               string `mapstructure:"LOGGING_PLUGIN_TOKEN_PATH"`
	LOGGING_PLUGIN_PROXY_PATH               string `mapstructure:"LOGGING_PLUGIN_PROXY_PATH"`
	LOGGING_PLUGIN_CA_CERT                  string `mapstructure:"LOGGING_PLUGIN_CA_CERT"`
	LOGGING_PLUGIN_QUERY_LIMIT              uint   `mapstructure:"LOGGING_PLUGIN_QUERY_LIMIT"`
	LOGGING_PLUGIN_TLS_VERIFICATION_DISABLE bool   `mapstructure:"LOGGING_PLUGIN_TLS_VERIFICATION_DISABLE"`
	LOGGING_PLUGIN_FORWARDER_DELAY_DURATION int64  `mapstructure:"LOGGING_PLUGIN_FORWARDER_DELAY_DURATION"`
	LOGGING_PLUGIN_QUERY_PARAMS             string `mapstructure:"LOGGING_PLUGIN_QUERY_PARAMS"`
	LOGGING_PLUGIN_MULTIPART_REGEX          string `mapstructure:"LOGGING_PLUGIN_MULTIPART_REGEX"`
	LOGGING_PLUGIN_JSON_MAP                 string `mapstructure:"LOGGING_PLUGIN_JSON_MAP"`
	LOGGING_PLUGIN_LINE_FORMAT              string `mapstructure:"LOGGING_PLUGIN_LINE_FORMAT"`

	warnings []string
}

// newViper returns an isolated configuration reader with server defaults.
func newViper() *viper.Viper {
	v := viper.New()
	v.SetDefault("AUTH_CACHE_ENABLED", false)
	v.SetDefault("AUTH_CACHE_POSITIVE_TTL", "5m")
	v.SetDefault("AUTH_CACHE_NEGATIVE_TTL", "1m")
	// Unmarshal only fills keys Viper knows about, and AutomaticEnv registers
	// none, so a key absent from the configuration file cannot be supplied by
	// the environment alone. The shipped file lists this one, but an
	// installation upgraded without replacing its ConfigMap has a file that
	// predates it; this default keeps the override usable there, which matters
	// because it is the lever for a release whose required version is wrong.
	v.SetDefault("DB_SCHEMA_REQUIRED_VERSION_OVERRIDE", uint(0))
	return v
}

func Get() *Config {
	v := newViper()
	v.SetConfigName("config")
	v.SetConfigType("env")
	v.AddConfigPath("/etc/tekton/results")
	v.AddConfigPath("config/base/env")
	v.AddConfigPath("config")
	v.AddConfigPath(".")
	v.AutomaticEnv()

	err := v.ReadInConfig()
	if err != nil {
		log.Fatalf("Error reading config: %v", err)
	}

	config := Config{}
	if err := v.Unmarshal(&config); err != nil {
		log.Fatal("Cannot load config:", err)
	}
	config.warnings = warnings(v)

	return &config
}

// Warnings returns problems found in the configuration that do not prevent
// startup, such as settings that are no longer supported. Get runs before the
// caller's logger exists, so the caller logs them.
func (c *Config) Warnings() []string {
	return c.warnings
}

func warnings(v *viper.Viper) []string {
	var w []string
	if v.IsSet("DB_ENABLE_AUTO_MIGRATION") {
		w = append(w, "DB_ENABLE_AUTO_MIGRATION is no longer supported and is ignored; the database schema is managed by `results-admin migrate-up`")
	}
	return w
}
