package platform

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"testing"
)

// A pointer converted to uintptr stays valid only when the conversion is
// written in the argument list of the system call itself (unsafe.Pointer
// rule 4); through a Go function, a stack that moves leaves it stale (PR 233
// review). No run can force that move between the conversion and the call,
// so the rule is checked in the source, of the files of every system.
func TestUintptrOnlyInSystemCall(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	fset := token.NewFileSet()
	isCall := func(e ast.Expr, name string) bool {
		c, ok := e.(*ast.CallExpr)
		if !ok {
			return false
		}
		switch f := c.Fun.(type) {
		case *ast.Ident:
			return f.Name == name
		case *ast.SelectorExpr:
			x, ok := f.X.(*ast.Ident)
			return ok && x.Name+"."+f.Sel.Name == name
		}
		return false
	}
	converts := func(e ast.Expr) bool {
		return isCall(e, "uintptr") && isCall(e.(*ast.CallExpr).Args[0], "unsafe.Pointer")
	}
	for _, name := range files {
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		allowed := map[ast.Node]bool{}
		ast.Inspect(file, func(n ast.Node) bool {
			e, ok := n.(ast.Expr)
			if !ok {
				return true
			}
			if isCall(e, "syscallSyscall") {
				for _, a := range e.(*ast.CallExpr).Args {
					allowed[a] = true
				}
			}
			if converts(e) && !allowed[e] {
				t.Errorf("%s: uintptr(unsafe.Pointer) outside the argument list of syscallSyscall", fset.Position(e.Pos()))
			}
			return true
		})
	}
}
