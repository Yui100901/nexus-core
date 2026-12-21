// @title Nexus Core API
// @version 0.0.1
// @description 简易个人订阅制软件管理平台 API
// @host localhost:8080
// @BasePath /
// @schemes http
// @Security AdminBearer
// @securityDefinitions.apikey AdminBearer
// @in header
// @name Authorization
// @description 输入 Bearer 和空格，再附管理员令牌。只用于管理接口。
// @securityDefinitions.apikey NodeBearer
// @in header
// @name Authorization
// @description 输入 Bearer 和空格，再附注册时领取的节点令牌。需要开启远控。

package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"nexus-core/api"
	"nexus-core/deviceidentity"
	_ "nexus-core/docs"
	"nexus-core/domain/service"
	"nexus-core/global"
	"nexus-core/monitor"
	"nexus-core/persistence/base"
	"nexus-core/persistence/licensekey"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"
)

//
// @Author yfy2001
// @Date 2025/7/21 14 12
//

// openBrowser 根据操作系统打开默认浏览器
// 仅在Windows环境下尝试打开浏览器
func openBrowser(url string) {
	if runtime.GOOS == "windows" {
		_ = execCommand("cmd", "/c", "start", url)
		return
	}
	_ = execCommand("xdg-open", url)
}

// execCommand wraps exec.Command(...).Start
func execCommand(name string, arg ...string) error {
	cmd := exec.Command(name, arg...)
	return cmd.Start()
}

// main 应用程序入口点
// 初始化配置、注册路由、启动服务器
func main() {
	if err := deviceidentity.ValidateConfig(); err != nil {
		panic(err)
	}
	if err := global.ValidateSeatMode(); err != nil {
		panic(err)
	}
	cfg, mode, err := startupConfig(os.Args[1:])
	if err != nil {
		panic(err)
	}
	server, err := newTransport(cfg, api.WebEngine)
	if err != nil {
		panic(err)
	}
	if mode.production {
		if err := prepareProduction(cfg, server, mode.initialize); err != nil {
			panic(err)
		}
	}
	fmt.Println("Nexus Core starting...")
	base.MainDBManager = base.InitDBManager(cfg.DBConfig)
	global.DB = base.MainDBManager.GetDefaultDB()
	if mode.production && !mode.initialize {
		if err := licensekey.VerifyExisting(global.DB, os.Getenv("NEXUS_LICENSE_HMAC_FILE")); err != nil {
			panic(err)
		}
		if err := service.ValidateApplicationKeys(global.DB); err != nil {
			panic(err)
		}
	}
	base.AutoMigrate(global.DB)
	if err := base.EnableLicenseHMAC(global.DB); err != nil {
		panic(err)
	}
	if mode.initialize {
		pool, err := global.DB.DB()
		if err != nil || pool.Close() != nil {
			panic("production initialization could not close SQLite")
		}
		fmt.Println("Production database initialized. No listeners started.")
		return
	}
	if err := service.ReconcileControlCommands(context.Background(), global.DB); err != nil {
		panic(fmt.Sprintf("reconcile control commands: %v", err))
	}

	// register default routes
	access := api.RegisterDefaultRoutes()

	// start monitor (after DB ready)
	if !global.DatabaseSeatsEnabled() {
		monitor.GlobalMonitor.Start()
		defer monitor.GlobalMonitor.Stop()
	}
	appCtx, appCancel := context.WithCancel(context.Background())
	defer appCancel()
	mqttDone, err := access.StartMQTTAccess(appCtx, cfg.MQTTAccess)
	if err != nil {
		panic(err)
	}
	service.NewProductService().StartScheduledReleaseWorker(appCtx, time.Minute)

	if cfg.SwaggerEnabled {
		showSwagger(cfg, server)
	}

	server.RegisterOnShutdown(access.CloseWebSockets)

	// run server in background
	go func() {
		if err := listen(server); err != nil && !errors.Is(err, http.ErrServerClosed) {
			panic(err)
		}
	}()

	// graceful shutdown
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	fmt.Println("Shutting down server...")
	appCancel()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		fmt.Printf("Server forced to shutdown: %v\n", err)
	}

	select {
	case <-mqttDone:
	case <-ctx.Done():
		fmt.Println("MQTT access shutdown timed out")
	}

	fmt.Println("Server exiting")
}

func showSwagger(cfg *global.Config, server *http.Server) {
	// construct swagger URL based on config.SwaggerURL
	var swaggerUrl string
	if cfg.SwaggerURL == "" {
		cfg.SwaggerURL = "/swagger/index.html"
	}
	// if it's a full URL, use as-is (but allow %d for port formatting)
	if strings.HasPrefix(cfg.SwaggerURL, "http://") || strings.HasPrefix(cfg.SwaggerURL, "https://") {
		// if contains %d, format with port
		if containsPercentD(cfg.SwaggerURL) {
			swaggerUrl = fmt.Sprintf(cfg.SwaggerURL, cfg.Port)
		} else {
			swaggerUrl = cfg.SwaggerURL
		}
	} else if containsPercentD(cfg.SwaggerURL) {
		// not a full URL but has %d - treat as format and prefix with http://localhost:%d
		swaggerUrl = fmt.Sprintf(cfg.SwaggerURL, cfg.Port)
		// if resulting string does not start with http, prefix localhost
		if !(len(swaggerUrl) >= 7 && (swaggerUrl[:7] == "http://" || swaggerUrl[:8] == "https://")) {
			swaggerUrl = fmt.Sprintf("http://localhost:%d%s", cfg.Port, swaggerUrl)
		}
	} else {
		// relative path or simple path: prefix with http://localhost:PORT
		if len(cfg.SwaggerURL) > 0 && cfg.SwaggerURL[0] == '/' {
			swaggerUrl = fmt.Sprintf("http://localhost:%d%s", cfg.Port, cfg.SwaggerURL)
		} else {
			swaggerUrl = fmt.Sprintf("http://localhost:%d/%s", cfg.Port, cfg.SwaggerURL)
		}
	}

	if server.TLSConfig != nil {
		swaggerUrl = strings.Replace(swaggerUrl, "http://localhost:", "https://localhost:", 1)
	}
	if os.Getenv("NEXUS_TRANSPORT") == "proxy" {
		swaggerUrl = "use the public HTTPS proxy URL"
	}
	fmt.Println("Swagger UI: ", swaggerUrl)
	// optionally open browser if enabled
	if cfg.AutoOpenBrowser && os.Getenv("NEXUS_TRANSPORT") != "proxy" {
		go func() {
			time.Sleep(500 * time.Millisecond)
			openBrowser(swaggerUrl)
		}()
	}
}

// containsPercentD checks if a string contains the %d format verb
func containsPercentD(s string) bool {
	for i := 0; i < len(s)-1; i++ {
		if s[i] == '%' && s[i+1] == 'd' {
			return true
		}
	}
	return false
}
