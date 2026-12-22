// Package architecture checks the production dependency graph selected by the
// Go toolchain. Integration tests may wire real databases across boundaries.
package architecture

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

const root = "nexus-core/"

// Internal dependencies are explicit. Subpackages inherit the closest rule.
// Empty lists mark leaf packages, including the pure domain and DTOs.
var dependencies = map[string][]string{
	"domain/entity":                    {},
	"domain/service/internal/seatlock": {},
	"domain/service":                   {"domain/entity", "domain/service/internal/seatlock", "deviceidentity", "global", "internal/totp", "monitor", "persistence/model", "persistence/repository", "secureaccess"},
	"persistence/base":                 {"domain/entity", "global", "persistence/model", "persistence/licensekey"},
	"persistence/repository":           {"domain/entity", "persistence/model", "persistence/licensekey"},
	"persistence/model":                {},
	"persistence/licensekey":           {},
	"api":                              {"api/dto", "docs", "domain/service", "global", "secureaccess"},
	"api/dto":                          {},
	"global":                           {},
	"internal/totp":                    {},
	"monitor":                          {},
	"deviceidentity":                   {},
	"secureaccess":                     {},
	"secureclient":                     {"deviceidentity", "secureaccess"},
}

func layer(path string) string {
	name := strings.TrimPrefix(path, root)
	for {
		if _, ok := dependencies[name]; ok {
			return name
		}
		i := strings.LastIndexByte(name, '/')
		if i < 0 {
			return ""
		}
		name = name[:i]
	}
}

func allowed(from, path string, standard bool) bool {
	if strings.HasPrefix(path, root) {
		to := layer(path)
		return from == to || slices.Contains(dependencies[from], strings.TrimPrefix(path, root))
	}
	if standard {
		return !strings.HasPrefix(path, "database/") || strings.HasPrefix(from, "persistence/")
	}
	return slices.Contains(external[from], path)
}

// Libraries are opt-in per layer. In particular, adding a new driver or
// wrapping it in a third-party package cannot bypass the storage boundary.
var external = map[string][]string{
	"api": {
		"github.com/eclipse/paho.mqtt.golang", "github.com/gin-gonic/gin", "github.com/gin-gonic/gin/binding",
		"github.com/gorilla/websocket", "github.com/swaggo/files", "github.com/swaggo/gin-swagger", "gopkg.in/yaml.v3", "gorm.io/gorm",
	},
	"domain/service":         {"github.com/eclipse/paho.mqtt.golang", "github.com/google/uuid", "github.com/gorilla/websocket", "gorm.io/gorm", "gorm.io/datatypes"},
	"persistence/base":       {"github.com/glebarez/sqlite", "gorm.io/driver/mysql", "gorm.io/driver/postgres", "gorm.io/gorm", "gorm.io/gorm/logger"},
	"persistence/model":      {"gorm.io/gorm", "gorm.io/datatypes"},
	"persistence/repository": {"gorm.io/gorm", "gorm.io/gorm/clause", "gorm.io/datatypes"},
	"persistence/licensekey": {"gorm.io/gorm"},
	"global":                 {"github.com/gin-gonic/gin", "github.com/google/uuid", "gopkg.in/yaml.v3", "gorm.io/gorm"},
	"secureaccess":           {"github.com/go-jose/go-jose/v4"},
	"secureclient":           {"github.com/eclipse/paho.mqtt.golang", "github.com/gorilla/websocket"},
}

type goPackage struct {
	ImportPath, Dir, Export string
	GoFiles, Imports        []string
	Standard                bool
}

func TestBackendBoundaries(t *testing.T) {
	// Use real build tags and compiled dependency types. Checking resolved
	// objects catches aliases and method values without flagging e.g. sync.Map.Delete.
	cmd := exec.Command("go", "list", "-mod=readonly", "-deps", "-export", "-json=ImportPath,Dir,Export,GoFiles,Imports,Standard", "./...")
	cmd.Dir = "../.."
	cmd.Stderr = os.Stderr
	data, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	pkgs := map[string]goPackage{}
	dec := json.NewDecoder(bytes.NewReader(data))
	for dec.More() {
		var p goPackage
		if err := dec.Decode(&p); err != nil {
			t.Fatal(err)
		}
		pkgs[p.ImportPath] = p
	}
	fset := token.NewFileSet()
	cfg := types.Config{Importer: importer.ForCompiler(fset, runtime.Compiler, func(path string) (io.ReadCloser, error) { return os.Open(pkgs[path].Export) })}
	for name := range dependencies {
		if _, ok := pkgs[root+name]; !ok {
			t.Errorf("missing layer %s; update dependency rules if it moved", name)
		}
	}
	for path, p := range pkgs {
		if !strings.HasPrefix(path, root) {
			continue
		}
		from := layer(path)
		if from == "" {
			if strings.HasPrefix(path, root+"domain/") || strings.HasPrefix(path, root+"persistence/") {
				t.Errorf("unclassified backend package %s", path)
			}
			continue
		}
		for _, dep := range p.Imports {
			if !allowed(from, dep, pkgs[dep].Standard) {
				t.Errorf("forbidden import: %s -> %s", path, dep)
			}
		}
		if from != "api" && from != "domain/service" {
			continue
		}
		var files []*ast.File
		for _, name := range p.GoFiles {
			f, err := parser.ParseFile(fset, filepath.Join(p.Dir, name), nil, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			files = append(files, f)
		}
		for id, obj := range rejected(t, &cfg, fset, path, files) {
			t.Errorf("%s: %s.%s is outside %s's responsibility", fset.Position(id.Pos()), obj.Pkg().Path(), obj.Name(), from)
		}
	}
	checkMethodValues(t, &cfg, fset)
}

func rejected(t *testing.T, cfg *types.Config, fset *token.FileSet, path string, files []*ast.File) map[*ast.Ident]types.Object {
	t.Helper()
	info := &types.Info{Uses: map[*ast.Ident]types.Object{}}
	if _, err := cfg.Check(path, fset, files, info); err != nil {
		t.Fatal(err)
	}
	bad := map[*ast.Ident]types.Object{}
	for id, obj := range info.Uses {
		if obj.Pkg() == nil {
			continue
		}
		file := filepath.Base(fset.PositionFor(id.Pos(), false).Filename)
		if !allowedSymbol(path, file, obj) {
			bad[id] = obj
		}
	}
	return bad
}

func allowedSymbol(path, file string, obj types.Object) bool {
	name := obj.Name()
	service := layer(path) == "domain/service"
	runtimeFile := path == root+"domain/service" && file == "runtime.go"
	switch obj.Pkg().Path() {
	case "gorm.io/gorm":
		if _, ok := obj.(*types.TypeName); ok && name == "DB" {
			return service || path == root+"api" && file == "engine.go"
		}
		return service && (name == "WithContext" || name == "Transaction")
	case "gorm.io/datatypes":
		return service && name == "JSON"
	case root + "persistence/repository":
		// Keep column names and free-form predicates out of business operations.
		switch name {
		case "CountWhere", "GetOneByUniqueColumn", "DeleteByUniqueColumn", "FindByColumn", "UpdateByColumn":
			return false
		}
	case root + "global":
		if name == "DB" || name == "GetConfig" {
			return runtimeFile || name == "GetConfig" && path == root+"api" && file == "legacy.go"
		}
	case root + "monitor":
		if name == "GlobalMonitor" || name == "GlobalStat" {
			return runtimeFile
		}
	}
	return true
}
