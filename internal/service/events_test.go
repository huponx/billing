package service

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	billingv1 "github.com/huponx/protogen/go/billing/v1"
)

// A write RPC publishes through withWorkspaceWrite (or by hand, for the ones that cannot). The read RPCs do not. This
// fails when a write RPC is added with plain withWorkspace.
func TestEveryWriteRPCPublishes(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "service.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	rpcs := map[string]bool{}
	for _, m := range billingv1.BillingService_ServiceDesc.Methods {
		rpcs[m.MethodName] = true
	}
	for _, s := range billingv1.BillingService_ServiceDesc.Streams {
		rpcs[s.StreamName] = true
	}
	seen := 0
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Recv == nil || !rpcs[fn.Name.Name] {
			continue
		}
		seen++
		name := fn.Name.Name
		var plain, write, publish bool
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok {
				switch id := c.Fun.(type) {
				case *ast.Ident:
					plain = plain || id.Name == "withWorkspace"
					write = write || id.Name == "withWorkspaceWrite"
				case *ast.SelectorExpr:
					publish = publish || id.Sel.Name == "publish"
				}
			}
			return true
		})
		// asked by the workspace service as itself: no workspace of the caller to publish to, nothing changes
		if name == "CountOwnedBills" {
			if plain || write || publish {
				t.Errorf("%s changes nothing and has no workspace member", name)
			}
			continue
		}
		// StreamEvents only reads: it relays what the writes publish
		isRead := strings.HasPrefix(name, "List") || strings.HasPrefix(name, "Get") || name == "StreamEvents"
		switch {
		case isRead && (write || publish):
			t.Errorf("%s is a read RPC and must not publish", name)
		case !isRead && !write && !publish:
			t.Errorf("%s is a write RPC and does not publish (use withWorkspaceWrite)", name)
		case !isRead && plain:
			t.Errorf("%s is a write RPC and uses withWorkspace", name)
		}
	}
	if seen != len(rpcs) {
		t.Errorf("service.go implements %d of the %d RPCs", seen, len(rpcs))
	}
}
