package api

import (
	"encoding/json"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"nexus-core/docs"
)

// Check the document actually served by Gin, including its default role.
// An empty security array intentionally suppresses the global administrator token.
func TestSwaggerRoutesAndCredentials(t *testing.T) {
	raw, err := os.ReadFile("../docs/swagger.json")
	if err != nil {
		t.Fatal(err)
	}
	var file, served any
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(docs.SwaggerInfo.ReadDoc()), &served); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(file, served) {
		t.Fatal("served Swagger document differs from docs/swagger.json")
	}
	var spec struct {
		Security            []map[string][]string
		SecurityDefinitions map[string]struct{ Type, Name, In string }
		Paths               map[string]map[string]struct {
			Security   []map[string][]string
			Parameters []struct {
				Name, In string
				Required bool
			}
		}
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"AdminBearer", "NodeBearer"} {
		d := spec.SecurityDefinitions[name]
		if d.Type != "apiKey" || d.Name != "Authorization" || d.In != "header" {
			t.Errorf("missing header definition for %s", name)
		}
	}
	router := defaultRoutes(t)
	params := regexp.MustCompile(`:(\w+)`)
	actual := map[string]bool{}
	for _, route := range router.Routes() {
		path := params.ReplaceAllString(route.Path, "{$1}")
		actual[route.Method+" "+path] = true
		// Compatibility aliases and the Swagger UI are outside the public REST reference.
		switch strings.Split(path, "/")[1] {
		case "product", "license", "node", "license-keys", "swagger":
			continue
		}
		if _, ok := spec.Paths[path][strings.ToLower(route.Method)]; !ok {
			t.Errorf("undocumented route %s %s", route.Method, path)
		}
	}
	for path, methods := range spec.Paths {
		for method, op := range methods {
			key := strings.ToUpper(method) + " " + path
			if !actual[key] {
				t.Errorf("no route for %s", key)
			}
			remaining := path
			for _, param := range op.Parameters {
				if param.In != "path" {
					continue
				}
				placeholder := "{" + param.Name + "}"
				if !param.Required || !strings.Contains(remaining, placeholder) {
					t.Errorf("%s has invalid path parameter %s", key, param.Name)
				}
				remaining = strings.Replace(remaining, placeholder, "", 1)
			}
			if strings.Contains(remaining, "{") {
				t.Errorf("%s missing required path parameters", key)
			}
			security := op.Security
			if security == nil {
				security = spec.Security
			}
			want := "AdminBearer"
			switch key {
			case "GET /health", "POST /access/register", "POST /access/heartbeat", "GET /access/ws", "POST /access/secure":
				if security == nil || len(security) != 0 {
					t.Errorf("%s should not inject a privileged token", key)
				}
				continue
			case "GET /node-control/ws", "POST /node-capabilities", "POST /control-commands/{id}/complete":
				want = "NodeBearer"
			}
			if len(security) != 1 || len(security[0]) != 1 || security[0][want] == nil {
				t.Errorf("%s should require %s, got %v", key, want, security)
			}
		}
	}
}
