package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/routerarchitects/mango-mdu-service/internal/config"
	"github.com/routerarchitects/mango-mdu-service/internal/db"
	"github.com/routerarchitects/mango-mdu-service/internal/events"
	"github.com/routerarchitects/mango-mdu-service/internal/gateway/owgw"
	"github.com/routerarchitects/mango-mdu-service/internal/gateway/owprov"
	"github.com/routerarchitects/mango-mdu-service/internal/gateway/owsec"
	apphttp "github.com/routerarchitects/mango-mdu-service/internal/http"
	"github.com/routerarchitects/mango-mdu-service/internal/http/handlers"
	"github.com/routerarchitects/mango-mdu-service/internal/services"
	"github.com/routerarchitects/ow-common-mods/fiber/middleware/auth"
	"github.com/routerarchitects/ow-common-mods/servicediscovery"
	"github.com/routerarchitects/ow-common-mods/servicerpc"
	owsecrpc "github.com/routerarchitects/ow-common-mods/servicerpc/owsec"
	"github.com/routerarchitects/ra-common-mods/logger"
)

// App encapsulates all application level runtime wiring.
type App struct {
	cfg           *config.Config
	logger        *slog.Logger
	db            *db.Database
	discovery     *servicediscovery.Discovery
	kafkaConsumer *events.KafkaEventConsumer
	hub           *events.Hub
	httpMod       *apphttp.Module
}

// New initializes all dependencies and builds the App.
func New(ctx context.Context, cfg *config.Config, rootLog *slog.Logger) (*App, error) {
	// Validate authentication configuration dependencies
	if cfg.Auth.Enabled {
		if !cfg.Discovery.Enabled || !cfg.RPC.Enabled {
			return nil, fmt.Errorf("invalid configuration: public authentication (AUTH_ENABLED) requires both service discovery (DISCOVERY_ENABLED) and service RPC (SERVICE_RPC_ENABLED) to be enabled")
		}
	}

	// 1. Establish database connection pool
	database, err := db.Connect(ctx, cfg.Database, logger.Subsystem("db"))
	if err != nil {
		return nil, fmt.Errorf("database connection failure: %w", err)
	}

	// 2. Run automated SQL migrations
	if err := database.RunMigrations(ctx, "db/schema"); err != nil {
		database.Close()
		return nil, fmt.Errorf("database schema migration failure: %w", err)
	}

	// 3. Initialize Service Discovery using common mods (conditional)
	var discovery *servicediscovery.Discovery
	if cfg.Discovery.Enabled {
		discovery, err = servicediscovery.New(
			cfg.Discovery.Config,
			cfg.Kafka.Config,
			logger.Subsystem("service-discovery"),
		)
		if err != nil {
			database.Close()
			return nil, fmt.Errorf("failed to create service discovery instance: %w", err)
		}
	} else {
		rootLog.Info("service discovery is disabled via configuration")
	}

	// 4. Initialize RPC client factory (conditional)
	var tokenValidator *owsecrpc.SecurityClient
	if cfg.RPC.Enabled && cfg.Discovery.Enabled {
		rpcFactory, err := servicerpc.NewServiceRpc(
			discovery,
			servicerpc.ServiceRpcConfig{
				TLSRootCA:    cfg.Server.TLS_ROOTCA,
				InternalName: cfg.Discovery.PublicEndpoint,
			},
			logger.Subsystem("service-rpc"),
		)
		if err != nil {
			database.Close()
			return nil, fmt.Errorf("failed to create service RPC factory: %w", err)
		}

		// Retrieve Security Client validator
		tokenValidator, err = rpcFactory.SecurityClient()
		if err != nil {
			database.Close()
			return nil, fmt.Errorf("failed to create security auth client: %w", err)
		}
	} else {
		rootLog.Info("service RPC client factory and token validation are disabled via configuration")
	}

	// 5. Initialize TLS configuration for downstream microservices
	var tlsConfig *tls.Config
	caPath := strings.TrimSpace(cfg.Server.TLS_ROOTCA)
	if caPath != "" {
		pemBytes, err := os.ReadFile(caPath)
		if err != nil {
			database.Close()
			return nil, fmt.Errorf("failed to read TLS root CA %q: %w", caPath, err)
		}

		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			database.Close()
			return nil, fmt.Errorf("failed to parse TLS root CA %q: invalid PEM format", caPath)
		}
		tlsConfig = &tls.Config{RootCAs: pool}
	}

	// 6. Initialize downstream gateway clients with dynamic discovery
	instanceKey := cfg.Discovery.InstanceKey
	if instanceKey == "" && discovery != nil {
		instanceKey = discovery.Self().Key
	}
	if strings.TrimSpace(instanceKey) == "" && cfg.Auth.Enabled {
		rootLog.Warn("internal API key is empty; set discovery.instance_key or enable discovery for authenticated internal requests")
	}

	instanceInternalName := ""
	if discovery != nil {
		instanceInternalName = discovery.Self().PrivateEndPoint
	}
	if instanceInternalName == "" {
		instanceInternalName = strings.TrimSpace(cfg.Discovery.PublicEndpoint)
	}
	if instanceInternalName == "" {
		instanceInternalName = "mango-mdu-service"
	}

	owprovClient := owprov.NewClient(owprov.Config{
		InstanceResolver: func() (string, string, error) {
			if discovery != nil {
				if inst := discovery.Store().GetServiceInstances("owprov"); inst != nil {
					return inst.PrivateEndPoint, inst.Key, nil
				}
			}
			return "", "", fmt.Errorf("owprov not found in discovery")
		},
		ProjectionReadConcurrency: cfg.Property.OWPROVReadConcurrency,
		InternalName:              instanceInternalName,
		Timeout:                   60 * time.Second,
		ApplyTimeout:              120 * time.Second,
		TLSConfig:                 tlsConfig,
		Logger:                    logger.Subsystem("owprov"),
	})

	owsecClient := owsec.NewClient(owsec.Config{
		InstanceResolver: func() (string, string, error) {
			if discovery != nil {
				if inst := discovery.Store().GetServiceInstances("owsec"); inst != nil {
					return inst.PrivateEndPoint, inst.Key, nil
				}
			}
			return "", "", fmt.Errorf("owsec service endpoint not discovered or available")
		},
		InternalName: instanceInternalName,
		TLSConfig:    tlsConfig,
		Logger:       logger.Subsystem("owsec"),
	})

	owgwClient := owgw.NewClient(owgw.Config{
		URLResolver: func() string {
			if discovery != nil {
				if inst := discovery.Store().GetServiceInstances("owgw"); inst != nil {
					return inst.PrivateEndPoint
				}
			}
			return ""
		},
		Timeout:   120 * time.Second,
		TLSConfig: tlsConfig,
		Logger:    logger.Subsystem("owgw"),
	})

	policyLog := logger.Subsystem("policy")
	policyService := services.NewPolicyService(owprovClient, owsecClient, policyLog)
	policyHandler := handlers.NewPolicyHandler(policyService, policyLog)

	deviceLog := logger.Subsystem("device")
	propertyLog := logger.Subsystem("property")
	propertyService := services.NewPropertyServiceWithConfig(
		owprovClient,
		owgwClient,
		services.PropertyServiceConfig{StatusCacheShards: cfg.Property.StatusCacheShards},
		propertyLog,
	)
	deviceService := services.NewDeviceServiceWithAvailability(owprovClient, owgwClient, propertyService, deviceLog)
	deviceHandler := handlers.NewDeviceHandler(deviceService, deviceLog)
	propertyHandler := handlers.NewPropertyHandler(propertyService, propertyLog)
	dashboardLog := logger.Subsystem("dashboard")
	dashboardService, err := services.NewDashboardService(propertyService, dashboardLog)
	if err != nil {
		database.Close()
		return nil, fmt.Errorf("failed to initialize Dashboard service: %w", err)
	}
	dashboardHandler := handlers.NewDashboardHandler(dashboardService, dashboardLog)

	// 7. Initialize Realtime Event Hub and Kafka Consumer
	hub := events.NewHub(owprovClient, logger.Subsystem("event-hub"))
	deviceEventsHandler := handlers.NewDeviceEventsHandler(hub, tokenValidator, logger.Subsystem("event-stream"))
	if cfg.Server.WSWriteTimeout > 0 {
		deviceEventsHandler.SetWriteTimeout(cfg.Server.WSWriteTimeout)
	}
	kafkaConsumer := events.NewKafkaConsumer(cfg.Kafka.Config, hub, logger.Subsystem("kafka-events"))
	kafkaConsumer.AddCallback(func(event *events.DeviceEvent) {
		if event == nil {
			return
		}
		var sanity *float64
		if event.Sanity != nil {
			s := float64(*event.Sanity)
			sanity = &s
		}
		var memoryUsed *float64
		if event.Type == "state" && event.MemoryTotal > 0 && event.MemoryTotal >= event.MemoryFree {
			m := event.MemoryPct
			memoryUsed = &m
		}
		propertyService.UpdateDeviceStatus(services.DeviceStatusUpdate{
			EventType:            event.Type,
			SerialNumber:         event.SerialNumber,
			Connected:            event.Connected,
			Sanity:               sanity,
			IPAddress:            event.ConnectionIP,
			MemoryUsed:           memoryUsed,
			Load:                 event.Load5m,
			Temperature:          event.Temperature,
			Associations2G:       event.Associations2G,
			Associations5G:       event.Associations5G,
			Associations6G:       event.Associations6G,
			ObservedAt:           time.Unix(event.Timestamp, 0),
			SourceTimestampValid: event.SourceTimestampValid,
		})
	})

	// 8. Assemble Fiber HTTP apps module
	publicAuthConfig := auth.PublicAuthConfig{}
	privateAuthConfig := auth.InternalAPIKeyConfig{
		ExpectedAPIKey: instanceKey,
	}

	module, err := apphttp.NewModule(apphttp.Dependencies{
		ServerLogger:        logger.Subsystem("server"),
		ServerConfig:        cfg.Server,
		SubsystemConfig:     cfg.Subsystem.Config,
		PublicAuthConfig:    publicAuthConfig,
		PrivateAuthConfig:   privateAuthConfig,
		TokenValidator:      tokenValidator,
		AuthEnabled:         cfg.Auth.Enabled,
		PolicyHandler:       policyHandler,
		PropertyHandler:     propertyHandler,
		DashboardHandler:    dashboardHandler,
		DeviceHandler:       deviceHandler,
		DeviceEventsHandler: deviceEventsHandler,
	})
	if err != nil {
		database.Close()
		return nil, fmt.Errorf("failed to create HTTP module: %w", err)
	}

	return &App{
		cfg:           cfg,
		logger:        rootLog,
		db:            database,
		discovery:     discovery,
		kafkaConsumer: kafkaConsumer,
		hub:           hub,
		httpMod:       module,
	}, nil
}

// Start launches background services and HTTP listeners.
func (a *App) Start(ctx context.Context) (<-chan error, error) {
	// Start service discovery heartbeat loop (conditional)
	if a.cfg.Discovery.Enabled && a.discovery != nil {
		if err := a.discovery.Start(ctx); err != nil {
			return nil, fmt.Errorf("failed to start service discovery publisher: %w", err)
		}
	}

	// Start Kafka event consumer loop
	if a.kafkaConsumer != nil {
		if err := a.kafkaConsumer.Start(ctx); err != nil {
			a.logger.Error("failed to start kafka device event consumer", "error", err)
		}
	}

	// Bind HTTP ports and start Fiber apps
	serverErrCh, err := a.httpMod.Start(ctx)
	if err != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if a.kafkaConsumer != nil {
			_ = a.kafkaConsumer.Stop()
		}
		if a.cfg.Discovery.Enabled && a.discovery != nil {
			_ = a.discovery.Stop(shutdownCtx)
		}
		return nil, fmt.Errorf("failed to start HTTPS listeners: %w", err)
	}

	return serverErrCh, nil
}

// Close performs a graceful shutdown of all resources.
func (a *App) Close(ctx context.Context) error {
	var firstErr error

	if err := a.httpMod.Shutdown(); err != nil {
		a.logger.Error("forced HTTP shutdown occurred", "error", err)
		firstErr = err
	}

	if a.kafkaConsumer != nil {
		if err := a.kafkaConsumer.Stop(); err != nil {
			a.logger.Error("failed to gracefully stop kafka device event consumer", "error", err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}

	if a.cfg.Discovery.Enabled && a.discovery != nil {
		if err := a.discovery.Stop(ctx); err != nil {
			a.logger.Error("failed to gracefully stop service discovery publisher", "error", err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}

	if a.db != nil {
		a.db.Close()
	}

	return firstErr
}
