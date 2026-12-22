package api

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"nexus-core/secureaccess"
)

func TestGraceConfiguration(t *testing.T) {
	const key = "NEXUS_OFFLINE_GRACE_SECONDS"
	t.Setenv(key, "")
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}
	if settings, err := readAccessSettings(); err != nil || settings.grace != 0 {
		t.Fatal("grace must be disabled by default")
	}
	for _, raw := range []string{"", "-1", "121", "2m", "1.5", "18446744073709551616"} {
		t.Run("reject-"+raw, func(t *testing.T) {
			t.Setenv(key, raw)
			defer func() {
				if recover() == nil {
					t.Fatal("invalid grace accepted")
				}
			}()
			NewAccessController()
		})
	}
}

func TestGraceOnlyOnSignedHeartbeat(t *testing.T) {
	for _, mode := range []string{"memory", "database"} {
		for _, setting := range []string{"0", "120"} {
			t.Run(mode+"-"+setting, func(t *testing.T) {
				t.Setenv("NEXUS_SEAT_MODE", mode)
				t.Setenv("NEXUS_OFFLINE_GRACE_SECONDS", setting)
				s, _ := secureScenario(t)
				p := secureProfile(t, s, "enable")
				send, signer := secureSocket(t, s), secureSigner(t)
				enroll := secureCall(t, p, signer, secureInput(s, "activate"), send, 200)
				if _, present := enroll["offline_grace"]; present {
					t.Fatal("activation granted offline use")
				}
				req := secureBeat(t, s, p, signer, enroll)
				for _, compact := range []bool{false, true} {
					before := time.Now()
					data := secureWireCall(t, p, signer, req, send, 200, compact)
					raw, present := data["offline_grace"]
					if setting == "0" {
						if present {
							t.Fatal("disabled grace emitted a field")
						}
						continue
					}
					b, err := json.Marshal(raw)
					var grant secureaccess.Grace
					if err != nil || json.Unmarshal(b, &grant) != nil || grant.IssuedAt.Before(before) ||
						grant.Until.Sub(grant.IssuedAt) != secureaccess.MaxGrace {
						t.Fatalf("wrong signed grace metadata %+v", grant)
					}
				}
				doJSON(t, s.router, "POST", "/licenses/"+uintString(s.licenseID)+"/force-offline", nil)
				secureWireCall(t, p, signer, req, send, 403, true)
			})
		}
	}
}
