package app

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestAuthorizationPathsNameNoRole: what a caller may do is decided by the
// seat the records, the process tree, and the fence give (operator.go) and by
// Authorize's one rule (authorize.go), never by a role's name. These are the
// functions of that seam: none of them may read IsPersonal or
// Operator.Personal.
func TestAuthorizationPathsNameNoRole(t *testing.T) {
	seam := []string{
		"Authorize", "authorizeHub", "authorizeSeat", "authorizeEpic", "sameHubDir",
		"Seat", "seatHub", "Seated", "Channel", "User", "By",
		"UserGate", "OperatorGate", "ResolveOperator", "executionFenceRefused",
		"approvalRoute", "appointer", "endpointSeatOf", "EndpointHubDir",
	}
	seen := map[string]bool{}
	fset := token.NewFileSet()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || !contains(seam, fd.Name.Name) {
				continue
			}
			seen[fd.Name.Name] = true
			body := string(src[fset.Position(fd.Pos()).Offset:fset.Position(fd.End()).Offset])
			if strings.Contains(body, "IsPersonal") || strings.Contains(body, ".Personal()") {
				t.Errorf("%s: %s decides who may by a role's name; the decision is the seat (authorize.go)", name, fd.Name.Name)
			}
		}
	}
	for _, name := range seam {
		if !seen[name] {
			t.Errorf("the seam names %s, and no function of that name is in the package", name)
		}
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
