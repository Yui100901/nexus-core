package architecture

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"slices"
	"testing"
)

func TestDependencyRules(t *testing.T) {
	for _, tc := range []struct {
		from, dep      string
		standard, want bool
	}{
		{"domain/entity", "time", true, true},
		{"domain/entity", "gorm.io/gorm", false, false},
		{"domain/entity", "database/sql", true, false},
		{"domain/service/internal/seatlock", root + "persistence/repository", false, false},
		{"domain/service", root + "persistence/repository", false, true},
		{"domain/service", root + "persistence/base", false, false},
		{"domain/service", root + "api/dto", false, false},
		{"api", root + "persistence/model", false, false},
		{"api", root + "persistence/repository", false, false},
		{"persistence/repository", root + "domain/service", false, false},
		{"persistence/repository", root + "domain/entity", false, true},
	} {
		if got := allowed(layer(root+tc.from+"/sub"), tc.dep, tc.standard); got != tc.want {
			t.Errorf("%s -> %s: %v, want %v", tc.from, tc.dep, got, tc.want)
		}
	}
}

func checkMethodValues(t *testing.T, cfg *types.Config, fset *token.FileSet) {
	t.Helper()
	const src = `package fixture
 import (g "gorm.io/gorm"; "sync"; repo "nexus-core/persistence/repository")
 func methods(db *g.DB, cache *sync.Map){
  _ = repo.CountWhere
  _,_ = db.Transaction,db.WithContext
  _,_,_,_ = db.Where,db.Raw,db.DB,cache.Delete
 }`
	f, err := parser.ParseFile(fset, "fixture.go", src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, obj := range rejected(t, cfg, fset, root+"domain/service/fixture", []*ast.File{f}) {
		got = append(got, obj.Name())
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"CountWhere", "DB", "Raw", "Where"}) {
		t.Fatalf("unexpected violations: %v", got)
	}
}
