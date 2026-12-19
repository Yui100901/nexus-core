package api

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/gin-gonic/gin"

	"nexus-core/global"
	"nexus-core/persistence/model"
)

func TestLicenseForceOffline(t *testing.T) {
	for _, mode := range []string{"memory", "database"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("NEXUS_SEAT_MODE", mode)
			s := newSimpleProductScenario(t, 3, 3)
			license := "/licenses/" + uintString(s.licenseID)
			path := license + "/force-offline"
			force := func() { t.Helper(); doJSON(t, s.router, "POST", path, nil) }
			read := func() any { t.Helper(); return doJSON(t, s.router, "GET", license, nil).Data }
			online := func(want int) {
				t.Helper()
				got := doJSON(t, s.router, "GET", "/monitor/online", nil).Data.(map[string]any)
				if int(got["total_online"].(float64)) != want {
					t.Fatalf("online seats = %v, want %d", got["total_online"], want)
				}
			}
			expectStatus(t, s.router, "", "POST", path, nil, 401)
			expectStatus(t, s.router, testAdminToken, "POST", "/licenses/0/force-offline", nil, 400)
			expectStatus(t, s.router, testAdminToken, "POST", "/licenses/9999/force-offline", nil, 404)
			before := read()
			force() // No active bindings yet.
			if !reflect.DeepEqual(read(), before) {
				t.Fatal("changed an inactive license")
			}

			a := activateSession(t, s, "a", "")
			s.register(t, "b")                           // Legacy client without a session.
			dormant := activateSession(t, s, "idle", "") // Has not sent a heartbeat.
			other := *s
			other.licenseKey = doJSON(t, s.router, "POST", "/licenses", gin.H{
				"product_id": s.productID, "validity_hours": 24, "max_nodes": 1, "max_concurrent": 1,
			}).Data.(map[string]any)["license_key"].(string)
			second := activateSession(t, &other, "a", "")
			beat := func(token, device string, want int) {
				t.Helper()
				expectStatus(t, s.router, token, "POST", sessionBeatPath, sessionBody(s, device), want)
			}
			keyBeat := func(device string, want int) {
				t.Helper()
				code, resp, err := s.heartbeatRaw(device)
				if err != nil || code != want || (want == 403 && (resp.Reason != "license_forced_offline" || resp.Retryable == nil || *resp.Retryable)) {
					t.Fatalf("key heartbeat %s returned %d %q, want %d: %v", device, code, resp.Reason, want, err)
				}
			}
			beat(a, "a", 200)
			keyBeat("b", 200)
			beat(second, "a", 200)
			online(3)
			before = read()
			force()
			force()
			online(1)
			if !reflect.DeepEqual(read(), before) {
				t.Fatal("changed license state, bindings or validity")
			}
			var logs []model.AuditLog
			if err := global.DB.Where("resource_type = 'license' AND resource_id = ? AND action = 'force_offline'", s.licenseID).Find(&logs).Error; err != nil {
				t.Fatal(err)
			}
			var payload map[string]int
			if len(logs) != 1 || logs[0].Operator != "admin" || json.Unmarshal(logs[0].Data, &payload) != nil || payload["affected_bindings"] != 3 {
				t.Fatal("expected one admin audit for three affected bindings")
			}
			beat(a, "a", 403)
			beat(dormant, "idle", 403)
			beat(second, "a", 200)
			for _, device := range []string{"a", "b", "idle"} {
				keyBeat(device, 403)
			}
			doJSON(t, s.router, "POST", license+"/renew", gin.H{"extra_hours": 12})
			keyBeat("b", 403)
			fresh := activateSession(t, s, "a", "")
			online(1)
			beat(fresh, "a", 200)
			beat(a, "a", 403)
			keyBeat("b", 403)
			if s.register(t, "b")["binding_established"] != false {
				t.Fatal("duplicate binding")
			}
			keyBeat("b", 200)
			keyBeat("idle", 403)
			online(3)
		})
	}
}

func TestLicenseForceOfflineRollback(t *testing.T) {
	for _, mode := range []string{"memory", "database"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("NEXUS_SEAT_MODE", mode)
			s := newSimpleProductScenario(t, 1, 1)
			path := "/licenses/" + uintString(s.licenseID) + "/force-offline"
			body := sessionBody(s, "a")
			token := activateSession(t, s, "a", "")
			expectStatus(t, s.router, token, "POST", sessionBeatPath, body, 200)
			exec := func(sql string) {
				t.Helper()
				if err := global.DB.Exec(sql).Error; err != nil {
					t.Fatal(err)
				}
			}
			const trigger = "CREATE TRIGGER reject_audit BEFORE INSERT ON audit_log BEGIN SELECT RAISE(ABORT,'test'); END"
			exec(trigger)
			expectStatus(t, s.router, testAdminToken, "POST", path, nil, 500)
			if doJSON(t, s.router, "GET", "/monitor/online", nil).Data.(map[string]any)["total_online"] != float64(1) {
				t.Fatal("failed sign-out released a seat")
			}
			expectStatus(t, s.router, token, "POST", sessionBeatPath, body, 200)
			exec("DROP TRIGGER reject_audit")
			doJSON(t, s.router, "POST", path, nil)
			exec(trigger)
			body["license_key"] = s.licenseKey
			expectStatus(t, s.router, "", "POST", "/access/register", body, 500)
			expectStatus(t, s.router, "", "POST", sessionBeatPath, body, 403)
		})
	}
}

func TestLicenseForceOfflineDoesNotOverrideDenials(t *testing.T) {
	s := newSimpleProductScenario(t, 1, 1)
	s.register(t, "a")
	license := "/licenses/" + uintString(s.licenseID)
	node := "/nodes/" + uintString(s.nodes["a"])
	body := sessionBody(s, "a")
	body["license_key"] = s.licenseKey
	post := func(path string) { t.Helper(); doJSON(t, s.router, "POST", path, gin.H{}) }
	post(node + "/ban")
	post(license + "/force-offline")
	expectStatus(t, s.router, "", "POST", "/access/register", body, 403)
	post(node + "/unban")
	expectStatus(t, s.router, "", "POST", sessionBeatPath, body, 403)
	s.register(t, "a")
	post(license + "/revoke")
	post(license + "/force-offline")
	expectStatus(t, s.router, "", "POST", "/access/register", body, 409)
	post(license + "/restore")
	expectStatus(t, s.router, "", "POST", sessionBeatPath, body, 403)
	s.register(t, "a")
	expectStatus(t, s.router, "", "POST", sessionBeatPath, body, 200)
}

func TestLicenseForceOfflineControlScope(t *testing.T) {
	s := newSimpleProductScenario(t, 1, 1)
	s.router = defaultRoutes(t)
	other := *s
	other.licenseKey = doJSON(t, s.router, "POST", "/licenses", gin.H{
		"product_id": s.productID, "validity_hours": 24, "max_nodes": 1, "max_concurrent": 1,
	}).Data.(map[string]any)["license_key"].(string)
	first := s.register(t, "a")["node_token"].(string)
	second := other.register(t, "a")["node_token"].(string)
	for _, name := range []string{"first", "second"} {
		doJSON(t, s.router, "POST", "/control-services", gin.H{"identifier": name, "name": name, "service_type": "command"})
	}
	report := func(token, name string, want int) {
		t.Helper()
		expectStatus(t, s.router, token, "POST", "/node-capabilities", gin.H{
			"node_id": s.nodes["a"], "service_identifier": name, "schema": gin.H{}, "protocol": "mqtt", "endpoint": name,
		}, want)
	}
	report(first, "first", 200)
	report(second, "second", 200)
	doJSON(t, s.router, "POST", "/licenses/"+uintString(s.licenseID)+"/force-offline", nil)
	report(first, "first", 403)
	report(second, "second", 200)
	expectStatus(t, s.router, testAdminToken, "POST", "/control-commands", gin.H{
		"node_id": s.nodes["a"], "service_identifier": "first", "payload": gin.H{},
	}, 403)
	s.register(t, "a")
	report(first, "first", 200)
}
