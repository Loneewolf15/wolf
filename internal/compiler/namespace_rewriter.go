package compiler

import (
	"fmt"
	"path/filepath"
	"strings"
	"wolf/internal/parser"
)

// NamespaceRewriter rewrites the AST to implement namespace isolation.
// It applies a namespace prefix to all declarations and rewrites property accesses
// that reference imported namespaces into flat prefixed names.
type NamespaceRewriter struct {
	asts []*parser.Program
}

func NewNamespaceRewriter(asts []*parser.Program) *NamespaceRewriter {
	return &NamespaceRewriter{asts: asts}
}

func (nr *NamespaceRewriter) Rewrite() {
	// Step 0: Collect all explicitly imported namespaces across all files
	importedDirs := make(map[string]bool)
	for _, ast := range nr.asts {
		for _, stmt := range ast.Statements {
			if s, ok := stmt.(*parser.ImportStmt); ok {
				base := filepath.Base(s.Path)
				ext := filepath.Ext(base)
				ns := strings.TrimSuffix(base, ext)
				importedDirs[ns] = true
			}
		}
	}

	// Step 1: Assign namespaces to each file based on their directory relative to the main file
	// ONLY if that directory was explicitly imported somewhere in the program!
	mainDir := ""
	if len(nr.asts) > 0 && nr.asts[0].Pos().File != "" {
		mainDir = filepath.Dir(nr.asts[0].Pos().File)
	}

	for i, ast := range nr.asts {
		if ast.Namespace == "" && ast.Pos().File != "" {
			// Do not implicitly namespace the main file (index 0)
			if i == 0 {
				continue
			}
			
			fileDir := filepath.Dir(ast.Pos().File)
			if fileDir == mainDir {
				continue
			}
			
			// Check if this directory was imported
			dirName := filepath.Base(fileDir)
			if importedDirs[dirName] {
				ast.Namespace = dirName
			}
		}
	}

	// Step 2: Rewrite declarations and imports per file
	for _, ast := range nr.asts {
		imports := make(map[string]string) // alias -> namespace

		// First pass: collect imports and rewrite declarations
		for _, stmt := range ast.Statements {
			switch s := stmt.(type) {
			case *parser.ImportStmt:
				// import "./pkg1" -> alias="pkg1", namespace="pkg1"
				// import "./pkg1" as p -> alias="p", namespace="pkg1"
				base := filepath.Base(s.Path)
				ext := filepath.Ext(base)
				ns := strings.TrimSuffix(base, ext)
				alias := ns
				if s.Alias != "" {
					alias = s.Alias
				}
				imports[alias] = ns

			case *parser.FuncDecl:
				if s.Name == "main" {
					fmt.Printf(">> DEBUG: found main() in %s, ast.Namespace=%q\n", ast.Pos().File, ast.Namespace)
				}
				if ast.Namespace != "" && !strings.HasPrefix(s.Name, ast.Namespace+"_") {
					s.Name = ast.Namespace + "_" + s.Name
				}
			case *parser.ClassDecl:
				if ast.Namespace != "" && !strings.HasPrefix(s.Name, ast.Namespace+"_") {
					s.Name = ast.Namespace + "_" + s.Name
				}
			case *parser.VarDecl:
				if ast.Namespace != "" && !strings.HasPrefix(s.Name, ast.Namespace+"_") {
					// Don't prefix $this or super
					if s.Name != "$this" && s.Name != "$super" {
						// VarDecl name has '$' prefix. We insert namespace after '$'
						if strings.HasPrefix(s.Name, "$") {
							s.Name = "$" + ast.Namespace + "_" + s.Name[1:]
						} else {
							s.Name = ast.Namespace + "_" + s.Name
						}
					}
				}
			}
		}

		// Second pass: rewrite property accesses to imported namespaces
		for _, stmt := range ast.Statements {
			nr.rewriteStmt(stmt, imports)
		}
	}
}

func (nr *NamespaceRewriter) rewriteStmt(stmt parser.Statement, imports map[string]string) {
	switch s := stmt.(type) {
	case *parser.ExpressionStmt:
		s.Expr = nr.rewriteExpr(s.Expr, imports)
	case *parser.VarDecl:
		if s.Value != nil {
			s.Value = nr.rewriteExpr(s.Value, imports)
		}
	case *parser.AssignStmt:
		s.Target = nr.rewriteExpr(s.Target, imports)
		s.Value = nr.rewriteExpr(s.Value, imports)
	case *parser.ReturnStmt:
		for i, v := range s.Values {
			s.Values[i] = nr.rewriteExpr(v, imports)
		}
	case *parser.IfStmt:
		s.Condition = nr.rewriteExpr(s.Condition, imports)
		nr.rewriteBlock(s.Body, imports)
		for _, elif := range s.ElseIfs {
			elif.Condition = nr.rewriteExpr(elif.Condition, imports)
			nr.rewriteBlock(elif.Body, imports)
		}
		if s.ElseBody != nil {
			nr.rewriteBlock(s.ElseBody, imports)
		}
	case *parser.WhileStmt:
		s.Condition = nr.rewriteExpr(s.Condition, imports)
		nr.rewriteBlock(s.Body, imports)
	case *parser.ForStmt:
		if s.Init != nil {
			nr.rewriteStmt(s.Init, imports)
		}
		if s.Condition != nil {
			s.Condition = nr.rewriteExpr(s.Condition, imports)
		}
		if s.Update != nil {
			nr.rewriteStmt(s.Update, imports) // Note: Update is a Statement
		}
		nr.rewriteBlock(s.Body, imports)
	case *parser.BlockStmt:
		nr.rewriteBlock(s, imports)
	case *parser.FuncDecl:
		if s.Body != nil {
			nr.rewriteBlock(s.Body, imports)
		}
	case *parser.ClassDecl:
		for _, m := range s.Methods {
			nr.rewriteStmt(m, imports)
		}
	}
}

func (nr *NamespaceRewriter) rewriteBlock(block *parser.BlockStmt, imports map[string]string) {
	if block == nil {
		return
	}
	for _, stmt := range block.Statements {
		nr.rewriteStmt(stmt, imports)
	}
}

func (nr *NamespaceRewriter) rewriteExpr(expr parser.Expression, imports map[string]string) parser.Expression {
	if expr == nil {
		return nil
	}
	switch e := expr.(type) {
	case *parser.BinaryExpr:
		e.Left = nr.rewriteExpr(e.Left, imports)
		e.Right = nr.rewriteExpr(e.Right, imports)
	case *parser.UnaryExpr:
		e.Operand = nr.rewriteExpr(e.Operand, imports)
	case *parser.CallExpr:
		e.Callee = nr.rewriteExpr(e.Callee, imports)
		for i, arg := range e.Args {
			e.Args[i] = nr.rewriteExpr(arg, imports)
		}
		for _, arg := range e.NamedArgs {
			arg.Value = nr.rewriteExpr(arg.Value, imports)
		}
	case *parser.PropertyAccess:
		// Check if Object is a DollarIdent or Identifier to an imported namespace
		lookupName := ""
		if v, ok := e.Object.(*parser.DollarIdent); ok {
			lookupName = v.Name
			if strings.HasPrefix(lookupName, "$") {
				lookupName = lookupName[1:]
			}
		} else if v, ok := e.Object.(*parser.Identifier); ok {
			lookupName = v.Name
		}
		
		if lookupName != "" {
			if ns, exists := imports[lookupName]; exists {
				// Rewrite to Identifier: "pkg1_collision_SharedName"
				// Note: if the property access was a class call, it's an Identifier. If a var, DollarIdent.
				// For namespaced functions, it's typically an Identifier (or DollarIdent if variable)
				// We'll rewrite to Identifier since usually namespaces contain funcs/classes.
				return &parser.Identifier{
					Name: ns + "_" + e.Property,
					Pos_: e.Pos_,
				}
			}
		}
		e.Object = nr.rewriteExpr(e.Object, imports)
	case *parser.StaticCall:
		for i, arg := range e.Args {
			e.Args[i] = nr.rewriteExpr(arg, imports)
		}
		if ns, exists := imports[e.Class]; exists {
			// Rewrite to a normal CallExpr because it's a module function call, not a class static method
			return &parser.CallExpr{
				Callee: &parser.Identifier{
					Name: ns + "_" + e.Method,
					Pos_: e.Pos_,
				},
				Args: e.Args,
				Pos_: e.Pos_,
			}
		}
	case *parser.IndexExpr:
		e.Object = nr.rewriteExpr(e.Object, imports)
		e.Index = nr.rewriteExpr(e.Index, imports)
	case *parser.ArrayLiteral:
		for i, el := range e.Elements {
			e.Elements[i] = nr.rewriteExpr(el, imports)
		}
	case *parser.MapLiteral:
		for i := range e.Keys {
			e.Keys[i] = nr.rewriteExpr(e.Keys[i], imports)
			e.Values[i] = nr.rewriteExpr(e.Values[i], imports)
		}
	}
	return expr
}
