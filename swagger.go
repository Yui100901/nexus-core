package main

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"nexus-core/global"
)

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
