package api

import (
	"testing"

	"github.com/gin-gonic/gin"

	"nexus-core/domain/entity"
)

func TestNodeBanRequiresExplicitUnbanAPI(t *testing.T) {
	s := newSimpleProductScenario(t, 1, 1)
	s.register(t, "status-node")
	id := s.nodes["status-node"]
	path := "/nodes/" + uintString(id)
	access := gin.H{"device_code": "status-node", "license_key": s.licenseKey, "product_id": s.productID, "version_code": "1.0.0"}
	check := func(want int) {
		t.Helper()
		data := doJSON(t, s.router, "GET", path, nil).Data.(map[string]interface{})
		if got := int(data["status"].(float64)); got != want {
			t.Fatalf("node status=%d, want %d", got, want)
		}
	}
	expectStatus(t, s.router, testAdminToken, "POST", "/nodes/9999/restore-online", nil, 404)
	doJSON(t, s.router, "POST", path+"/ban", gin.H{"reason": "blocked"})
	for _, p := range []string{path + "/restore-online", path + "/force-offline", "/node/forceOffline", "/node/restoreOnline"} {
		expectStatus(t, s.router, testAdminToken, "POST", p, gin.H{"node_id": id, "reason": "stale"}, 409)
		check(entity.NodeStatusBanned)
	}
	expectStatus(t, s.router, "", "POST", "/access/register", access, 403)
	expectStatus(t, s.router, "", "POST", "/access/heartbeat", access, 403)
	expectStatus(t, s.router, testAdminToken, "POST", "/nodes/invalid/unban", gin.H{"node_id": id}, 400)
	expectStatus(t, s.router, testAdminToken, "POST", path+"/unban", gin.H{"node_id": id + 1}, 400)
	check(entity.NodeStatusBanned)
	doJSON(t, s.router, "POST", "/node/unban", gin.H{"node_id": id})
	check(entity.NodeStatusNormal)
	expectStatus(t, s.router, "", "POST", "/access/heartbeat", access, 200)
	doJSON(t, s.router, "POST", path+"/force-offline", gin.H{"reason": "restart"})
	check(entity.NodeStatusForcedOffline)
	expectStatus(t, s.router, testAdminToken, "POST", path+"/unban", nil, 409)
	doJSON(t, s.router, "POST", path+"/restore-online", nil)
	check(entity.NodeStatusNormal)
	expectStatus(t, s.router, testAdminToken, "POST", path+"/restore-online", nil, 409)
	expectStatus(t, s.router, "", "POST", "/access/heartbeat", access, 200)
}
