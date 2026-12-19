// Package demoauth keeps administrative credentials out of client requests
// in the local, self-provisioning demo programs.
package demoauth

import (
	"errors"
	"net/http"
	"os"
	"strings"
)

func Authorize(req *http.Request, path, nodeToken string) error {
	var token string
	switch path {
	case "/access/register", "/access/heartbeat":
		return nil
	case "/node-capabilities":
		token = nodeToken
		if token == "" {
			return errors.New("node token required for capability reports")
		}
	case "/products", "/products/versions", "/licenses", "/control-services", "/control-commands":
		token = strings.TrimSpace(os.Getenv("NEXUS_ADMIN_TOKEN"))
		if token == "" {
			return errors.New("set NEXUS_ADMIN_TOKEN to provision demo data")
		}
	default:
		return errors.New("unrecognized demo operation")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return nil
}
