package main

import (
	"crypto/x509"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"nexus-core/api"
	"nexus-core/global"
)

type startup struct {
	production bool
	initialize bool
}

func startupConfig(args []string) (*global.Config, startup, error) {
	var mode startup
	if raw, set := os.LookupEnv("NEXUS_PRODUCTION"); set {
		switch raw {
		case "true":
			mode.production = true
		case "false":
		default:
			return nil, mode, errors.New("NEXUS_PRODUCTION must be true or false")
		}
	}
	if len(args) != 0 {
		if !mode.production || len(args) != 1 || args[0] != "--init-production" {
			return nil, mode, errors.New("only --init-production with NEXUS_PRODUCTION=true is supported")
		}
		mode.initialize = true
	}
	if !mode.production {
		return global.ReadDevelopmentConfig(), mode, nil
	}
	cfg, err := global.ReadProductionConfig()
	return cfg, mode, err
}

func localPath(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path &&
		!strings.HasPrefix(filepath.ToSlash(path), "//") && !strings.ContainsAny(path, "?#\x00")
}

func privateDir(path string) bool {
	info, err := os.Lstat(path)
	return localPath(path) && err == nil && info.IsDir() &&
		(runtime.GOOS == "windows" || info.Mode().Perm()&0077 == 0)
}

func privateFile(info os.FileInfo) bool {
	return info.Mode().IsRegular() && (runtime.GOOS == "windows" || info.Mode().Perm()&0077 == 0)
}

func validateProductionTransport(server *http.Server) error {
	switch os.Getenv("NEXUS_TRANSPORT") {
	case "tls":
		// newTransport already checked the TLS pair. Check the leaf's validity
		// even when GODEBUG=x509keypairleaf=0 disables Leaf population.
		key, err := os.Stat(os.Getenv("NEXUS_TLS_KEY_FILE"))
		if err != nil || !privateFile(key) {
			return errors.New("production requires a private TLS key file")
		}
		cert, err := x509.ParseCertificate(server.TLSConfig.Certificates[0].Certificate[0])
		now := time.Now()
		if err != nil || now.Before(cert.NotBefore) || !now.Before(cert.NotAfter) {
			return errors.New("production TLS certificate is outside its validity period")
		}
	case "proxy":
		// newTransport requires loopback and an explicit HTTPS proxy header.
	default:
		return errors.New("production requires NEXUS_TRANSPORT=tls or proxy")
	}
	return nil
}

// prepareProduction runs before InitDBManager, migrations, workers or
// listeners. Only --init-production may reserve a new file, never an existing
// database or a directory containing its orphaned SQLite journal.
func prepareProduction(cfg *global.Config, server *http.Server, initialize bool) error {
	if err := api.ValidateProductionAdmin(); err != nil {
		return err
	}
	if err := validateProductionTransport(server); err != nil {
		return err
	}
	if err := api.ValidateProductionMQTT(cfg); err != nil {
		return err
	}
	if cfg.MQTT.Password != "" || cfg.MQTTAccess.Password != "" {
		info, err := os.Stat("config-dev.yml")
		if err != nil || !privateFile(info) {
			return errors.New("config-dev.yml with broker credentials must be private")
		}
	}

	db := &cfg.DBConfig.ConnectList[0]
	path := db.DBPath
	hmacPath := os.Getenv("NEXUS_LICENSE_HMAC_FILE")
	if !localPath(path) || !privateDir(filepath.Dir(path)) {
		return errors.New("production requires an absolute SQLite file path in a private directory, without URI options")
	}
	if !privateDir(os.Getenv("NEXUS_ACCESS_KEY_DIR")) {
		return errors.New("production requires a private absolute NEXUS_ACCESS_KEY_DIR")
	}
	if !localPath(hmacPath) || !privateDir(filepath.Dir(hmacPath)) || hmacPath == path {
		return errors.New("production requires a separate absolute NEXUS_LICENSE_HMAC_FILE in a private directory")
	}
	info, err := os.Lstat(hmacPath)
	if !(initialize && errors.Is(err, os.ErrNotExist)) &&
		(err != nil || !privateFile(info) || info.Size() != 32) {
		return errors.New("production requires a private 32-byte License HMAC file")
	}
	if initialize {
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			if _, err := os.Lstat(path + suffix); !errors.Is(err, os.ErrNotExist) || hmacPath == path+suffix {
				return errors.New("production initialization requires a clean SQLite destination")
			}
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil || f.Close() != nil {
			return errors.New("cannot reserve a new SQLite file, refusing to overwrite existing data")
		}
	} else if info, err := os.Lstat(path); err != nil || !privateFile(info) || info.Size() == 0 {
		return errors.New("production requires an existing private SQLite database, use --init-production only for a new installation")
	}
	// For all pool connections (including replacements), disallow SQLite's
	// default create-if-missing behavior. Preserve spaces and literal % in paths.
	dsn := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "mode=rw"}
	db.DBPath = dsn.String()
	return nil
}
