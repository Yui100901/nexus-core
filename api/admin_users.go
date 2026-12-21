package api

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"gopkg.in/yaml.v3"

	"nexus-core/domain/service"
)

type adminUser struct {
	name, role string
	digest     [32]byte
	seed       []byte
}

type adminDirectory struct {
	users  []adminUser
	legacy string
}

var adminName = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,39}$`)
var badUsers = errors.New("invalid NEXUS_ADMIN_USERS_FILE: check exclusive authentication mode, permissions, names, roles and credentials")

// ValidateAdminUsers checks the optional named-account mode for production.
// Errors must never include YAML values, paths or key material.
func ValidateAdminUsers() error {
	_, err := readAdminUsers(os.Getenv("NEXUS_ADMIN_USERS_FILE"))
	return err
}

func readAdminUsers(path string) ([]adminUser, error) {
	if os.Getenv("NEXUS_ADMIN_TOKEN") != "" || !filepath.IsAbs(path) {
		return nil, badUsers
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, badUsers
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, badUsers
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(info, actual) || (runtime.GOOS != "windows" && actual.Mode().Perm()&0077 != 0) {
		return nil, badUsers
	}
	const limit = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(raw) > limit {
		return nil, badUsers
	}
	var file struct {
		Users []struct {
			Name   string `yaml:"name"`
			Role   string `yaml:"role"`
			Digest string `yaml:"token_sha256"`
			TOTP   string `yaml:"totp_secret"`
		} `yaml:"users"`
	}
	d := yaml.NewDecoder(bytes.NewReader(raw))
	d.KnownFields(true)
	if d.Decode(&file) != nil || d.Decode(new(any)) != io.EOF || len(file.Users) > 128 {
		return nil, badUsers
	}
	var users []adminUser
	hasAdmin := false
	for _, item := range file.Users {
		u := adminUser{name: item.Name, role: item.Role}
		if !adminName.MatchString(u.name) || len(item.Digest) != 64 {
			return nil, badUsers
		}
		if _, err := hex.Decode(u.digest[:], []byte(item.Digest)); err != nil {
			return nil, badUsers
		}
		switch u.role {
		case "viewer":
			if item.TOTP != "" {
				return nil, badUsers
			}
		case "operator", "admin":
			hasAdmin = hasAdmin || u.role == "admin"
			b32 := base32.StdEncoding.WithPadding(base32.NoPadding)
			u.seed, err = b32.DecodeString(item.TOTP)
			if err != nil || len(u.seed) != 20 || b32.EncodeToString(u.seed) != item.TOTP {
				return nil, badUsers
			}
		default:
			return nil, badUsers
		}
		for _, prev := range users {
			if prev.name == u.name || prev.digest == u.digest || (u.seed != nil && bytes.Equal(prev.seed, u.seed)) {
				return nil, badUsers
			}
		}
		users = append(users, u)
	}
	if !hasAdmin {
		return nil, badUsers
	}
	return users, nil
}

func loadAdmins() adminDirectory {
	path, ok := os.LookupEnv("NEXUS_ADMIN_USERS_FILE")
	if !ok {
		return adminDirectory{legacy: strings.TrimSpace(os.Getenv("NEXUS_ADMIN_TOKEN"))}
	}
	users, err := readAdminUsers(path)
	if err != nil {
		panic(err)
	}
	return adminDirectory{users: users}
}

func (d adminDirectory) identity(token string) *adminUser {
	if d.legacy != "" && subtle.ConstantTimeCompare([]byte(token), []byte(d.legacy)) == 1 {
		return &adminUser{role: "admin"}
	}
	if len(d.users) == 0 || len(token) < 32 || len(token) > 256 || strings.HasPrefix(token, service.NodeTokenPrefix) || strings.HasPrefix(token, service.SessionTokenPrefix) {
		return nil
	}
	key := sha256.Sum256([]byte(token))
	var found *adminUser
	for i := range d.users {
		if subtle.ConstantTimeCompare(key[:], d.users[i].digest[:]) == 1 {
			found = &d.users[i]
		}
	}
	return found
}

// Only matched Gin route templates are admitted. New endpoints must explicitly
// opt in, including aliases. Device routes use their own authentication.
func (u *adminUser) allows(route string) bool {
	switch route {
	case "GET /admin/session", "GET /readyz", "GET /metrics",
		"GET /monitor/online", "GET /monitor/nodes/heartbeats",
		"GET /licenses", "GET /licenses/:id", "GET /license/getByID",
		"GET /products", "GET /products/:id", "GET /product/getByID",
		"GET /nodes", "GET /nodes/:id", "GET /node-devices/:device_code", "GET /node/getByID", "GET /node/getByDevice":
		return true
	case "POST /licenses/:id/renew", "POST /license/renewLicense",
		"POST /licenses/:id/force-offline",
		"POST /nodes/:id/ban", "POST /nodes/:id/unban", "POST /nodes/:id/force-offline", "POST /nodes/:id/restore-online",
		"POST /node/ban", "POST /node/unban", "POST /node/forceOffline", "POST /node/restoreOnline":
		return u.role == "operator" || u.role == "admin"
	case "GET /swagger/*any", "GET /audit-logs", "GET /products/:id/access-security",
		"GET /license-keys/:key", "GET /license/getByKey", "GET /license-cleanups/archived", "GET /license-cleanups/archived/:id/renewals",
		"GET /control-services", "GET /control-services/:id", "GET /node-capabilities", "GET /control-commands", "GET /control-commands/:id", "GET /licenses/:id/service-scope",
		"POST /control-services", "POST /control-services/:id/status", "PATCH /control-services/:id", "DELETE /control-services/:id", "POST /control-commands",
		"DELETE /node-bindings/session", "POST /products/:id/access-security", "POST /licenses/:id/device-grants",
		"POST /licenses", "POST /licenses/batch", "POST /licenses/lookup", "PUT /licenses/:id/service-scope",
		"PATCH /licenses/:id", "DELETE /licenses/:id", "POST /licenses/:id/revoke", "POST /licenses/:id/restore", "DELETE /licenses/:id/bindings",
		"POST /license-cleanups/preview", "DELETE /license-cleanups/invalid",
		"POST /license/createLicense", "POST /license/revokeLicense", "POST /license/deleteLicense", "POST /license/cleanLicenseBindings", "POST /license/update", "POST /license/cleanInvalidLicense",
		"POST /nodes", "PATCH /nodes/:id", "DELETE /nodes/:id", "POST /node-bindings", "DELETE /node-bindings", "DELETE /node-cleanups/unbound",
		"POST /node/createNode", "POST /node/addBinding", "POST /node/unbind", "POST /node/delete", "POST /node/cleanUnboundNode",
		"POST /products", "PATCH /products/:id", "DELETE /products/:id", "POST /products/versions", "POST /products/versions/release", "POST /products/versions/deprecate", "POST /products/versions/delete", "POST /products/min-supported-version",
		"POST /product/createProduct", "POST /product/createProductVersion", "POST /product/releaseNewVersion", "POST /product/setMinVersion", "POST /product/deprecateVersion", "POST /product/deleteVersion", "POST /product/deleteProduct":
		return u.role == "admin"
	}
	return false
}
