package service

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const reasonsFile = "../../reasons.json"

// storeReasons are the values of the Reason* constants of the store, read from its source.
func storeReasons(t *testing.T) map[string]string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "../store/reasons.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, sp := range gd.Specs {
			vs := sp.(*ast.ValueSpec)
			for i, n := range vs.Names {
				if !strings.HasPrefix(n.Name, "Reason") {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok {
					t.Fatalf("%s is not a string literal", n.Name)
				}
				out[n.Name] = strings.Trim(lit.Value, `"`)
			}
		}
	}
	return out
}

// Every reason the store declares is listed (with its params) and nothing else is, apart from the few of gocommon.
func TestReasonsListEveryConstantOfTheStore(t *testing.T) {
	declared := storeReasons(t)
	listed := map[string]bool{}
	for _, r := range Reasons {
		if listed[r.Reason] {
			t.Errorf("%q is listed twice", r.Reason)
		}
		listed[r.Reason] = true
		if !regexp.MustCompile(`^[a-z][a-z0-9_]*$`).MatchString(r.Reason) {
			t.Errorf("%q is not snake_case", r.Reason)
		}
	}
	values := map[string]bool{}
	for name, v := range declared {
		values[v] = true
		if !listed[v] {
			t.Errorf("store.%s (%q) is not in service.Reasons", name, v)
		}
	}
	external := map[string]bool{"key_reused": true, "page_size_negative": true}
	for _, r := range Reasons {
		if !values[r.Reason] && !external[r.Reason] {
			t.Errorf("%q is listed but no constant of the store declares it", r.Reason)
		}
	}
}

// The store raises its errors with the constants only: a literal reason would be missing from the list.
func TestNoLiteralReasonsInTheStore(t *testing.T) {
	files, err := filepath.Glob("../store/*.go")
	if err != nil || len(files) == 0 {
		t.Fatal(err, files)
	}
	literal := regexp.MustCompile(`WithReason\("|\b(invalidR|precond|notFoundR|denied)\("`)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			if literal.MatchString(line) && !strings.Contains(line, "account_not_writable") {
				t.Errorf("%s:%d uses a literal reason: %s", f, i+1, strings.TrimSpace(line))
			}
		}
	}
}

func marshalReasons() []byte {
	b, _ := json.MarshalIndent(map[string]any{"reasons": Reasons}, "", "  ")
	return append(b, '\n')
}

// billing/reasons.json is the list for the people who translate the errors; UPDATE_REASONS=1 rewrites it.
func TestReasonsFile(t *testing.T) {
	want := marshalReasons()
	if os.Getenv("UPDATE_REASONS") != "" {
		if err := os.WriteFile(reasonsFile, want, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	got, err := os.ReadFile(reasonsFile)
	if err != nil {
		t.Fatalf("%v (UPDATE_REASONS=1 go test ./internal/service -run TestReasonsFile writes it)", err)
	}
	if !bytes.Equal(got, want) {
		t.Error("billing/reasons.json is out of date: UPDATE_REASONS=1 go test ./internal/service -run TestReasonsFile")
	}
}
