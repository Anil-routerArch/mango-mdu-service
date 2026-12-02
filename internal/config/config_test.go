package config

import (
	"os"
	"testing"
	"time"
)

func TestLoadDefaults(t *testing.T) {
	// Set required environment variables enforced by discovery/logger common packages
	t.Setenv("SERVICE_NAME", "mango-mdu-service")
	t.Setenv("SERVICE_TYPE", "mango-mdu-service")
	t.Setenv("SERVICE_VERSION", "dev")
	t.Setenv("SYSTEM_URI_PRIVATE", "https://localhost:17010")
	t.Setenv("SYSTEM_URI_PUBLIC", "https://localhost:16010")
	t.Setenv("DISCOVERY_TOPIC", "service_events")
	t.Setenv("PROPERTY_STATUS_CACHE_SHARDS", "64")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("expected no error loading configuration defaults, got: %v", err)
	}

	if cfg.Server.HTTPPort != 16010 {
		t.Errorf("expected default HTTPPort to be 16010, got: %d", cfg.Server.HTTPPort)
	}

	if cfg.Server.PrivatePort != 17010 {
		t.Errorf("expected default PrivatePort to be 17010, got: %d", cfg.Server.PrivatePort)
	}

	if cfg.Server.WSWriteTimeout != 10*time.Second {
		t.Errorf("expected default WSWriteTimeout to be 10s, got: %v", cfg.Server.WSWriteTimeout)
	}

	if cfg.Database.Port != 5432 {
		t.Errorf("expected default Database Port to be 5432, got: %d", cfg.Database.Port)
	}

	if cfg.Database.StorageType != "postgresql" {
		t.Errorf("expected default StorageType to be 'postgresql', got: %s", cfg.Database.StorageType)
	}

	// Verify new feature flag defaults
	if !cfg.Discovery.Enabled {
		t.Errorf("expected default Discovery.Enabled to be true, got false")
	}

	if !cfg.RPC.Enabled {
		t.Errorf("expected default RPC.Enabled to be true, got false")
	}

	if !cfg.Auth.Enabled {
		t.Errorf("expected default Auth.Enabled to be true, got false")
	}

	if cfg.Property.StatusCacheShards != 64 {
		t.Errorf("expected configured Property.StatusCacheShards to be 64, got %d", cfg.Property.StatusCacheShards)
	}
}

func TestLoadDefaultsMissingPropertyStatusCacheShardsTo64(t *testing.T) {
	t.Setenv("SERVICE_NAME", "mango-mdu-service")
	t.Setenv("SERVICE_TYPE", "mango-mdu-service")
	t.Setenv("SERVICE_VERSION", "dev")
	t.Setenv("SYSTEM_URI_PRIVATE", "https://localhost:17010")
	t.Setenv("SYSTEM_URI_PUBLIC", "https://localhost:16010")
	t.Setenv("DISCOVERY_TOPIC", "service_events")
	previous, existed := os.LookupEnv("PROPERTY_STATUS_CACHE_SHARDS")
	if err := os.Unsetenv("PROPERTY_STATUS_CACHE_SHARDS"); err != nil {
		t.Fatalf("unset PROPERTY_STATUS_CACHE_SHARDS: %v", err)
	}
	t.Cleanup(func() {
		if existed {
			_ = os.Setenv("PROPERTY_STATUS_CACHE_SHARDS", previous)
		} else {
			_ = os.Unsetenv("PROPERTY_STATUS_CACHE_SHARDS")
		}
	})

	cfg, err := Load()
	if err != nil {
		t.Fatalf("expected missing PROPERTY_STATUS_CACHE_SHARDS to use its default: %v", err)
	}
	if cfg.Property.StatusCacheShards != 64 {
		t.Fatalf("expected missing PROPERTY_STATUS_CACHE_SHARDS to default to 64, got %d", cfg.Property.StatusCacheShards)
	}
}

func TestLoadRejectsOutOfRangePropertyStatusCacheShards(t *testing.T) {
	t.Setenv("SERVICE_NAME", "mango-mdu-service")
	t.Setenv("SERVICE_TYPE", "mango-mdu-service")
	t.Setenv("SERVICE_VERSION", "dev")
	t.Setenv("SYSTEM_URI_PRIVATE", "https://localhost:17010")
	t.Setenv("SYSTEM_URI_PUBLIC", "https://localhost:16010")
	t.Setenv("DISCOVERY_TOPIC", "service_events")
	t.Setenv("PROPERTY_STATUS_CACHE_SHARDS", "0")

	if _, err := Load(); err == nil {
		t.Fatal("expected an out-of-range PROPERTY_STATUS_CACHE_SHARDS value to fail configuration loading")
	}
}

func TestLoadPropertyStatusCacheShards(t *testing.T) {
	t.Setenv("SERVICE_NAME", "mango-mdu-service")
	t.Setenv("SERVICE_TYPE", "mango-mdu-service")
	t.Setenv("SERVICE_VERSION", "dev")
	t.Setenv("SYSTEM_URI_PRIVATE", "https://localhost:17010")
	t.Setenv("SYSTEM_URI_PUBLIC", "https://localhost:16010")
	t.Setenv("DISCOVERY_TOPIC", "service_events")
	t.Setenv("PROPERTY_STATUS_CACHE_SHARDS", "128")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("expected no error loading Property cache configuration, got: %v", err)
	}
	if cfg.Property.StatusCacheShards != 128 {
		t.Fatalf("expected configured shard count 128, got %d", cfg.Property.StatusCacheShards)
	}
}
