package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"nexus-core/api"
	"nexus-core/deviceidentity"
	"nexus-core/domain/service"
	"nexus-core/global"
	"nexus-core/persistence/base"
	"nexus-core/persistence/licensekey"
)

// run owns all process resources. Configuration and identity checks must run
// before the first migration. Initialization never opens a listener.
func run(ctx context.Context, args []string) (err error) {
	if err = deviceidentity.ValidateConfig(); err != nil {
		return err
	}
	if err = global.ValidateSeatMode(); err != nil {
		return err
	}
	cfg, mode, err := startupConfig(args)
	if err != nil {
		return err
	}
	engine := gin.New()
	server, err := newTransport(cfg, engine)
	if err != nil {
		return err
	}
	if mode.production {
		if err := prepareProduction(cfg, server, mode.initialize); err != nil {
			return err
		}
	}

	settings, err := api.ReadSettings()
	if err != nil {
		return err
	}

	fmt.Println("Nexus Core starting...")
	manager, err := base.OpenDBManager(cfg.DBConfig)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, manager.Close()) }()
	db := manager.GetDefaultDB()
	if err := prepareDatabase(db, mode); err != nil {
		return err
	}
	if mode.initialize {
		if err := manager.Close(); err != nil {
			return err
		}
		fmt.Println("Production database initialized. No listeners started.")
		return nil
	}
	if err := service.ReconcileControlCommands(ctx, db); err != nil {
		return fmt.Errorf("reconcile control commands: %w", err)
	}
	services, access, err := settings.Mount(engine, db, cfg)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", server.Addr)
	if err != nil {
		return err
	}
	return runListeners(ctx, server, listener, services, access, cfg)
}

func prepareDatabase(db *gorm.DB, mode startup) error {
	if mode.production && !mode.initialize {
		if err := licensekey.VerifyExisting(db, os.Getenv("NEXUS_LICENSE_HMAC_FILE")); err != nil {
			return err
		}
		if err := service.ValidateApplicationKeys(db); err != nil {
			return err
		}
	}
	if err := base.Migrate(db); err != nil {
		return err
	}
	return base.EnableLicenseHMAC(db)
}

func runListeners(ctx context.Context, server *http.Server, listener net.Listener, services *service.Runtime, access *api.AccessController, cfg *global.Config) error {
	defer listener.Close()
	stopMonitor := services.StartSeatMonitor()
	defer stopMonitor()

	workers, cancel := context.WithCancel(ctx)
	defer cancel()
	mqttDone, err := access.StartMQTTAccess(workers, cfg.MQTTAccess)
	if err != nil {
		return err
	}
	releaseDone := background(func() {
		services.Products().RunScheduledReleaseWorker(workers, time.Minute)
	})
	if cfg.SwaggerEnabled {
		showSwagger(cfg, server)
	}
	served := make(chan error, 1)
	go func() { served <- serve(server, listener) }()

	// A failed listener follows the same shutdown path as a termination signal.
	var serveErr error
	select {
	case <-ctx.Done():
	case serveErr = <-served:
		served = nil
	}
	fmt.Println("Shutting down server...")
	cancel()
	shutdown, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	// Shutdown only drains ordinary HTTP. Start closing both kinds of
	// upgraded connection immediately, then join before releasing SQLite.
	accessDone := background(access.CloseWebSockets)
	controlDone := background(services.CloseControlWebSockets)
	err = server.Shutdown(shutdown)
	if err != nil {
		err = errors.Join(err, server.Close())
	}
	if served != nil {
		serveErr = <-served
	}
	if errors.Is(serveErr, http.ErrServerClosed) {
		serveErr = nil
	}
	for _, done := range []<-chan struct{}{releaseDone, mqttDone, accessDone, controlDone} {
		select {
		case <-done:
		case <-shutdown.Done():
			return errors.Join(serveErr, err, fmt.Errorf("background shutdown: %w", shutdown.Err()))
		}
	}
	fmt.Println("Server exiting")
	return errors.Join(serveErr, err)
}

// background exposes a completion signal so the owner can join all workers
// against the same shutdown deadline.
func background(work func()) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		work()
	}()
	return done
}
