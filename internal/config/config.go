package config

import (
	"fmt"
	"time"

	"github.com/caarlos0/env/v11"
	subsystem "github.com/routerarchitects/ow-common-mods/fiber/system-routes"
	"github.com/routerarchitects/ow-common-mods/servicediscovery"
	"github.com/routerarchitects/ra-common-mods/kafka"
	"github.com/routerarchitects/ra-common-mods/logger"
)

type ServerConfig struct {
	HTTPPort       int           `env:"HTTP_PORT" envDefault:"16010"`
	PrivatePort    int           `env:"PRIVATE_HTTP_PORT" envDefault:"17010"`
	TLS_CERT       string        `env:"INTERNAL_RESTAPI_HOST_CERT"`
	TLS_KEY        string        `env:"INTERNAL_RESTAPI_HOST_KEY"`
	TLS_ROOTCA     string        `env:"INTERNAL_RESTAPI_HOST_ROOTCA"`
	WSWriteTimeout time.Duration `env:"WS_WRITE_TIMEOUT" envDefault:"10s"`
}

type PostgresConfig struct {
	StorageType string `env:"STORAGE_TYPE" envDefault:"postgresql"`
	Host        string `env:"STORAGE_TYPE_POSTGRESQL_HOST" envDefault:"localhost"`
	Port        int    `env:"STORAGE_TYPE_POSTGRESQL_PORT" envDefault:"5432"`
	Username    string `env:"STORAGE_TYPE_POSTGRESQL_USERNAME" envDefault:"postgres"`
	Password    string `env:"STORAGE_TYPE_POSTGRESQL_PASSWORD" envDefault:"postgres"`
	Database    string `env:"STORAGE_TYPE_POSTGRESQL_DATABASE" envDefault:"postgres"`
	SSLMode     string `env:"STORAGE_TYPE_POSTGRESQL_SSLMODE" envDefault:"disable"`
}

type KafkaConfig struct {
	kafka.Config
}

type DiscoveryConfig struct {
	Enabled bool `env:"DISCOVERY_ENABLED" envDefault:"true"`
	servicediscovery.Config
}

type RPCConfig struct {
	Enabled bool `env:"SERVICE_RPC_ENABLED" envDefault:"true"`
}

type AuthConfig struct {
	Enabled bool `env:"AUTH_ENABLED" envDefault:"true"`
}

type PropertyConfig struct {
	StatusCacheShards     int `env:"PROPERTY_STATUS_CACHE_SHARDS" envDefault:"64"`
	OWPROVReadConcurrency int `env:"PROPERTY_OWPROV_READ_CONCURRENCY" envDefault:"16"`
}

type LoggerConfig struct {
	logger.Config
}

type SubsystemConfig struct {
	subsystem.Config
}

type Config struct {
	Server    ServerConfig
	Database  PostgresConfig
	Kafka     KafkaConfig
	Discovery DiscoveryConfig
	RPC       RPCConfig
	Auth      AuthConfig
	Property  PropertyConfig
	Logger    LoggerConfig
	Subsystem SubsystemConfig
}

// Load parses environment variables into the Config struct.
func Load() (*Config, error) {
	var c Config
	if err := env.Parse(&c); err != nil {
		return nil, err
	}
	if c.Property.StatusCacheShards < 1 || c.Property.StatusCacheShards > 1024 {
		return nil, fmt.Errorf("PROPERTY_STATUS_CACHE_SHARDS must be between 1 and 1024, got %d", c.Property.StatusCacheShards)
	}
	if c.Property.OWPROVReadConcurrency < 1 {
		return nil, fmt.Errorf("PROPERTY_OWPROV_READ_CONCURRENCY must be positive, got %d", c.Property.OWPROVReadConcurrency)
	}
	return &c, nil
}
