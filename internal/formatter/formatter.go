package formatter

import (
	"fmt"
	"strings"
	"wolf/internal/parser"
)

type Formatter struct {
	indentLevel int
}

func New() *Formatter {
	return &Formatter{}
}

func (f *Formatter) indent() string {
	return strings.Repeat("    ", f.indentLevel)
}

func (f *Formatter) Format(n parser.Node) string {
	if n == nil {
		return ""
	}

	switch node := n.(type) {
	case *parser.Program:
		return f.formatProgram(node)
	case *parser.ExpressionStmt:
		return f.formatExpressionStmt(node)
	case *parser.ImportStmt:
		return f.formatImportStmt(node)
	case *parser.VarDecl:
		return f.formatVarDecl(node)
	case *parser.AssignStmt:
		return f.formatAssignStmt(node)
	case *parser.ReturnStmt:
		return f.formatReturnStmt(node)
	case *parser.IfStmt:
		return f.formatIfStmt(node)
	case *parser.ElseIfClause:
		return f.formatElseIfClause(node)
	case *parser.ForStmt:
		return f.formatForStmt(node)
	case *parser.ForeachStmt:
		return f.formatForeachStmt(node)
	case *parser.WhileStmt:
		return f.formatWhileStmt(node)
	case *parser.MatchStmt:
		return f.formatMatchStmt(node)
	case *parser.MatchArm:
		return f.formatMatchArm(node)
	case *parser.BlockStmt:
		return f.formatBlockStmt(node)
	case *parser.FuncDecl:
		return f.formatFuncDecl(node)
	case *parser.Param:
		return f.formatParam(node)
	case *parser.ReturnTypeSpec:
		return f.formatReturnTypeSpec(node)
	case *parser.ClassDecl:
		return f.formatClassDecl(node)
	case *parser.InterfaceDecl:
		return f.formatInterfaceDecl(node)
	case *parser.InterfaceMethod:
		return f.formatInterfaceMethod(node)
	case *parser.EnumDecl:
		return f.formatEnumDecl(node)
	case *parser.PropertyDecl:
		return f.formatPropertyDecl(node)
	case *parser.TryCatchStmt:
		return f.formatTryCatchStmt(node)
	case *parser.NamespaceDecl:
		return f.formatNamespaceDecl(node)
	case *parser.MLBlockStmt:
		return f.formatMLBlockStmt(node)
	case *parser.SuperviseBlockStmt:
		return f.formatSuperviseBlockStmt(node)
	case *parser.SpawnStmt:
		return f.formatSpawnStmt(node)
	case *parser.TraceBlockStmt:
		return f.formatTraceBlockStmt(node)
	case *parser.ParallelStmt:
		return f.formatParallelStmt(node)
	case *parser.DestructureAssign:
		return f.formatDestructureAssign(node)
	case *parser.DollarIdent:
		return f.formatDollarIdent(node)
	case *parser.Identifier:
		return f.formatIdentifier(node)
	case *parser.IntLiteral:
		return f.formatIntLiteral(node)
	case *parser.FloatLiteral:
		return f.formatFloatLiteral(node)
	case *parser.StringLiteral:
		return f.formatStringLiteral(node)
	case *parser.InterpolatedString:
		return f.formatInterpolatedString(node)
	case *parser.BoolLiteral:
		return f.formatBoolLiteral(node)
	case *parser.NilLiteral:
		return f.formatNilLiteral(node)
	case *parser.Wildcard:
		return f.formatWildcard(node)
	case *parser.ArrayLiteral:
		return f.formatArrayLiteral(node)
	case *parser.MapLiteral:
		return f.formatMapLiteral(node)
	case *parser.BinaryExpr:
		return f.formatBinaryExpr(node)
	case *parser.UnaryExpr:
		return f.formatUnaryExpr(node)
	case *parser.PostfixExpr:
		return f.formatPostfixExpr(node)
	case *parser.CallExpr:
		return f.formatCallExpr(node)
	case *parser.NamedArg:
		return f.formatNamedArg(node)
	case *parser.PropertyAccess:
		return f.formatPropertyAccess(node)
	case *parser.MethodCall:
		return f.formatMethodCall(node)
	case *parser.StaticCall:
		return f.formatStaticCall(node)
	case *parser.EnumAccess:
		return f.formatEnumAccess(node)
	case *parser.IndexExpr:
		return f.formatIndexExpr(node)
	case *parser.NewExpr:
		return f.formatNewExpr(node)
	case *parser.ClosureExpr:
		return f.formatClosureExpr(node)
	case *parser.AsyncExpr:
		return f.formatAsyncExpr(node)
	case *parser.AwaitExpr:
		return f.formatAwaitExpr(node)
	case *parser.ChannelExpr:
		return f.formatChannelExpr(node)
	case *parser.SendExpr:
		return f.formatSendExpr(node)
	case *parser.ReceiveExpr:
		return f.formatReceiveExpr(node)
	case *parser.ErrorExpr:
		return f.formatErrorExpr(node)
	case *parser.StringConcat:
		return f.formatStringConcat(node)
	case *parser.PrintExpr:
		return f.formatPrintExpr(node)
	default:
		return fmt.Sprintf("/* unhandled node: %T */", n)
	}
}

func (f *Formatter) formatProgram(node *parser.Program) string {
	var sb strings.Builder
	for _, s := range node.Statements {
		sb.WriteString(f.Format(s))
		sb.WriteString("\n")
	}
	return sb.String()
}

func (f *Formatter) formatExpressionStmt(node *parser.ExpressionStmt) string {
	return f.indent() + f.Format(node.Expr)
}

func (f *Formatter) formatImportStmt(node *parser.ImportStmt) string {
	return "/* TODO: ImportStmt */"
}

func (f *Formatter) formatVarDecl(node *parser.VarDecl) string {
	if node.Value != nil {
		return f.indent() + node.Name + " = " + f.Format(node.Value)
	}
	return f.indent() + "var " + node.Name
}

func (f *Formatter) formatAssignStmt(node *parser.AssignStmt) string {
	return f.indent() + f.Format(node.Target) + " = " + f.Format(node.Value)
}

func (f *Formatter) formatReturnStmt(node *parser.ReturnStmt) string {
	if len(node.Values) == 0 {
		return f.indent() + "return"
	}
	var sb strings.Builder
	sb.WriteString(f.indent() + "return ")
	for i, v := range node.Values {
		sb.WriteString(f.Format(v))
		if i < len(node.Values)-1 {
			sb.WriteString(", ")
		}
	}
	return sb.String()
}

func (f *Formatter) formatIfStmt(node *parser.IfStmt) string {
	var sb strings.Builder
	sb.WriteString(f.indent() + "if (" + f.Format(node.Condition) + ") {\n")
	if node.Body != nil {
		sb.WriteString(f.Format(node.Body))
	}
	sb.WriteString(f.indent() + "}")
	for _, eif := range node.ElseIfs {
		sb.WriteString(" else if (" + f.Format(eif.Condition) + ") {\n")
		if eif.Body != nil {
			sb.WriteString(f.Format(eif.Body))
		}
		sb.WriteString(f.indent() + "}")
	}
	if node.ElseBody != nil {
		sb.WriteString(" else {\n")
		sb.WriteString(f.Format(node.ElseBody))
		sb.WriteString(f.indent() + "}")
	}
	return sb.String()
}

func (f *Formatter) formatElseIfClause(node *parser.ElseIfClause) string {
	return "/* TODO: ElseIfClause */"
}

func (f *Formatter) formatForStmt(node *parser.ForStmt) string {
	var sb strings.Builder
	sb.WriteString(f.indent() + "for ")
	if node.Init != nil {
		sb.WriteString(f.Format(node.Init))
	}
	sb.WriteString("; ")
	if node.Condition != nil {
		sb.WriteString(f.Format(node.Condition))
	}
	sb.WriteString("; ")
	if node.Update != nil {
		sb.WriteString(f.Format(node.Update))
	}
	sb.WriteString(" {\n")
	if node.Body != nil {
		sb.WriteString(f.Format(node.Body))
	}
	sb.WriteString(f.indent() + "}")
	return sb.String()
}

func (f *Formatter) formatForeachStmt(node *parser.ForeachStmt) string {
	return "/* TODO: ForeachStmt */"
}

func (f *Formatter) formatWhileStmt(node *parser.WhileStmt) string {
	return "/* TODO: WhileStmt */"
}

func (f *Formatter) formatMatchStmt(node *parser.MatchStmt) string {
	return "/* TODO: MatchStmt */"
}

func (f *Formatter) formatMatchArm(node *parser.MatchArm) string {
	return "/* TODO: MatchArm */"
}

func (f *Formatter) formatBlockStmt(node *parser.BlockStmt) string {
	f.indentLevel++
	var sb strings.Builder
	for _, s := range node.Statements {
		sb.WriteString(f.Format(s))
		sb.WriteString("\n")
	}
	f.indentLevel--
	return sb.String()
}

func (f *Formatter) formatFuncDecl(node *parser.FuncDecl) string {
	var sb strings.Builder
	sb.WriteString(f.indent() + "func " + node.Name + "(")
	for i, p := range node.Params {
		sb.WriteString(f.Format(p))
		if i < len(node.Params)-1 {
			sb.WriteString(", ")
		}
	}
	sb.WriteString(") {\n")
	if node.Body != nil {
		sb.WriteString(f.Format(node.Body))
	}
	sb.WriteString(f.indent() + "}")
	return sb.String()
}

func (f *Formatter) formatParam(node *parser.Param) string {
	if node.TypeName != "" {
		return node.Name + " " + node.TypeName
	}
	return node.Name
}

func (f *Formatter) formatReturnTypeSpec(node *parser.ReturnTypeSpec) string {
	return "/* TODO: ReturnTypeSpec */"
}

func (f *Formatter) formatClassDecl(node *parser.ClassDecl) string {
	var sb strings.Builder
	sb.WriteString(f.indent() + "class " + node.Name + " {\n")
	f.indentLevel++
	for _, p := range node.Properties {
		sb.WriteString(f.Format(p))
		sb.WriteString("\n")
	}
	if len(node.Properties) > 0 && len(node.Methods) > 0 {
		sb.WriteString("\n")
	}
	for _, m := range node.Methods {
		sb.WriteString(f.Format(m))
		sb.WriteString("\n")
	}
	f.indentLevel--
	sb.WriteString(f.indent() + "}")
	return sb.String()
}

func (f *Formatter) formatInterfaceDecl(node *parser.InterfaceDecl) string {
	return "/* TODO: InterfaceDecl */"
}

func (f *Formatter) formatInterfaceMethod(node *parser.InterfaceMethod) string {
	return "/* TODO: InterfaceMethod */"
}

func (f *Formatter) formatEnumDecl(node *parser.EnumDecl) string {
	return "/* TODO: EnumDecl */"
}

func (f *Formatter) formatPropertyDecl(node *parser.PropertyDecl) string {
	if node.Default != nil {
		return f.indent() + node.Name + " = " + f.Format(node.Default)
	}
	return f.indent() + node.Name
}

func (f *Formatter) formatTryCatchStmt(node *parser.TryCatchStmt) string {
	return "/* TODO: TryCatchStmt */"
}

func (f *Formatter) formatNamespaceDecl(node *parser.NamespaceDecl) string {
	return "/* TODO: NamespaceDecl */"
}

func (f *Formatter) formatMLBlockStmt(node *parser.MLBlockStmt) string {
	return "/* TODO: MLBlockStmt */"
}

func (f *Formatter) formatSuperviseBlockStmt(node *parser.SuperviseBlockStmt) string {
	return "/* TODO: SuperviseBlockStmt */"
}

func (f *Formatter) formatSpawnStmt(node *parser.SpawnStmt) string {
	return "/* TODO: SpawnStmt */"
}

func (f *Formatter) formatTraceBlockStmt(node *parser.TraceBlockStmt) string {
	return "/* TODO: TraceBlockStmt */"
}

func (f *Formatter) formatParallelStmt(node *parser.ParallelStmt) string {
	return "/* TODO: ParallelStmt */"
}

func (f *Formatter) formatDestructureAssign(node *parser.DestructureAssign) string {
	return "/* TODO: DestructureAssign */"
}

func (f *Formatter) formatDollarIdent(node *parser.DollarIdent) string {
	return node.Name
}

func (f *Formatter) formatIdentifier(node *parser.Identifier) string {
	return node.Name
}

func (f *Formatter) formatFloatLiteral(node *parser.FloatLiteral) string {
	return node.Value
}

func (f *Formatter) formatIntLiteral(node *parser.IntLiteral) string {
	return node.Value
}

func (f *Formatter) formatStringLiteral(node *parser.StringLiteral) string {
	return fmt.Sprintf("\"%s\"", node.Value)
}

func (f *Formatter) formatInterpolatedString(node *parser.InterpolatedString) string {
	var sb strings.Builder
	sb.WriteString("\"")
	for _, p := range node.Parts {
		if str, ok := p.(*parser.StringLiteral); ok {
			sb.WriteString(str.Value)
		} else {
			sb.WriteString("{")
			sb.WriteString(f.Format(p))
			sb.WriteString("}")
		}
	}
	sb.WriteString("\"")
	return sb.String()
}

func (f *Formatter) formatBoolLiteral(node *parser.BoolLiteral) string {
	return "/* TODO: BoolLiteral */"
}

func (f *Formatter) formatNilLiteral(node *parser.NilLiteral) string {
	return "/* TODO: NilLiteral */"
}

func (f *Formatter) formatWildcard(node *parser.Wildcard) string {
	return "/* TODO: Wildcard */"
}

func (f *Formatter) formatArrayLiteral(node *parser.ArrayLiteral) string {
	var sb strings.Builder
	sb.WriteString("[")
	for i, e := range node.Elements {
		sb.WriteString(f.Format(e))
		if i < len(node.Elements)-1 {
			sb.WriteString(", ")
		}
	}
	sb.WriteString("]")
	return sb.String()
}

func (f *Formatter) formatMapLiteral(node *parser.MapLiteral) string {
	return "/* TODO: MapLiteral */"
}

func (f *Formatter) formatBinaryExpr(node *parser.BinaryExpr) string {
	return f.Format(node.Left) + " " + node.Op + " " + f.Format(node.Right)
}

func (f *Formatter) formatUnaryExpr(node *parser.UnaryExpr) string {
	return "/* TODO: UnaryExpr */"
}

func (f *Formatter) formatPostfixExpr(node *parser.PostfixExpr) string {
	return "/* TODO: PostfixExpr */"
}

func (f *Formatter) formatCallExpr(node *parser.CallExpr) string {
	var sb strings.Builder
	sb.WriteString(f.Format(node.Callee) + "(")
	for i, arg := range node.Args {
		sb.WriteString(f.Format(arg))
		if i < len(node.Args)-1 {
			sb.WriteString(", ")
		}
	}
	sb.WriteString(")")
	return sb.String()
}

func (f *Formatter) formatNamedArg(node *parser.NamedArg) string {
	return "/* TODO: NamedArg */"
}

func (f *Formatter) formatPropertyAccess(node *parser.PropertyAccess) string {
	return f.Format(node.Object) + "->" + node.Property
}

func (f *Formatter) formatMethodCall(node *parser.MethodCall) string {
	var sb strings.Builder
	sb.WriteString(f.Format(node.Object) + "->" + node.Method + "(")
	for i, arg := range node.Args {
		sb.WriteString(f.Format(arg))
		if i < len(node.Args)-1 {
			sb.WriteString(", ")
		}
	}
	sb.WriteString(")")
	return sb.String()
}

func (f *Formatter) formatStaticCall(node *parser.StaticCall) string {
	return "/* TODO: StaticCall */"
}

func (f *Formatter) formatEnumAccess(node *parser.EnumAccess) string {
	return "/* TODO: EnumAccess */"
}

func (f *Formatter) formatIndexExpr(node *parser.IndexExpr) string {
	return "/* TODO: IndexExpr */"
}

func (f *Formatter) formatNewExpr(node *parser.NewExpr) string {
	var sb strings.Builder
	sb.WriteString("new ")
	sb.WriteString(f.Format(node.ClassExpr))
	sb.WriteString("(")
	for i, arg := range node.Args {
		sb.WriteString(f.Format(arg))
		if i < len(node.Args)-1 {
			sb.WriteString(", ")
		}
	}
	sb.WriteString(")")
	return sb.String()
}

func (f *Formatter) formatClosureExpr(node *parser.ClosureExpr) string {
	return "/* TODO: ClosureExpr */"
}

func (f *Formatter) formatAsyncExpr(node *parser.AsyncExpr) string {
	return "/* TODO: AsyncExpr */"
}

func (f *Formatter) formatAwaitExpr(node *parser.AwaitExpr) string {
	return "/* TODO: AwaitExpr */"
}

func (f *Formatter) formatChannelExpr(node *parser.ChannelExpr) string {
	return "/* TODO: ChannelExpr */"
}

func (f *Formatter) formatSendExpr(node *parser.SendExpr) string {
	return "/* TODO: SendExpr */"
}

func (f *Formatter) formatReceiveExpr(node *parser.ReceiveExpr) string {
	return "/* TODO: ReceiveExpr */"
}

func (f *Formatter) formatErrorExpr(node *parser.ErrorExpr) string {
	return "/* TODO: ErrorExpr */"
}

func (f *Formatter) formatStringConcat(node *parser.StringConcat) string {
	return f.Format(node.Left) + " . " + f.Format(node.Right)
}

func (f *Formatter) formatPrintExpr(node *parser.PrintExpr) string {
	return "print(" + f.Format(node.Arg) + ")"
}

