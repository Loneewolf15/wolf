// Package emitter also contains the LLVM IR code generator.
// LLVMEmitter transforms WIR into LLVM IR text (.ll files).
// This emitter produces LLVM IR directly as text — no external
// Go dependencies required (no llir/llvm package needed).
package emitter

import (
	"fmt"
	"strings"

	"wolf/internal/ir"
)

// LLVMEmitter generates LLVM IR text from WIR.
type LLVMEmitter struct {
	CompilerMode    string // e.g. "api", "script", "mcu"
	TargetTriple    string // auto-detected or set by compiler
	IsCGI           bool   // whether to emit CGI adapter instead of HTTP engine
	usedDynamicInst bool   // tracks if wolf_instantiate_dynamic was called
	buf             strings.Builder
	stringConsts    map[string]string // value → @.str.N label
	strCounter      int
	localCounter    int
	labelCounter    int
	indent          int
	varTypes        map[string]string
	varClass        map[string]string // varName → ClassName for object instances
	propClass       map[string]string // propName → ClassName from model factory
	classExtends    map[string]string // ClassName → ParentClassName
	funcSigs        map[string]*ir.Function
	capturedVars    map[string]bool
	currentRetType  string
	declaredExterns map[string]bool
	emittedTypes    map[string]string // register → actual LLVM type emitted
	funcWrappers    map[string]bool   // track wrapper generation
	closureCounter  int               // unique ID for each closure function
	closureDefs     strings.Builder   // top-level closure definitions to emit before main
	errHandlerStack []string          // stack of %catch_block labels for error unwinding
	Errors          []string          // non-fatal compiler diagnostics during IR emission
	Warnings        []string          // compiler warnings (e.g. N+1 queries)
	inLoopDepth     int               // tracks loop depth for N+1 query detection
	RequiresCurl    bool              // flag if outbound HTTP features are used
	RequiresRedis   bool              // flag if Redis features are used
	Shared          bool              // if true, emit wolf_app_main instead of main
	CgoFuncs        []CGOFunction     // parsed CGO functions to declare
	cgoFuncsMap     map[string]bool   // quick lookup for CGO functions

	// intUnboxFuncs is the set of user-defined Wolf functions that are provably
	// "integer-pure": every parameter is used only in integer arithmetic/comparison
	// contexts, and every return value is a plain integer. Such functions are emitted
	// with native i64 signatures instead of ptr, eliminating wolf_val_int() heap
	// allocations on recursive integer-only paths (e.g. fib, factorials, counters).
	// Populated during the pre-pass in Emit().
	intUnboxFuncs map[string]bool
}

// NewLLVMEmitter creates a new LLVM IR emitter.
func NewLLVMEmitter() *LLVMEmitter {
	e := &LLVMEmitter{
		stringConsts:    make(map[string]string),
		varTypes:        make(map[string]string),
		varClass:        make(map[string]string),
		capturedVars:    make(map[string]bool),
		propClass:       make(map[string]string),
		classExtends:    make(map[string]string),
		funcSigs:        make(map[string]*ir.Function),
		declaredExterns: make(map[string]bool),
		emittedTypes:    make(map[string]string),
		funcWrappers:    make(map[string]bool),
		intUnboxFuncs:   make(map[string]bool),
	}
	e.registerStdlib()
	return e
}

func (e *LLVMEmitter) registerStdlib() {
	// Redis
	e.funcSigs["wolf_redis_connect"] = &ir.Function{Name: "wolf_redis_connect", ReturnTypes: []string{"ptr"}, Params: []*ir.Param{{Type: "ptr"}, {Type: "i64"}, {Type: "ptr"}}}
	e.funcSigs["wolf_redis_get"] = &ir.Function{Name: "wolf_redis_get", ReturnTypes: []string{"ptr"}, Params: []*ir.Param{{Type: "ptr"}, {Type: "ptr"}}}
	e.funcSigs["wolf_redis_set"] = &ir.Function{Name: "wolf_redis_set", ReturnTypes: []string{"void"}, Params: []*ir.Param{{Type: "ptr"}, {Type: "ptr"}, {Type: "i64"}}}

	// HTTP / URL
	e.funcSigs["wolf_http_req_query"] = &ir.Function{Name: "wolf_http_req_query", ReturnTypes: []string{"ptr"}, Params: []*ir.Param{{Type: "ptr"}}}
	e.funcSigs["wolf_url_encode"] = &ir.Function{Name: "wolf_url_encode", ReturnTypes: []string{"ptr"}, Params: []*ir.Param{{Type: "ptr"}}}
	e.funcSigs["wolf_url_decode"] = &ir.Function{Name: "wolf_url_decode", ReturnTypes: []string{"ptr"}, Params: []*ir.Param{{Type: "ptr"}}}
	e.funcSigs["wolf_http_header"] = &ir.Function{Name: "wolf_http_header", ReturnTypes: []string{"void"}, Params: []*ir.Param{{Type: "ptr"}, {Type: "ptr"}}}
	e.funcSigs["wolf_http_status"] = &ir.Function{Name: "wolf_http_status", ReturnTypes: []string{"void"}, Params: []*ir.Param{{Type: "i64"}}}
	e.funcSigs["wolf_http_query"] = &ir.Function{Name: "wolf_http_query", ReturnTypes: []string{"ptr"}, Params: []*ir.Param{{Type: "ptr"}}}
	e.funcSigs["wolf_strings_isempty"] = &ir.Function{Name: "wolf_strings_isempty", ReturnTypes: []string{"i1"}, Params: []*ir.Param{{Type: "ptr"}}}
	e.funcSigs["wolf_math_randomint"] = &ir.Function{Name: "wolf_math_randomint", ReturnTypes: []string{"i64"}, Params: []*ir.Param{{Type: "i64"}}}

	// Strings
	e.funcSigs["wolf_strings_length"] = &ir.Function{Name: "wolf_strings_length", ReturnTypes: []string{"i64"}, Params: []*ir.Param{{Type: "ptr"}}}
	e.funcSigs["wolf_strings_substring"] = &ir.Function{Name: "wolf_strings_substring", ReturnTypes: []string{"ptr"}, Params: []*ir.Param{{Type: "ptr"}, {Type: "i64"}, {Type: "i64"}}}
	e.funcSigs["wolf_strings_charcode_at"] = &ir.Function{Name: "wolf_strings_charcode_at", ReturnTypes: []string{"i64"}, Params: []*ir.Param{{Type: "ptr"}, {Type: "i64"}}}
	e.funcSigs["wolf_int_gte"] = &ir.Function{Name: "wolf_int_gte", ReturnTypes: []string{"ptr"}, Params: []*ir.Param{{Type: "ptr"}, {Type: "ptr"}}}
	e.funcSigs["wolf_is_ascii_digit"] = &ir.Function{Name: "wolf_is_ascii_digit", ReturnTypes: []string{"ptr"}, Params: []*ir.Param{{Type: "ptr"}}}
	e.funcSigs["wolf_is_ascii_alpha"] = &ir.Function{Name: "wolf_is_ascii_alpha", ReturnTypes: []string{"ptr"}, Params: []*ir.Param{{Type: "ptr"}}}
	e.funcSigs["wolf_token_type_eq"] = &ir.Function{Name: "wolf_token_type_eq", ReturnTypes: []string{"ptr"}, Params: []*ir.Param{{Type: "ptr"}, {Type: "ptr"}}}
	// Database
	e.funcSigs["wolf_db_connect"] = &ir.Function{Name: "wolf_db_connect", ReturnTypes: []string{"ptr"}, Params: []*ir.Param{{Type: "ptr"}, {Type: "ptr"}, {Type: "ptr"}, {Type: "ptr"}}}
	e.funcSigs["wolf_db_prepare"] = &ir.Function{Name: "wolf_db_prepare", ReturnTypes: []string{"ptr"}, Params: []*ir.Param{{Type: "ptr"}, {Type: "ptr"}}}
	e.funcSigs["wolf_db_bind"] = &ir.Function{Name: "wolf_db_bind", ReturnTypes: []string{"void"}, Params: []*ir.Param{{Type: "ptr"}, {Type: "ptr"}, {Type: "ptr"}}}
	e.funcSigs["wolf_db_execute"] = &ir.Function{Name: "wolf_db_execute", ReturnTypes: []string{"i64"}, Params: []*ir.Param{{Type: "ptr"}}}
	e.funcSigs["wolf_db_fetch_all"] = &ir.Function{Name: "wolf_db_fetch_all", ReturnTypes: []string{"ptr"}, Params: []*ir.Param{{Type: "ptr"}}}
	e.funcSigs["wolf_db_fetch_one"] = &ir.Function{Name: "wolf_db_fetch_one", ReturnTypes: []string{"ptr"}, Params: []*ir.Param{{Type: "ptr"}}}
	e.funcSigs["wolf_db_row_count"] = &ir.Function{Name: "wolf_db_row_count", ReturnTypes: []string{"i64"}, Params: []*ir.Param{{Type: "ptr"}}}
	e.funcSigs["wolf_db_last_insert_id"] = &ir.Function{Name: "wolf_db_last_insert_id", ReturnTypes: []string{"i64"}, Params: []*ir.Param{{Type: "ptr"}}}
	e.funcSigs["wolf_db_close"] = &ir.Function{Name: "wolf_db_close", ReturnTypes: []string{"void"}, Params: []*ir.Param{{Type: "ptr"}}}
	e.funcSigs["wolf_db_begin_transaction"] = &ir.Function{Name: "wolf_db_begin_transaction", ReturnTypes: []string{"void"}, Params: []*ir.Param{{Type: "ptr"}}}
	e.funcSigs["wolf_db_commit"] = &ir.Function{Name: "wolf_db_commit", ReturnTypes: []string{"void"}, Params: []*ir.Param{{Type: "ptr"}}}
	e.funcSigs["wolf_db_rollback"] = &ir.Function{Name: "wolf_db_rollback", ReturnTypes: []string{"void"}, Params: []*ir.Param{{Type: "ptr"}}}

	// Query Builder (DB-01)
	e.funcSigs["wolf_qb_create"] = &ir.Function{Name: "wolf_qb_create", ReturnTypes: []string{"ptr"}, Params: []*ir.Param{{Type: "ptr"}, {Type: "ptr"}}}
	e.funcSigs["wolf_qb_with"] = &ir.Function{Name: "wolf_qb_with", ReturnTypes: []string{"ptr"}, Params: []*ir.Param{{Type: "ptr"}, {Type: "ptr"}, {Type: "ptr"}, {Type: "ptr"}, {Type: "ptr"}}}
	e.funcSigs["wolf_qb_where"] = &ir.Function{Name: "wolf_qb_where", ReturnTypes: []string{"ptr"}, Params: []*ir.Param{{Type: "ptr"}, {Type: "ptr"}, {Type: "ptr"}, {Type: "ptr"}}}
	e.funcSigs["wolf_qb_order_by"] = &ir.Function{Name: "wolf_qb_order_by", ReturnTypes: []string{"ptr"}, Params: []*ir.Param{{Type: "ptr"}, {Type: "ptr"}, {Type: "ptr"}}}
	e.funcSigs["wolf_qb_limit"] = &ir.Function{Name: "wolf_qb_limit", ReturnTypes: []string{"ptr"}, Params: []*ir.Param{{Type: "ptr"}, {Type: "i64"}}}
	e.funcSigs["wolf_qb_offset"] = &ir.Function{Name: "wolf_qb_offset", ReturnTypes: []string{"ptr"}, Params: []*ir.Param{{Type: "ptr"}, {Type: "i64"}}}
	e.funcSigs["wolf_qb_get"] = &ir.Function{Name: "wolf_qb_get", ReturnTypes: []string{"ptr"}, Params: []*ir.Param{{Type: "ptr"}}}
	e.funcSigs["wolf_qb_first"] = &ir.Function{Name: "wolf_qb_first", ReturnTypes: []string{"ptr"}, Params: []*ir.Param{{Type: "ptr"}}}
	e.funcSigs["wolf_qb_insert"] = &ir.Function{Name: "wolf_qb_insert", ReturnTypes: []string{"i64"}, Params: []*ir.Param{{Type: "ptr"}, {Type: "ptr"}}}
	e.funcSigs["wolf_qb_update"] = &ir.Function{Name: "wolf_qb_update", ReturnTypes: []string{"i64"}, Params: []*ir.Param{{Type: "ptr"}, {Type: "ptr"}}}
	e.funcSigs["wolf_qb_delete"] = &ir.Function{Name: "wolf_qb_delete", ReturnTypes: []string{"i64"}, Params: []*ir.Param{{Type: "ptr"}}}
	e.funcSigs["wolf_qb_paginate"] = &ir.Function{Name: "wolf_qb_paginate", ReturnTypes: []string{"ptr"}, Params: []*ir.Param{{Type: "ptr"}, {Type: "i64"}, {Type: "i64"}}}

	// Validation Rules Engine (STDLIB-08)
	e.funcSigs["wolf_validate"] = &ir.Function{Name: "wolf_validate", ReturnTypes: []string{"ptr"}, Params: []*ir.Param{{Type: "ptr"}, {Type: "ptr"}}}
	e.funcSigs["wolf_validator_passes"] = &ir.Function{Name: "wolf_validator_passes", ReturnTypes: []string{"i1"}, Params: []*ir.Param{{Type: "ptr"}}}
	e.funcSigs["wolf_validator_errors"] = &ir.Function{Name: "wolf_validator_errors", ReturnTypes: []string{"ptr"}, Params: []*ir.Param{{Type: "ptr"}}}
	e.funcSigs["wolf_validator_validated"] = &ir.Function{Name: "wolf_validator_validated", ReturnTypes: []string{"ptr"}, Params: []*ir.Param{{Type: "ptr"}}}

	// Error Handling (Phase 4)
	e.funcSigs["wolf_throw"] = &ir.Function{Name: "wolf_throw", ReturnTypes: []string{"void"}, Params: []*ir.Param{{Type: "ptr"}}}
	e.funcSigs["wolf_has_error"] = &ir.Function{Name: "wolf_has_error", ReturnTypes: []string{"i1"}}
	e.funcSigs["wolf_get_error"] = &ir.Function{Name: "wolf_get_error", ReturnTypes: []string{"ptr"}}
	e.funcSigs["wolf_clear_error"] = &ir.Function{Name: "wolf_clear_error", ReturnTypes: []string{"void"}}
}

// nextLocal returns a fresh LLVM local register name.
func (e *LLVMEmitter) nextLocal() string {
	e.localCounter++
	return fmt.Sprintf("%%t%d", e.localCounter)
}

// nextLabel returns a fresh LLVM label name.
func (e *LLVMEmitter) nextLabel(prefix string) string {
	e.labelCounter++
	return fmt.Sprintf("%s.%d", prefix, e.labelCounter)
}

// addStringConst registers a string constant and returns its global label.
func (e *LLVMEmitter) addStringConst(value string) string {
	if label, ok := e.stringConsts[value]; ok {
		return label
	}
	e.strCounter++
	label := fmt.Sprintf("@.str.%d", e.strCounter)
	e.stringConsts[value] = label
	return label
}

// llvmEscapeString escapes a string for LLVM IR string constants.
func llvmEscapeString(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch ch {
		case '\\':
			b.WriteString("\\5C")
		case '"':
			b.WriteString("\\22")
		case '\n':
			b.WriteString("\\0A")
		case '\r':
			b.WriteString("\\0D")
		case '\t':
			b.WriteString("\\09")
		case '\x00':
			b.WriteString("\\00")
		default:
			if ch < 32 || ch > 126 {
				b.WriteString(fmt.Sprintf("\\%02X", ch))
			} else {
				b.WriteByte(ch)
			}
		}
	}
	return b.String()
}

// Emit generates LLVM IR text from a WIR program.
func (e *LLVMEmitter) Emit(program *ir.Program) string {
	e.buf.Reset()
	e.localCounter = 0
	e.labelCounter = 0

	// We'll collect all string constants during emission,
	// then prepend them at the top.
	var bodyBuf strings.Builder

	// Swap buffers: emit body first to collect string constants
	mainBuf := &e.buf
	e.buf = bodyBuf

	e.cgoFuncsMap = make(map[string]bool)
	for _, f := range e.CgoFuncs {
		e.cgoFuncsMap[f.Name] = true

		// Populate funcSigs so body emission knows the correct types
		retType := "ptr"
		if strings.Contains(strings.ToLower(f.ReturnType), "int") {
			retType = "i64"
		} else if f.ReturnType == "void" {
			retType = "void"
		}

		var irParams []*ir.Param
		for _, p := range f.Params {
			pType := "ptr"
			if strings.Contains(strings.ToLower(p), "int") {
				pType = "i64"
			}
			irParams = append(irParams, &ir.Param{Type: pType})
		}
		e.funcSigs[f.Name] = &ir.Function{
			Name:        f.Name,
			ReturnTypes: []string{retType},
			Params:      irParams,
		}
	}

	// Pre-populate all signatures so forward references work
	for _, fn := range program.Functions {
		e.funcSigs[fn.Name] = fn
	}
	for _, cls := range program.Classes {
		e.classExtends[cls.Name] = cls.Extends
		if cls.Constructor != nil {
			cls.Constructor.Name = "New" + cls.Name
			cls.Constructor.ReturnTypes = []string{"ptr"}
			e.funcSigs[cls.Constructor.Name] = cls.Constructor
		}
		for _, method := range cls.Methods {
			method.Params = append([]*ir.Param{{Name: "this", Type: "ptr"}}, method.Params...)
			method.Name = fmt.Sprintf("%s_%s", cls.Name, method.Name)
			e.funcSigs[method.Name] = method
		}
	}

	// Inherit constructors for classes that don't have one
	for _, cls := range program.Classes {
		if cls.Constructor == nil && cls.Extends != "" {
			curr := cls.Extends
			var parentCtor *ir.Function
			for curr != "" {
				if sig, ok := e.funcSigs["New"+curr]; ok {
					parentCtor = sig
					break
				}
				curr = e.classExtends[curr]
			}
			if parentCtor != nil {
				copiedCtor := *parentCtor
				copiedCtor.Name = "New" + cls.Name
				cls.Constructor = &copiedCtor
				e.funcSigs[copiedCtor.Name] = cls.Constructor
			}
		}
	}

	// ── Integer Unboxing Pre-pass ──────────────────────────────────────────────
	// Analyse every function and mark those that are integer-pure.
	// A function is integer-pure when:
	//   • All parameters have no explicit type annotation (Wolf default) AND
	//     every use inside the body is an integer arithmetic/comparison context.
	//   • Every return statement returns an integer-typed expression.
	// We use a fixed-point iteration: assume all functions with no explicit
	// non-int params might be pure, then iteratively remove those that fail.

	// Step 1: Optimistic assumption (everyone might be pure)
	for _, fn := range program.Functions {
		e.intUnboxFuncs[fn.Name] = true
	}

	// Step 2: Fixed-point elimination
	changed := true
	for changed {
		changed = false
		for _, fn := range program.Functions {
			if !e.intUnboxFuncs[fn.Name] {
				continue
			}
			if !isFuncIntegerPure(fn, e.intUnboxFuncs) {
				e.intUnboxFuncs[fn.Name] = false
				changed = true
			}
		}
	}

	// Emit functions
	for _, fn := range program.Functions {
		e.emitFunction(fn)
		e.writeln("")
	}

	// Emit classes
	for _, cls := range program.Classes {
		if cls.Constructor != nil {
			e.emitConstructor(cls.Constructor, cls.Name)
			e.writeln("")
		} else {
			// Auto-generate a trivial default constructor so `new ClassName()`
			// always resolves to a defined LLVM function, even when no explicit
			// constructor body was written (e.g. classes that only implement interfaces).
			e.emitDefaultConstructor(cls.Name)
			e.writeln("")
		}
		for _, method := range cls.Methods {
			e.emitFunction(method)
			e.writeln("")
		}
	}

	// Emit the dynamic class registry if used
	if e.usedDynamicInst {
		e.emitDynamicRegistry(program)
		e.writeln("")
	}

	// Emit main function from InitStmts
	mainFuncName := "main"
	if e.Shared {
		mainFuncName = "wolf_app_main"
	}

	if len(program.InitStmts) > 0 {
		e.currentRetType = "i32"
		e.writeln(fmt.Sprintf("define i32 @%s(i32 %%argc, ptr %%argv) {", mainFuncName))
		e.writeln("entry:")
		e.indent++
		e.writelnIndent("call void @wolf_init_args(i32 %argc, ptr %argv)")

		// Reset local var types for main
		oldVarTypes := e.varTypes
		e.varTypes = make(map[string]string)

		e.collectLocalVars(program.InitStmts)

		// Emit allocas in entry block
		for name, llType := range e.varTypes {
			e.writelnIndent(fmt.Sprintf("%%%s = alloca %s", name, llType))
		}

		for _, stmt := range program.InitStmts {
			e.emitStmt(stmt)
		}
		// NOTE: Do NOT emit an explicit call @wolf_main() here.
		// If the Wolf source called main() explicitly at the top level, that call
		// is already inside InitStmts (emitted above). Adding another call would
		// double-execute it. The else-branch below handles the case where func main()
		// exists but was never called explicitly (no InitStmts).

		e.varTypes = oldVarTypes
		// A terminal top-level return already emitted the process result. Adding
		// the default return after it would leave a second LLVM terminator in the
		// same block.
		if !initStatementsEndWithReturn(program.InitStmts) {
			e.writelnIndent("ret i32 0")
		}
		e.indent--
		e.writeln("}")
	} else if fn, hasFuncMain := e.funcSigs["main"]; hasFuncMain {
		// Wolf file declares `func main() { ... }` — emit a C entry stub
		// that calls @wolf_main() so the linker finds 'main' (or wolf_app_main).
		e.writeln(fmt.Sprintf("define i32 @%s(i32 %%argc, ptr %%argv) {", mainFuncName))
		e.writeln("entry:")
		e.indent++
		e.writelnIndent("call void @wolf_init_args(i32 %argc, ptr %argv)")
		e.writelnIndent("call void @wolf_req_arena_init()")

		retType := "void"
		if len(fn.ReturnTypes) > 0 {
			retType = e.wolfTypeToLLVM(fn.ReturnTypes[0])
		} else if functionHasReturnValue(fn.Body) {
			retType = "ptr"
			if e.intUnboxFuncs["main"] {
				retType = "i64"
			}
		}
		if retType == "void" {
			e.writelnIndent("call void @wolf_main()")
		} else {
			e.writelnIndent(fmt.Sprintf("%%main.ret = call %s @wolf_main()", retType))
		}

		e.writelnIndent("ret i32 0")
		e.indent--
		e.writeln("}")
	}

	// Now assemble: header + string constants + body
	bodyStr := e.buf.String()
	e.buf = *mainBuf
	e.buf.Reset()

	// Module header
	e.writeln("; Wolf Language — LLVM IR Output")
	e.writeln("; Generated by wolf compiler")
	e.writeln("")
	triple := e.TargetTriple
	if triple == "" {
		triple = "x86_64-pc-linux-gnu" // fallback
	}
	e.writeln(fmt.Sprintf("target triple = \"%s\"", triple))
	e.writeln("")

	// String constants
	if len(e.stringConsts) > 0 {
		e.writeln("; --- String Constants ---")
		for value, label := range e.stringConsts {
			escaped := llvmEscapeString(value)
			byteLen := len(value) + 1 // +1 for null terminator
			e.writeln(fmt.Sprintf("%s = private unnamed_addr constant [%d x i8] c\"%s\\00\"", label, byteLen, escaped))
		}
		e.writeln("")
	}

	// External function declarations
	e.writeln("; --- External Runtime Functions ---")
	e.writeln("declare void @wolf_print_str(ptr)")
	e.writeln("declare void @wolf_throw(ptr)")
	e.writeln("declare i1 @wolf_has_error()")
	e.writeln("declare ptr @wolf_get_error()")
	e.writeln("declare void @wolf_clear_error()")
	e.writeln("declare void @wolf_print_int(i64)")
	e.writeln("declare void @wolf_print_float(double)")
	e.writeln("declare void @wolf_print_bool(i1)")
	e.writeln("declare void @wolf_print_nil()")
	e.writeln("declare void @wolf_println()")
	e.writeln("declare ptr @wolf_string_concat(ptr, ptr)")
	e.writeln("declare i64 @wolf_string_length(ptr)")
	e.writeln("declare ptr @wolf_string_upper(ptr)")
	e.writeln("declare ptr @wolf_string_lower(ptr)")
	e.writeln("declare ptr @wolf_string_trim(ptr)")
	e.writeln("declare ptr @wolf_int_to_string(i64)")
	e.writeln("declare ptr @wolf_float_to_string(double)")
	e.writeln("declare ptr @wolf_bool_to_string(i1)")

	// CGO Plugins
	if len(e.CgoFuncs) > 0 {
		e.writeln("; --- Go Plugin Exports ---")
		for _, f := range e.CgoFuncs {
			// Convert C types to LLVM types
			// For simplicity: char* -> ptr, void -> void, int/GoInt -> i64, etc.
			retType := "ptr"
			if strings.Contains(strings.ToLower(f.ReturnType), "int") {
				retType = "i64"
			} else if f.ReturnType == "void" {
				retType = "void"
			}

			var llvmParams []string
			for _, p := range f.Params {
				pType := "ptr"
				if strings.Contains(strings.ToLower(p), "int") {
					pType = "i64"
				}
				llvmParams = append(llvmParams, pType)
			}

			e.writeln(fmt.Sprintf("declare %s @%s(%s)", retType, f.Name, strings.Join(llvmParams, ", ")))
		}
	}
	e.writeln("")

	e.writeln("; --- Math ---")
	e.writeln("declare double @wolf_math_abs(double)")
	e.writeln("declare double @wolf_math_ceil(double)")
	e.writeln("declare double @wolf_math_floor(double)")
	e.writeln("declare double @wolf_math_max(double, double)")
	e.writeln("declare double @wolf_math_min(double, double)")
	e.writeln("declare i64 @wolf_math_random(i64, i64)")
	e.writeln("declare double @wolf_math_sin(double)")
	e.writeln("declare double @wolf_math_cos(double)")
	e.writeln("declare double @wolf_math_tan(double)")
	e.writeln("declare double @wolf_math_asin(double)")
	e.writeln("declare double @wolf_math_acos(double)")
	e.writeln("declare double @wolf_math_atan(double)")
	e.writeln("declare double @wolf_math_atan2(double, double)")
	e.writeln("declare double @wolf_math_sqrt(double)")
	e.writeln("declare double @wolf_math_pow(double, double)")
	e.writeln("declare double @wolf_math_log(double)")
	e.writeln("declare double @wolf_math_log10(double)")
	e.writeln("declare double @wolf_math_exp(double)")
	e.writeln("declare double @wolf_math_round(double, i64)")
	e.writeln("declare double @wolf_math_fmod(double, double)")
	e.writeln("declare double @wolf_math_pi()")
	e.writeln("declare ptr @wolf_str_split(ptr, ptr)")
	e.writeln("declare ptr @wolf_number_format(double, i64, ptr, ptr)")
	e.writeln("declare i64 @wolf_strings_length(ptr)")
	e.writeln("declare i64 @wolf_strings_charcode_at(ptr, i64)")
	e.writeln("")

	e.writeln("; --- Database (Mock) ---")
	e.writeln("declare ptr @wolf_db_connect(ptr, ptr, ptr, ptr)")
	e.writeln("declare ptr @wolf_db_prepare(ptr, ptr)")
	e.writeln("declare void @wolf_db_bind(ptr, ptr, ptr)")
	e.writeln("declare i64 @wolf_db_execute(ptr)")
	e.writeln("declare ptr @wolf_db_fetch_all(ptr)")
	e.writeln("declare ptr @wolf_db_fetch_one(ptr)")
	e.writeln("declare i64 @wolf_db_row_count(ptr)")
	e.writeln("declare i64 @wolf_db_last_insert_id(ptr)")
	e.writeln("declare void @wolf_db_close(ptr)")
	e.writeln("declare void @wolf_db_begin_transaction(ptr)")
	e.writeln("declare void @wolf_db_commit(ptr)")
	e.writeln("declare void @wolf_db_rollback(ptr)")
	e.writeln("")

	e.writeln("; --- Stdlib Strings & JSON ---")
	e.writeln("declare i1 @wolf_strings_contains(ptr, ptr)")
	e.writeln("declare ptr @wolf_strings_upper(ptr)")
	e.writeln("declare ptr @wolf_strings_title(ptr)")
	e.writeln("declare ptr @wolf_strings_split(ptr, ptr)")
	e.writeln("declare ptr @wolf_strings_trimleft(ptr, ptr)")
	e.writeln("declare ptr @wolf_strings_trimright(ptr, ptr)")
	e.writeln("declare ptr @wolf_strings_trim(ptr)")
	e.writeln("declare ptr @wolf_strings_slug(ptr)")
	e.writeln("declare ptr @wolf_strings_truncate(ptr, i64, ptr)")
	e.writeln("declare ptr @wolf_strings_join(ptr, ptr)")
	e.writeln("declare ptr @wolf_json_encode(ptr)")
	e.writeln("")

	e.writeln("; --- Output & Display ---")
	e.writeln("declare void @wolf_say(ptr)")
	e.writeln("declare void @wolf_show(ptr)")
	e.writeln("declare void @wolf_inspect(ptr)")
	e.writeln("")

	e.writeln("; --- Closures ---")
	e.writeln("declare ptr @wolf_closure_create(ptr, i64)")
	e.writeln("declare void @wolf_closure_set_env(ptr, i64, ptr)")
	e.writeln("declare ptr @wolf_closure_get_env(ptr, i64)")
	e.writeln("declare ptr @wolf_closure_get_fn(ptr)")
	e.writeln("")

	e.writeln("; --- Pub/Sub & Cron Scheduler ---")
	e.writeln("declare void @wolf_publish(ptr, ptr)")
	e.writeln("declare void @wolf_subscribe(ptr, ptr)")
	e.writeln("declare void @wolf_cron_schedule(ptr, ptr)")
	e.writeln("")

	e.writeln("; --- Phase 1 Stdlib: Strings ---")
	e.writeln("declare ptr @wolf_strtoupper(ptr)")
	e.writeln("declare ptr @wolf_strtolower(ptr)")
	e.writeln("declare ptr @wolf_ucfirst(ptr)")
	e.writeln("declare ptr @wolf_ucwords(ptr)")
	e.writeln("declare ptr @wolf_lcfirst(ptr)")
	e.writeln("declare ptr @wolf_trim(ptr)")
	e.writeln("declare ptr @wolf_ltrim(ptr)")
	e.writeln("declare ptr @wolf_rtrim(ptr)")
	e.writeln("declare i1 @wolf_str_contains(ptr, ptr)")
	e.writeln("declare i1 @wolf_str_starts_with(ptr, ptr)")
	e.writeln("declare i1 @wolf_str_ends_with(ptr, ptr)")
	e.writeln("declare ptr @wolf_str_replace(ptr, ptr, ptr)")
	e.writeln("declare ptr @wolf_str_repeat(ptr, i64)")
	e.writeln("declare ptr @wolf_str_pad(ptr, i64, ptr)")
	e.writeln("declare ptr @wolf_explode(ptr, ptr)")
	e.writeln("declare ptr @wolf_implode(ptr, ptr)")
	e.writeln("declare ptr @wolf_substr(ptr, i64, i64)")
	e.writeln("declare i64 @wolf_strpos(ptr, ptr)")
	e.writeln("declare i64 @wolf_strrpos(ptr, ptr)")
	e.writeln("declare i64 @wolf_str_word_count(ptr)")
	e.writeln("declare i64 @wolf_strcmp(ptr, ptr)")
	e.writeln("declare i32 @strcmp(ptr, ptr)") // BUG-073: ADR-020 class dispatch uses raw libc strcmp
	e.writeln("declare ptr @wolf_nl2br(ptr)")
	e.writeln("declare ptr @wolf_strip_tags(ptr)")
	e.writeln("declare ptr @wolf_htmlspecialchars(ptr)")
	e.writeln("declare ptr @wolf_addslashes(ptr)")
	e.writeln("declare ptr @wolf_stripslashes(ptr)")
	e.writeln("declare ptr @wolf_sprintf(ptr, ...)")
	e.writeln("declare ptr @wolf_http_req_file(i64, ptr)")
	e.writeln("declare i64 @wolf_http_req_file_count(i64)")
	e.writeln("declare void @wolf_http_header(ptr, ptr)")
	e.writeln("declare void @wolf_http_status(i64)")
	e.writeln("declare ptr @wolf_http_query(ptr)")
	e.writeln("declare i1 @wolf_strings_isempty(ptr)")
	e.writeln("declare ptr @wolf_strings_substring(ptr, i64, i64)")
	e.writeln("declare i64 @wolf_math_randomint(i64)")
	e.writeln("declare ptr @wolf_str_ireplace(ptr, ptr, ptr)")
	e.writeln("declare ptr @wolf_htmlspecialchars_decode(ptr)")
	e.writeln("declare double @wolf_similar_text(ptr, ptr)")
	e.writeln("declare ptr @wolf_wordwrap(ptr, i64, ptr, i1)")
	e.writeln("declare ptr @wolf_quoted_printable_encode(ptr)")
	e.writeln("declare ptr @wolf_ws_on_message(ptr)")
	e.writeln("declare ptr @wolf_ws_on_close(ptr)")
	e.writeln("declare ptr @wolf_ws_send(i64, ptr)")
	e.writeln("declare void @wolf_ws_broadcast(ptr)")
	e.writeln("declare void @wolf_ws_join(i64, ptr)")
	e.writeln("declare void @wolf_ws_broadcast_to(ptr, ptr)")
	e.writeln("declare void @wolf_presence_track(i64, ptr)")
	e.writeln("declare ptr @wolf_presence_list(ptr)")
	e.writeln("declare void @wolf_ws_close(i64)")
	e.writeln("")
	e.writeln("; --- Phase 1 Stdlib: Regex ---")
	e.writeln("declare i1 @wolf_preg_match(ptr, ptr)")
	e.writeln("declare ptr @wolf_preg_match_captures(ptr, ptr)")
	e.writeln("declare i64 @wolf_preg_match_all(ptr, ptr)")
	e.writeln("declare ptr @wolf_preg_replace(ptr, ptr, ptr)")
	e.writeln("declare ptr @wolf_preg_split(ptr, ptr)")
	e.writeln("")

	e.writeln("; --- Math Extras ---")
	e.writeln("declare double @wolf_deg2rad(double)")
	e.writeln("declare double @wolf_rad2deg(double)")
	e.writeln("declare double @wolf_clamp(double, double, double)")
	e.writeln("")

	e.writeln("; --- Type Casting ---")
	e.writeln("declare i64 @wolf_intval(ptr)")
	e.writeln("declare ptr @wolf_int_gte(ptr, ptr)")
	e.writeln("declare ptr @wolf_is_ascii_digit(ptr)")
	e.writeln("declare ptr @wolf_is_ascii_alpha(ptr)")
	e.writeln("declare ptr @wolf_token_type_eq(ptr, ptr)")
	e.writeln("declare double @wolf_floatval(ptr)")
	e.writeln("declare ptr @wolf_strval(i64)")
	e.writeln("declare i1 @wolf_boolval(ptr)")
	e.writeln("declare i64 @wolf_intdiv(i64, i64)")
	e.writeln("declare ptr @wolf_gettype(ptr)")
	e.writeln("declare i1 @wolf_is_numeric(ptr)")
	// STDLIB-09: Type Inspection
	e.writeln("declare ptr @wolf_typeof(ptr)")
	e.writeln("declare i1 @wolf_is_string(ptr)")
	e.writeln("declare i1 @wolf_is_int(ptr)")
	e.writeln("declare i1 @wolf_is_float(ptr)")
	e.writeln("declare i1 @wolf_is_bool(ptr)")
	e.writeln("declare i1 @wolf_is_null(ptr)")
	e.writeln("declare i1 @wolf_is_array(ptr)")
	e.writeln("declare ptr @wolf_settype(ptr, ptr)")
	// STDLIB-10: Wolf-Specific Utilities
	e.writeln("declare ptr @wolf_money_format(i64, ptr)")
	e.writeln("declare i64 @wolf_money_add(i64, i64)")
	e.writeln("declare i64 @wolf_money_subtract(i64, i64)")
	e.writeln("declare i64 @wolf_money_multiply(i64, double)")
	e.writeln("declare i64 @wolf_money_divide(i64, double)")
	e.writeln("declare i64 @wolf_money_percentage(i64, double)")
	e.writeln("declare ptr @wolf_pluralise(ptr, i64)")
	e.writeln("declare ptr @wolf_phone_format(ptr, ptr)")
	e.writeln("declare void @wolf_log_debug(ptr)")
	e.writeln("declare void @wolf_retry_sleep(i64, i64)")
	e.writeln("")

	e.writeln("; --- Encoding ---")
	e.writeln("declare ptr @wolf_base64_encode(ptr)")
	e.writeln("declare ptr @wolf_base64_decode(ptr)")
	e.writeln("declare ptr @wolf_json_pretty(ptr)")
	e.writeln("declare ptr @wolf_json_decode(ptr)")
	e.writeln("")

	e.writeln("; --- Security & Crypto ---")
	e.writeln("declare ptr @wolf_md5(ptr)")
	e.writeln("declare ptr @wolf_sha256(ptr)")
	e.writeln("declare ptr @wolf_file_sha256(ptr)")
	e.writeln("declare ptr @wolf_sha512(ptr)")
	e.writeln("declare ptr @wolf_hash(ptr, ptr)")
	e.writeln("declare ptr @wolf_hash_hmac(ptr, ptr, ptr)")
	e.writeln("declare i1 @wolf_hash_equals(ptr, ptr)")
	e.writeln("declare ptr @wolf_password_hash(ptr)")
	e.writeln("declare i1 @wolf_password_verify(ptr, ptr)")
	e.writeln("declare i1 @wolf_password_needs_rehash(ptr)")
	e.writeln("declare ptr @wolf_encrypt(ptr, ptr)")
	e.writeln("declare ptr @wolf_decrypt(ptr, ptr)")
	e.writeln("declare ptr @wolf_rand_bytes(i64)")
	e.writeln("declare ptr @wolf_rand_hex(i64)")
	e.writeln("declare ptr @wolf_rand_token()")
	e.writeln("declare ptr @wolf_uuid_v4()")
	e.writeln("declare ptr @wolf_uuid_v7()")
	e.writeln("declare ptr @wolf_nanoid(i64)")
	e.writeln("declare ptr @wolf_custom_id(ptr, i64)")
	e.writeln("declare ptr @wolf_base64_url_encode(ptr)")
	e.writeln("declare ptr @wolf_base64_url_decode(ptr)")
	e.writeln("declare ptr @wolf_hex_encode(ptr)")
	e.writeln("declare ptr @wolf_hex_decode(ptr)")
	e.writeln("declare ptr @wolf_jwt_encode(ptr, ptr)")
	e.writeln("declare ptr @wolf_jwt_decode(ptr, ptr)")
	e.writeln("declare ptr @wolf_jwt_decode_unverified(ptr)")
	e.writeln("declare i1 @wolf_jwt_expired(ptr)")
	e.writeln("declare ptr @wolf_curve25519_keypair()")
	e.writeln("declare ptr @wolf_curve25519_shared(ptr, ptr)")
	e.writeln("declare ptr @wolf_sign(ptr, ptr)")
	e.writeln("declare i1 @wolf_verify(ptr, ptr, ptr)")
	e.writeln("")

	e.writeln("; --- Debugging ---")
	e.writeln("declare void @wolf_dump(ptr)")
	e.writeln("declare void @wolf_dd(ptr)")
	e.writeln("declare void @wolf_log_info(ptr)")
	e.writeln("declare void @wolf_log_warning(ptr)")
	e.writeln("declare void @wolf_log_error(ptr)")
	e.writeln("")

	e.writeln("; --- Time & System ---")
	e.writeln("declare i64 @wolf_time_now()")
	e.writeln("declare ptr @wolf_time_date(ptr, i64)")
	e.writeln("declare i64 @wolf_time_strtotime(ptr)")
	e.writeln("declare ptr @wolf_req_alloc(i64)")
	e.writeln("declare void @wolf_system_sleep(i64)")
	e.writeln("declare void @wolf_system_exit(i64)")
	e.writeln("declare void @wolf_system_die(ptr)")
	e.writeln("declare void @wolf_thread_yield()")
	e.writeln("declare ptr @wolf_env_get(ptr, ptr)")
	e.writeln("")

	e.writeln("; --- Phase 2: Arrays ---")
	e.writeln("declare i64 @wolf_count(ptr)")
	e.writeln("declare i1 @wolf_in_array(ptr, ptr)")
	e.writeln("declare i64 @wolf_array_search(ptr, ptr)")
	e.writeln("declare ptr @wolf_array_pop(ptr)")
	e.writeln("declare ptr @wolf_array_shift(ptr)")
	e.writeln("declare void @wolf_array_unshift(ptr, ptr)")
	e.writeln("declare ptr @wolf_array_reverse(ptr)")
	e.writeln("declare ptr @wolf_array_unique(ptr)")
	e.writeln("declare ptr @wolf_array_merge(ptr, ptr)")
	e.writeln("declare ptr @wolf_array_slice(ptr, i64, i64)")
	e.writeln("declare void @wolf_sort(ptr)")
	e.writeln("declare void @wolf_rsort(ptr)")
	e.writeln("declare double @wolf_array_sum(ptr)")
	e.writeln("declare ptr @wolf_array_keys(ptr)")
	e.writeln("declare ptr @wolf_array_values(ptr)")
	e.writeln("declare ptr @wolf_array_diff(ptr, ptr)")
	e.writeln("declare ptr @wolf_array_intersect(ptr, ptr)")
	e.writeln("declare ptr @wolf_array_flip(ptr)")
	e.writeln("declare ptr @wolf_range(i64, i64)")
	e.writeln("")

	e.writeln("; --- Phase 2 Stdlib: Additional Array Functions ---")
	e.writeln("declare ptr @wolf_array_fill(i64, i64, ptr)")
	e.writeln("declare ptr @wolf_array_combine(ptr, ptr)")
	e.writeln("declare ptr @wolf_array_chunk(ptr, i64)")
	e.writeln("declare ptr @wolf_array_column(ptr, ptr)")
	e.writeln("declare double @wolf_array_product(ptr)")
	e.writeln("declare ptr @wolf_array_diff_key(ptr, ptr)")
	e.writeln("declare ptr @wolf_array_splice(ptr, i64, i64)")
	e.writeln("declare ptr @wolf_array_pad(ptr, i64, ptr)")
	e.writeln("declare ptr @wolf_array_count_values(ptr)")
	e.writeln("declare i64 @wolf_array_rand_one(ptr)")
	e.writeln("declare double @wolf_array_mean(ptr)")
	e.writeln("declare double @wolf_array_median(ptr)")
	e.writeln("declare ptr @wolf_array_mode(ptr)")
	e.writeln("declare double @wolf_array_variance(ptr)")
	e.writeln("declare double @wolf_array_std_dev(ptr)")
	e.writeln("declare double @wolf_array_percentile(ptr, double)")
	e.writeln("")

	e.writeln("; --- Phase 3: Date/Time ---")
	e.writeln("declare i64 @wolf_time_ms()")
	e.writeln("declare i64 @wolf_time_ns()")
	e.writeln("declare i64 @wolf_mktime(i64, i64, i64, i64, i64, i64)")
	e.writeln("declare i64 @wolf_date_diff(i64, i64)")
	e.writeln("declare ptr @wolf_date_format(i64, ptr)")
	e.writeln("declare i64 @wolf_day_of_week(i64)")
	e.writeln("declare i64 @wolf_days_in_month(i64, i64)")
	e.writeln("declare i1 @wolf_is_leap_year(i64)")
	e.writeln("declare i64 @wolf_strtotime(ptr)")
	e.writeln("declare i64 @wolf_date_create(ptr)")
	e.writeln("declare i64 @wolf_date_add_days(i64, i64)")
	e.writeln("declare i64 @wolf_date_add_months(i64, i64)")
	e.writeln("declare i64 @wolf_date_diff_days(i64, i64)")
	e.writeln("declare i1 @wolf_date_is_past(i64)")
	e.writeln("declare i1 @wolf_date_is_future(i64)")
	e.writeln("declare ptr @wolf_date_to_iso(i64)")
	e.writeln("")

	e.writeln("; --- Phase 3: Validation ---")
	e.writeln("declare i1 @wolf_is_email(ptr)")
	e.writeln("declare i1 @wolf_is_url(ptr)")
	e.writeln("declare i1 @wolf_is_phone(ptr)")
	e.writeln("declare i1 @wolf_is_uuid(ptr)")
	e.writeln("declare i1 @wolf_is_json(ptr)")
	e.writeln("declare i1 @wolf_is_ip(ptr)")
	e.writeln("declare i1 @wolf_is_alpha(ptr)")
	e.writeln("declare i1 @wolf_is_alpha_num(ptr)")
	e.writeln("")

	e.writeln("; --- Phase 3: File System ---")
	e.writeln("declare i1 @wolf_file_exists(ptr)")
	e.writeln("declare ptr @wolf_file_read(ptr)")
	e.writeln("declare i1 @wolf_file_write(ptr, ptr)")
	e.writeln("declare ptr @wolf_file_write_hex(ptr, ptr)")
	e.writeln("declare i1 @wolf_file_append(ptr, ptr)")
	e.writeln("declare i1 @wolf_file_delete(ptr)")
	e.writeln("declare i64 @wolf_file_size(ptr)")
	e.writeln("declare ptr @wolf_file_extension(ptr)")
	e.writeln("declare ptr @wolf_file_basename(ptr)")
	e.writeln("declare ptr @wolf_file_dirname(ptr)")
	e.writeln("declare i1 @wolf_dir_exists(ptr)")
	// STDLIB-07: File System Extensions
	e.writeln("declare i32 @wolf_file_copy(ptr, ptr)")
	e.writeln("declare i1 @wolf_file_move(ptr, ptr)")
	e.writeln("declare i32 @wolf_dir_create(ptr)")
	e.writeln("declare i32 @wolf_path_is_absolute(ptr)")
	e.writeln("declare ptr @wolf_path_canonicalize(ptr)")
	e.writeln("declare ptr @wolf_host_target()")
	e.writeln("declare ptr @wolf_path_join(ptr, ptr)")
	e.writeln("declare ptr @wolf_path_dir(ptr)")
	e.writeln("declare ptr @wolf_scan_dir(ptr)")
	e.writeln("declare ptr @wolf_file_list_dir(ptr)")
	e.writeln("declare ptr @wolf_sys_getenv(ptr)")
	e.writeln("declare ptr @wolf_os_exec(ptr)")
	e.writeln("declare i64 @wolf_system_exec(ptr)")
	e.writeln("declare ptr @wolf_process_run(ptr, ptr)")
	e.writeln("declare ptr @wolf_file_replace(ptr, ptr)")
	e.writeln("declare ptr @wolf_dir_remove_empty(ptr)")
	e.writeln("declare ptr @wolf_build_temp_dir(ptr)")
	e.writeln("")

	e.writeln("; --- Phase 3: Utilities ---")
	e.writeln("declare ptr @wolf_slug(ptr)")
	e.writeln("declare ptr @wolf_truncate(ptr, i64, ptr)")
	e.writeln("")

	e.writeln("; --- STDLIB-08: Validation Rules Engine ---")
	e.writeln("declare ptr @wolf_validate(ptr, ptr)")
	e.writeln("declare i1 @wolf_validator_passes(ptr)")
	e.writeln("declare ptr @wolf_validator_errors(ptr)")
	e.writeln("declare ptr @wolf_validator_validated(ptr)")
	e.writeln("")

	e.writeln("; --- DB-01: Query Builder ---")
	e.writeln("declare ptr @wolf_qb_create(ptr, ptr)")
	e.writeln("declare ptr @wolf_qb_with(ptr, ptr, ptr, ptr, ptr)")
	e.writeln("declare ptr @wolf_qb_where(ptr, ptr, ptr, ptr)")
	e.writeln("declare ptr @wolf_qb_order_by(ptr, ptr, ptr)")
	e.writeln("declare ptr @wolf_qb_limit(ptr, i64)")
	e.writeln("declare ptr @wolf_qb_offset(ptr, i64)")
	e.writeln("declare ptr @wolf_qb_get(ptr)")
	e.writeln("declare ptr @wolf_qb_first(ptr)")
	e.writeln("declare i64 @wolf_qb_insert(ptr, ptr)")
	e.writeln("declare i64 @wolf_qb_update(ptr, ptr)")
	e.writeln("declare i64 @wolf_qb_delete(ptr)")
	e.writeln("declare ptr @wolf_qb_paginate(ptr, i64, i64)")
	e.writeln("")

	e.writeln("; --- Sessions ---")
	e.writeln("declare void @wolf_session_begin()")
	e.writeln("declare void @wolf_session_set(ptr, ptr)")
	e.writeln("declare ptr @wolf_session_get(ptr)")
	e.writeln("declare void @wolf_session_end()")
	e.writeln("")

	e.writeln("; --- Define System (PHP-style constants) ---")
	e.writeln("declare void @wolf_define(ptr, ptr)")
	e.writeln("declare i1 @wolf_defined(ptr)")
	e.writeln("declare ptr @wolf_define_get(ptr)")
	e.writeln("")

	e.writeln("; --- Redis ---")
	e.writeln("declare ptr @wolf_redis_connect(ptr, i64, ptr)")
	e.writeln("declare void @wolf_redis_set(ptr, ptr, i64)")
	e.writeln("declare ptr @wolf_redis_get(ptr)")
	e.writeln("declare i64 @wolf_redis_del(ptr)")
	e.writeln("declare i1 @wolf_redis_exists(ptr)")
	e.writeln("declare void @wolf_redis_hset(ptr, ptr, ptr)")
	e.writeln("declare ptr @wolf_redis_hget(ptr, ptr)")
	e.writeln("declare void @wolf_redis_close()")
	e.writeln("")

	e.writeln("; --- Data Structures ---")
	e.writeln("declare ptr @wolf_array_create()")
	e.writeln("declare void @wolf_array_push(ptr, ptr)")
	e.writeln("declare ptr @wolf_array_get(ptr, i64)")
	e.writeln("declare i64 @wolf_array_length(ptr)")
	e.writeln("declare ptr @wolf_map_create()")
	e.writeln("declare void @wolf_index_set(ptr, ptr, ptr)")
	e.writeln("declare void @wolf_map_set(ptr, ptr, ptr)")
	e.writeln("declare void @wolf_map_set_int(ptr, ptr, i64)")
	e.writeln("declare void @wolf_map_set_float(ptr, ptr, double)")
	e.writeln("declare void @wolf_map_set_bool(ptr, ptr, i1)")
	e.writeln("declare ptr @wolf_map_get(ptr, ptr)")
	e.writeln("declare ptr @wolf_class_create(ptr)")
	e.writeln("declare i1 @wolf_env_has(ptr)")
	e.writeln("declare ptr @wolf_val_int(i64)")
	e.writeln("declare ptr @wolf_val_float(double)")
	e.writeln("declare ptr @wolf_val_bool(i1)")
	e.writeln("declare ptr @wolf_val_array(ptr)")
	e.writeln("")

	e.writeln("; --- Thread-Local Request Context ---")
	e.writeln("declare void @wolf_set_current_context(ptr, ptr)")
	e.writeln("declare ptr @wolf_get_request_body()")
	e.writeln("declare ptr @wolf_get_request_header(ptr)")
	e.writeln("declare ptr @wolf_get_request_method()")
	e.writeln("declare ptr @wolf_get_request_path()")
	e.writeln("declare ptr @wolf_input(ptr)")
	e.writeln("declare void @wolf_http_response_code(i64)")
	e.writeln("declare void @wolf_http_write_response(ptr)")
	e.writeln("")

	e.writeln("; --- Phase 2: WolfScheduler ---")
	e.writeln("declare void @wolf_spawn_task(ptr)")
	e.writeln("declare void @wolf_task_wait_all()")
	e.writeln("")

	e.writeln("; --- Phase 1: Concurrency (Legacy) ---")
	e.writeln("declare void @wolf_supervise_begin(i64, i64)")
	e.writeln("declare void @wolf_supervise_end()")
	e.writeln("declare void @wolf_trace_start(ptr)")
	e.writeln("declare void @wolf_trace_end(ptr)")
	e.writeln("declare void @wolf_metrics_increment(ptr)")
	e.writeln("declare void @wolf_metrics_gauge(ptr, double)")
	e.writeln("declare void @wolf_metrics_histogram(ptr, double)")
	e.writeln("")
	e.writeln("; --- CLI Arguments ---")
	e.writeln("declare void @wolf_init_args(i32, ptr)")
	e.writeln("declare i64 @wolf_argc()")
	e.writeln("declare ptr @wolf_argv(i64)")
	e.writeln("declare void @wolf_req_arena_init()")
	e.writeln("")

	e.writeln("; --- Sanitization ---")
	e.writeln("declare ptr @wolf_sanitize_string(ptr)")
	e.writeln("declare ptr @wolf_sanitize_email(ptr)")
	e.writeln("declare ptr @wolf_sanitize_url(ptr)")
	e.writeln("declare ptr @wolf_sanitize_int(ptr)")
	e.writeln("declare ptr @wolf_sanitize_float(ptr)")
	e.writeln("")

	e.writeln("; --- HTTP Server (C FFI) ---")
	e.writeln("declare void @wolf_http_serve(i64, ptr)")
	e.writeln("declare void @wolf_cgi_serve(ptr)")
	e.writeln("declare ptr @wolf_http_req_method(i64)")
	e.writeln("declare ptr @wolf_http_req_path(i64)")
	e.writeln("declare ptr @wolf_http_req_query(i64, ptr)")
	e.writeln("declare ptr @wolf_http_req_header(i64, ptr)")
	e.writeln("declare ptr @wolf_http_req_body(i64)")
	e.writeln("declare void @wolf_http_res_header(i64, ptr, ptr)")
	e.writeln("declare void @wolf_http_res_status(i64, i64)")
	e.writeln("declare void @wolf_http_res_write(i64, ptr)")
	e.writeln("")
	e.writeln("; --- HTTP Client (libcurl) ---")
	e.writeln("declare ptr @wolf_http_request(ptr, ptr, ptr, ptr)")
	e.writeln("declare ptr @wolf_http_get(ptr, ptr)")
	e.writeln("declare ptr @wolf_http_post(ptr, ptr, ptr)")
	e.writeln("declare ptr @wolf_http_put(ptr, ptr, ptr)")
	e.writeln("declare ptr @wolf_http_delete(ptr, ptr)")
	e.writeln("declare ptr @wolf_http_patch(ptr, ptr, ptr)")
	e.writeln("declare ptr @wolf_http_set_header(ptr, ptr, ptr)")
	e.writeln("declare ptr @wolf_http_client_res_body(ptr)")
	e.writeln("declare ptr @wolf_http_client_res_json(ptr)")
	e.writeln("declare i64 @wolf_http_client_res_status(ptr)")
	e.writeln("declare i64 @wolf_http_client_res_ok(ptr)")
	e.writeln("declare i64 @wolf_http_client_res_failed(ptr)")
	e.writeln("declare ptr @wolf_http_client_res_header(ptr, ptr)")
	e.writeln("declare ptr @wolf_url_encode(ptr)")
	e.writeln("declare ptr @wolf_url_decode(ptr)")
	e.writeln("declare ptr @wolf_url_parse(ptr)")
	e.writeln("declare ptr @wolf_build_query(ptr)")
	e.writeln("declare ptr @wolf_dns_lookup(ptr)")
	e.writeln("declare ptr @wolf_get_client_ip()")
	e.writeln("declare i64 @wolf_socket_create(i64, i64, i64)")
	e.writeln("declare i64 @wolf_socket_connect(i64, ptr, i64)")
	e.writeln("declare i64 @wolf_socket_send(i64, ptr)")
	e.writeln("declare ptr @wolf_socket_recv(i64, i64)")
	e.writeln("declare void @wolf_socket_close(i64)")
	e.writeln("")

	// Closure function definitions (lifted anonymous functions)
	if e.closureDefs.Len() > 0 {
		e.buf.WriteString(e.closureDefs.String())
		e.closureDefs.Reset()
	}

	// Body
	e.buf.WriteString(bodyStr)

	return e.buf.String()
}

func initStatementsEndWithReturn(stmts []ir.Stmt) bool {
	if len(stmts) == 0 {
		return false
	}
	_, ok := stmts[len(stmts)-1].(*ir.ReturnStmt)
	return ok
}

// ========== Function Emission ==========

func (e *LLVMEmitter) collectLocalVars(stmts []ir.Stmt) {
	for _, stmt := range stmts {
		switch s := stmt.(type) {
		case *ir.VarDeclStmt:
			llType := e.wolfTypeToLLVM(s.Type)
			if llType == "" || llType == "ptr" {
				if s.Value != nil {
					llType = e.inferExprType(s.Value)
				}
				if llType == "" {
					llType = "ptr"
				}
			}
			e.varTypes[s.Name] = llType
		case *ir.AssignStmt:
			if target, ok := s.Target.(*ir.Ident); ok {
				if e.varTypes[target.Name] == "" {
					llType := e.inferExprType(s.Value)
					if llType == "" {
						llType = "ptr"
					}
					e.varTypes[target.Name] = llType
				}
			}
		case *ir.IfStmt:
			e.collectLocalVars(s.Body)
			for _, elif := range s.ElseIfs {
				e.collectLocalVars(elif.Body)
			}
			if s.ElseBody != nil {
				e.collectLocalVars(s.ElseBody)
			}
		case *ir.ForStmt:
			if s.Init != nil {
				e.collectLocalVars([]ir.Stmt{s.Init})
			}
			e.collectLocalVars(s.Body)
		case *ir.RangeStmt:
			e.varTypes[s.Value] = "ptr"
			if s.Key != "" {
				e.varTypes[s.Key] = "ptr" // or infer
			}
			e.collectLocalVars(s.Body)
		case *ir.SwitchStmt:
			for _, c := range s.Cases {
				e.collectLocalVars(c.Body)
			}
			if s.Default != nil {
				e.collectLocalVars(s.Default)
			}
		case *ir.TryCatchStmt:
			e.varTypes[s.CatchVar] = "ptr"
			e.collectLocalVars(s.TryBody)
			e.collectLocalVars(s.CatchBody)
		case *ir.BlockStmt:
			e.collectLocalVars(s.Stmts)
		}
	}
}

// functionHasReturnValue scans a function body for any return statement
// that returns a value (i.e., not a bare "return").
func functionHasReturnValue(stmts []ir.Stmt) bool {
	for _, s := range stmts {
		switch st := s.(type) {
		case *ir.ReturnStmt:
			if len(st.Values) > 0 {
				return true
			}
		case *ir.IfStmt:
			if functionHasReturnValue(st.Body) || functionHasReturnValue(st.ElseBody) {
				return true
			}
		case *ir.BlockStmt:
			if functionHasReturnValue(st.Stmts) {
				return true
			}
		case *ir.ForStmt:
			if functionHasReturnValue(st.Body) {
				return true
			}
		case *ir.RangeStmt:
			if functionHasReturnValue(st.Body) {
				return true
			}
		case *ir.SwitchStmt:
			for _, c := range st.Cases {
				if functionHasReturnValue(c.Body) {
					return true
				}
			}
			if functionHasReturnValue(st.Default) {
				return true
			}
		}
	}
	return false
}

func (e *LLVMEmitter) emitFunction(fn *ir.Function) {
	// Build param list
	// ── Integer Unboxing: promote param types if this function is integer-pure ──
	// Instead of ptr, pure-integer params are emitted as i64, eliminating
	// the wolf_val_int() boxing call on every recursive call edge.
	params := make([]string, len(fn.Params))
	paramLLTypes := make([]string, len(fn.Params))
	for i, p := range fn.Params {
		llType := e.wolfTypeToLLVM(p.Type)
		if llType == "ptr" && e.intUnboxFuncs[fn.Name] {
			llType = "i64" // unbox: integer-pure param
		}
		paramLLTypes[i] = llType
		params[i] = fmt.Sprintf("%s %%%s.arg", llType, p.Name)
	}

	retType := "void"
	if len(fn.ReturnTypes) > 0 {
		retType = e.wolfTypeToLLVM(fn.ReturnTypes[0])
	} else if functionHasReturnValue(fn.Body) {
		// Wolf methods without explicit return types that return values
		// should be promoted to ptr (the universal Wolf type)
		retType = "ptr"
		if e.intUnboxFuncs[fn.Name] {
			retType = "i64" // unbox: integer-pure return
		}
	}

	e.currentRetType = retType
	fullName := fn.Name
	e.writeln(fmt.Sprintf("define %s @wolf_%s(%s) {", retType, fullName, strings.Join(params, ", ")))
	e.writeln("entry:")
	e.indent++

	// Reset local var types and instance tracking per function
	oldVarTypes := e.varTypes
	e.varTypes = make(map[string]string)
	e.emittedTypes = make(map[string]string)
	oldVarClass := e.varClass
	e.varClass = make(map[string]string)
	if fn.IsMethod && fn.Receiver != "" {
		e.varClass["this"] = fn.Receiver
	}

	// Register parameters — use promoted i64 type for integer-pure functions
	for i, p := range fn.Params {
		e.varTypes[p.Name] = paramLLTypes[i]
	}

	// Pre-scan statements to find all local vars and determine their types
	e.collectLocalVars(fn.Body)

	e.capturedVars = make(map[string]bool)
	scanCaptured(fn.Body, e.varTypes, e.capturedVars)

	// Emit allocas in entry block
	for name, llType := range e.varTypes {
		if e.capturedVars[name] {
			size := 8
			if llType == "i1" {
				size = 1
			}
			e.writelnIndent(fmt.Sprintf("%%%s = call ptr @wolf_req_alloc(i64 %d)", name, size))
		} else {
			e.writelnIndent(fmt.Sprintf("%%%s = alloca %s", name, llType))
		}
	}

	// Store args into parameter allocas — use the promoted type
	for i, p := range fn.Params {
		llType := paramLLTypes[i]
		e.writelnIndent(fmt.Sprintf("store %s %%%s.arg, ptr %%%s", llType, p.Name, p.Name))
	}

	for _, stmt := range fn.Body {
		e.emitStmt(stmt)
	}

	// Add implicit return if missing
	if !e.lastStmtIsReturn(fn.Body) {
		if retType == "void" {
			e.writelnIndent("ret void")
		} else {
			e.writelnIndent(fmt.Sprintf("ret %s null", retType))
		}
	}

	e.varTypes = oldVarTypes
	e.varClass = oldVarClass
	e.indent--
	e.writeln("}")
}

func (e *LLVMEmitter) emitConstructor(fn *ir.Function, className string) {
	params := make([]string, len(fn.Params))
	for i, p := range fn.Params {
		llType := e.wolfTypeToLLVM(p.Type)
		params[i] = fmt.Sprintf("%s %%%s.arg", llType, p.Name)
	}

	emitName := fn.Name
	if !strings.HasPrefix(emitName, "wolf_") {
		emitName = "wolf_" + emitName
	}

	e.writeln(fmt.Sprintf("define ptr @%s(%s) {", emitName, strings.Join(params, ", ")))
	e.writeln("entry:")
	e.indent++

	// Keep track of previous return type and restore it after
	prevRetType := e.currentRetType
	e.currentRetType = "ptr"

	// Reset local var types (but keep param types!)
	oldVarTypes := e.varTypes
	e.varTypes = make(map[string]string)
	e.emittedTypes = make(map[string]string)
	oldVarClass := e.varClass
	e.varClass = make(map[string]string)
	e.varClass["this"] = className

	// Register parameters first
	for _, p := range fn.Params {
		llType := e.wolfTypeToLLVM(p.Type)
		e.varTypes[p.Name] = llType
	}

	// Pre-scan statements to find all local vars and determine their types
	e.collectLocalVars(fn.Body)

	e.capturedVars = make(map[string]bool)
	scanCaptured(fn.Body, e.varTypes, e.capturedVars)

	// Add special 'this' variable implicitly for constructor
	e.varTypes["this"] = "ptr"

	// Emit allocas in entry block
	for name, llType := range e.varTypes {
		if e.capturedVars[name] {
			size := 8
			if llType == "i1" {
				size = 1
			}
			e.writelnIndent(fmt.Sprintf("%%%s = call ptr @wolf_req_alloc(i64 %d)", name, size))
		} else {
			e.writelnIndent(fmt.Sprintf("%%%s = alloca %s", name, llType))
		}
	}

	// Store args into parameter allocas
	for _, p := range fn.Params {
		llType := e.wolfTypeToLLVM(p.Type)
		e.writelnIndent(fmt.Sprintf("store %s %%%s.arg, ptr %%%s", llType, p.Name, p.Name))
	}

	clsLabel := e.addStringConst(className)
	clsLen := len(className) + 1
	e.writelnIndent(fmt.Sprintf("%%%s.name_var = getelementptr [%d x i8], ptr %s, i64 0, i64 0", className, clsLen, clsLabel))
	thisReg := e.nextLocal()
	e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_class_create(ptr %%%s.name_var)", thisReg, className))
	e.writelnIndent(fmt.Sprintf("store ptr %s, ptr %%this", thisReg))

	for _, stmt := range fn.Body {
		e.emitStmt(stmt)
	}

	retReg := e.nextLocal()
	e.writelnIndent(fmt.Sprintf("%s = load ptr, ptr %%this", retReg))
	e.writelnIndent(fmt.Sprintf("ret ptr %s", retReg))

	e.currentRetType = prevRetType
	e.varTypes = oldVarTypes
	e.varClass = oldVarClass
	e.indent--
	e.writeln("}")
}

// emitDefaultConstructor emits a zero-arg constructor for classes that have no
// explicit `constructor()` body (e.g. classes that only implement interfaces).
// Generates: define ptr @wolf_NewFoo() { ... call wolf_class_create ... ret ptr }
func (e *LLVMEmitter) emitDefaultConstructor(className string) {
	emitName := "wolf_New" + className

	// Register in funcSigs so call sites resolve correctly
	e.funcSigs["New"+className] = &ir.Function{
		Name:        "New" + className,
		ReturnTypes: []string{"ptr"},
		Params:      []*ir.Param{},
	}

	clsLabel := e.addStringConst(className)
	clsLen := len(className) + 1

	e.writeln(fmt.Sprintf("define ptr @%s() {", emitName))
	e.writeln("entry:")
	e.indent++
	e.writelnIndent("%this = alloca ptr")
	e.writelnIndent(fmt.Sprintf("%%%s.name_var = getelementptr [%d x i8], ptr %s, i64 0, i64 0", className, clsLen, clsLabel))
	thisReg := e.nextLocal()
	e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_class_create(ptr %%%s.name_var)", thisReg, className))
	e.writelnIndent(fmt.Sprintf("store ptr %s, ptr %%this", thisReg))
	retReg := e.nextLocal()
	e.writelnIndent(fmt.Sprintf("%s = load ptr, ptr %%this", retReg))
	e.writelnIndent(fmt.Sprintf("ret ptr %s", retReg))
	e.indent--
	e.writeln("}")
}

func (e *LLVMEmitter) lastStmtIsReturn(stmts []ir.Stmt) bool {

	if len(stmts) == 0 {
		return false
	}
	_, ok := stmts[len(stmts)-1].(*ir.ReturnStmt)
	return ok
}

// ========== Statement Emission ==========

// resolveModelClassName depends on classExtends being populated
// before propClass/varClass assignment tracking runs.
// AutoDiscover processes files alphabetically — controllers (C)
// before models (M) — so models must be registered in a prior pass.
// If this breaks, ensure model files are parsed in Phase 2 before
// controller method bodies are analyzed.
func (e *LLVMEmitter) resolveModelClassName(name string) string {
	if _, exists := e.classExtends[name]; exists {
		e.writelnIndent(fmt.Sprintf("; DEBUG resolveModelClassName: found exact %s", name))
		return name
	}
	if _, exists := e.classExtends[name+"Model"]; exists {
		e.writelnIndent(fmt.Sprintf("; DEBUG resolveModelClassName: resolved %s to %s", name, name+"Model"))
		return name + "Model"
	}
	e.writelnIndent(fmt.Sprintf("; DEBUG resolveModelClassName: failed to resolve %s", name))
	return name
}

func (e *LLVMEmitter) emitStmt(stmt ir.Stmt) {
	switch s := stmt.(type) {
	case *ir.VarDeclStmt:
		e.emitVarDecl(s)
	case *ir.AssignStmt:
		e.emitAssign(s)
	case *ir.ExprStmt:
		e.emitExprStmt(s)
	case *ir.ReturnStmt:
		e.emitReturn(s)
	case *ir.IfStmt:
		e.emitIf(s)
	case *ir.ForStmt:
		e.emitFor(s)
	case *ir.RangeStmt:
		e.emitRange(s)
	case *ir.SwitchStmt:
		e.emitSwitch(s)
	case *ir.ServeStmt:
		e.emitServe(s)
	case *ir.RespondStmt:
		e.emitRespond(s)
	case *ir.BlockStmt:
		for _, inner := range s.Stmts {
			e.emitStmt(inner)
		}
	case *ir.TryCatchStmt:
		e.emitTryCatch(s)
	case *ir.SuperviseStmt:
		e.emitSupervise(s)
	case *ir.SpawnStmt:
		e.emitSpawn(s)
	case *ir.WaitAllStmt:
		e.emitWaitAll(s)
	case *ir.TraceStmt:
		e.emitTrace(s)
	case *ir.CronStmt:
		e.emitCron(s)
	case *ir.MLBlockStmt:
		e.emitMLBlock(s)
	case *ir.RawStmt:
		e.writelnIndent(fmt.Sprintf("; raw: %s", s.Code))
	default:
		e.writelnIndent(fmt.Sprintf("; TODO: unhandled statement type %T", stmt))
	}
}

func (e *LLVMEmitter) emitMLBlock(s *ir.MLBlockStmt) {
	e.writelnIndent("; --- @ml block ---")

	// Create string constants for the Python source and an empty JSON input
	srcLabel := e.addStringConst(s.PythonCode)
	jsonLabel := e.addStringConst("{}") // MVP: empty input vars

	// Call the native CGO exported ML bridge
	resReg := e.nextLocal()
	e.writelnIndent(fmt.Sprintf("%s = call ptr @WolfML_Exec(ptr %s, ptr %s)", resReg, srcLabel, jsonLabel))

	// Print the output of the Python script to stdout for the MVP implementation
	e.writelnIndent(fmt.Sprintf("call void @wolf_print_str(ptr %s)", resReg))
	e.writelnIndent("call void @wolf_println()")
}

func (e *LLVMEmitter) emitSupervise(s *ir.SuperviseStmt) {
	strategyCode := 0
	switch s.Strategy {
	case "escalate":
		strategyCode = 1
	case "one_for_one":
		strategyCode = 2
	case "one_for_all":
		strategyCode = 3
	} // restart = 0

	e.writelnIndent(fmt.Sprintf("call void @wolf_supervise_begin(i64 %d, i64 %d)", strategyCode, s.Max))
	for _, stmt := range s.Body {
		e.emitStmt(stmt)
	}
	e.writelnIndent("call void @wolf_supervise_end()")
}

func (e *LLVMEmitter) emitSpawn(s *ir.SpawnStmt) {
	// Wrap the call in a parameterless closure
	closureName := e.emitFuncLit(&ir.FuncLit{
		Params:      []*ir.Param{},
		ReturnTypes: []string{},
		Body:        []ir.Stmt{&ir.ExprStmt{Expr: s.Call}},
	})

	// Invoke WolfScheduler spawn API
	// e.g. call void @wolf_spawn_task(ptr @closureName)
	e.writelnIndent(fmt.Sprintf("call void @wolf_spawn_task(ptr %s)", closureName))
}

func (e *LLVMEmitter) emitCron(s *ir.CronStmt) {
	closureReg := e.emitFuncLit(&ir.FuncLit{
		Params:      []*ir.Param{},
		ReturnTypes: []string{},
		Body:        s.Body,
	})
	schedConst := e.addStringConst(s.Schedule)
	e.writelnIndent(fmt.Sprintf("call void @wolf_cron_schedule(ptr %s, ptr %s)", schedConst, closureReg))
}

func (e *LLVMEmitter) emitWaitAll(s *ir.WaitAllStmt) {
	e.writelnIndent("call void @wolf_task_wait_all()")
}

func (e *LLVMEmitter) emitTrace(s *ir.TraceStmt) {
	spanVal := e.emitExpr(s.SpanName, "ptr")
	e.writelnIndent(fmt.Sprintf("call void @wolf_trace_start(ptr %s)", spanVal))
	for _, stmt := range s.Body {
		e.emitStmt(stmt)
	}
	e.writelnIndent(fmt.Sprintf("call void @wolf_trace_end(ptr %s)", spanVal))
}

func (e *LLVMEmitter) emitTryCatch(s *ir.TryCatchStmt) {
	// Clear any previous dangling error before entering try block
	e.writelnIndent("call void @wolf_clear_error()")

	catchLabel := e.nextLabel("catch")
	doneLabel := e.nextLabel("try.done")

	e.errHandlerStack = append(e.errHandlerStack, catchLabel)

	for _, stmt := range s.TryBody {
		e.emitStmt(stmt)
	}

	// Pop handler stack on success
	e.errHandlerStack = e.errHandlerStack[:len(e.errHandlerStack)-1]
	e.writelnIndent(fmt.Sprintf("br label %%%s", doneLabel))
	e.writeln("")

	// Catch block
	e.writeln(fmt.Sprintf("%s:", catchLabel))
	e.indent++
	errReg := e.nextLocal()
	e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_get_error()", errReg))
	e.writelnIndent(fmt.Sprintf("store ptr %s, ptr %%%s", errReg, s.CatchVar))

	for _, stmt := range s.CatchBody {
		e.emitStmt(stmt)
	}
	e.writelnIndent(fmt.Sprintf("br label %%%s", doneLabel))
	e.indent--
	e.writeln("")

	e.writeln(fmt.Sprintf("%s:", doneLabel))
}

func (e *LLVMEmitter) checkErrorPropagate() {
	hasErr := e.nextLocal()
	e.writelnIndent(fmt.Sprintf("%s = call i1 @wolf_has_error()", hasErr))

	errTrue := e.nextLabel("err.true")
	errFalse := e.nextLabel("err.false")

	e.writelnIndent(fmt.Sprintf("br i1 %s, label %%%s, label %%%s", hasErr, errTrue, errFalse))
	e.writeln("")
	e.writeln(fmt.Sprintf("%s:", errTrue))
	e.indent++

	if len(e.errHandlerStack) > 0 {
		catchLbl := e.errHandlerStack[len(e.errHandlerStack)-1]
		e.writelnIndent(fmt.Sprintf("br label %%%s", catchLbl))
	} else {
		// Propagate up to caller
		if e.currentRetType == "void" {
			e.writelnIndent("ret void")
		} else if e.currentRetType == "i64" {
			e.writelnIndent("ret i64 0")
		} else if e.currentRetType == "i32" {
			e.writelnIndent("ret i32 1")
		} else if e.currentRetType == "i1" {
			e.writelnIndent("ret i1 0")
		} else if e.currentRetType == "double" {
			e.writelnIndent("ret double 0.0")
		} else {
			e.writelnIndent(fmt.Sprintf("ret %s null", e.currentRetType))
		}
	}
	e.indent--
	e.writeln("")
	e.writeln(fmt.Sprintf("%s:", errFalse))
}

func (e *LLVMEmitter) emitServe(s *ir.ServeStmt) {
	portVal := e.emitExpr(s.Port, "i64")
	handlerVal := e.emitExpr(s.Handler, "ptr")
	if e.IsCGI {
		e.writelnIndent(fmt.Sprintf("call void @wolf_cgi_serve(ptr %s)", handlerVal))
	} else {
		e.writelnIndent(fmt.Sprintf("call void @wolf_http_serve(i64 %s, ptr %s)", portVal, handlerVal))
	}
}

func (e *LLVMEmitter) emitRespond(s *ir.RespondStmt) {
	statusVal := e.emitExpr(s.Status, "i64")
	bodyVal := e.emitArgAsString(s.Body)
	// RespondStmt in WIR usually maps to the modern wolf_http_res_status/write in LLVM
	// However, for pure LLVM compatibility with the old respond() built-in:
	e.writelnIndent(fmt.Sprintf("call void @wolf_http_res_status(i64 0, i64 %s)", statusVal))
	e.writelnIndent(fmt.Sprintf("call void @wolf_http_res_write(i64 0, ptr %s)", bodyVal))
}

func (e *LLVMEmitter) emitVarDecl(s *ir.VarDeclStmt) {
	llType := e.wolfTypeToLLVM(s.Type)
	if llType == "" || llType == "ptr" {
		// Try to infer type from value
		if s.Value != nil {
			llType = e.inferExprType(s.Value)
		}
		if llType == "" {
			llType = "ptr"
		}
	}

	if s.Value != nil {
		// Track class instance: $e = new English() → varClass["e"] = "English"
		if call, ok := s.Value.(*ir.CallExpr); ok {
			if ident, ok2 := call.Callee.(*ir.Ident); ok2 {
				if strings.HasPrefix(ident.Name, "New") {
					e.varClass[s.Name] = strings.TrimPrefix(ident.Name, "New")
				}
			}
		}
		val := e.emitExpr(s.Value, llType)
		e.writelnIndent(fmt.Sprintf("store %s %s, ptr %%%s", llType, val, s.Name))
	}
}

func (e *LLVMEmitter) emitAssign(s *ir.AssignStmt) {
	e.writelnIndent(fmt.Sprintf("; DEBUG AssignStmt target type: %T", s.Target))
	switch target := s.Target.(type) {
	case *ir.Ident:
		// Infer type from value expression
		llType := e.inferExprType(s.Value)
		if llType == "" {
			llType = "ptr"
		}

		// Get stored type (may differ for reassignment)
		storedType, ok := e.varTypes[target.Name]
		if !ok {
			storedType = llType
		}

		// Track class instance: $e = new English() → varClass["e"] = "English"
		if call, ok2 := s.Value.(*ir.CallExpr); ok2 {
			if ident, ok3 := call.Callee.(*ir.Ident); ok3 {
				if strings.HasPrefix(ident.Name, "New") {
					e.varClass[target.Name] = strings.TrimPrefix(ident.Name, "New")
				}
			}
		}

		// Track local var class from model factory:
		// $userModel = $this->model("User") → varClass["userModel"] = "User"
		if mc, ok := s.Value.(*ir.MethodCallExpr); ok {
			if mc.Method == "model" && len(mc.Args) == 1 {
				if strLit, ok := mc.Args[0].(*ir.StringLit); ok {
					e.varClass[target.Name] = e.resolveModelClassName(strLit.Value)
				}
			}
		}

		val := e.emitExpr(s.Value, storedType)
		e.writelnIndent(fmt.Sprintf("store %s %s, ptr %%%s", storedType, val, target.Name))
	case *ir.FieldAccess:
		// Track property class from model factory:
		// $this->userModel = $this->model("User") → propClass["userModel"] = "User"
		if mc, ok := s.Value.(*ir.MethodCallExpr); ok {
			if mc.Method == "model" && len(mc.Args) == 1 {
				if strLit, ok := mc.Args[0].(*ir.StringLit); ok {
					e.propClass[target.Field] = e.resolveModelClassName(strLit.Value)
				}
			}
		}

		objVal := e.emitExpr(target.Object, "ptr")
		valVal := e.emitArgAsString(s.Value)
		keyLabel := e.addStringConst(target.Field)
		keyReg := e.nextLocal()
		byteLen := len(target.Field) + 1
		e.writelnIndent(fmt.Sprintf("%s = getelementptr [%d x i8], ptr %s, i64 0, i64 0", keyReg, byteLen, keyLabel))
		e.writelnIndent(fmt.Sprintf("call void @wolf_map_set(ptr %s, ptr %s, ptr %s)", objVal, keyReg, valVal))
	case *ir.IndexExpr:
		objVal := e.emitExpr(target.Object, "ptr")
		idxType := e.inferExprType(target.Index)
		idxVal := e.emitExpr(target.Index, idxType)
		if idxType == "i64" {
			boxedIdx := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_val_int(i64 %s)", boxedIdx, idxVal))
			idxVal = boxedIdx
		} else if idxType != "ptr" {
			stringPtr := e.emitArgAsString(target.Index)
			idxVal = stringPtr
		}
		valVal := e.emitArgAsString(s.Value)
		e.writelnIndent(fmt.Sprintf("call void @wolf_index_set(ptr %s, ptr %s, ptr %s)", objVal, idxVal, valVal))
	default:
		e.writelnIndent(fmt.Sprintf("; TODO: complex assignment target %T", s.Target))
	}
}

// inferExprType returns the LLVM type of the given expression.
func (e *LLVMEmitter) inferExprType(expr ir.Expr) string {
	switch ex := expr.(type) {
	case *ir.IntLit:
		return "i64"
	case *ir.FloatLit:
		return "double"
	case *ir.BoolLit:
		return "i1"
	case *ir.StringLit:
		return "ptr"
	case *ir.NilLit:
		return "ptr"
	case *ir.BinaryExpr:
		// Arithmetic ops on ints → i64, comparisons → i1
		switch ex.Op {
		case "==", "!=", "<", ">", "<=", ">=", "&&", "||":
			return "i1"
		default:
			if ex.Op == "+" && (e.inferExprType(ex.Left) == "ptr" || e.inferExprType(ex.Right) == "ptr") {
				if e.inferExprType(ex.Left) == "i64" || e.inferExprType(ex.Right) == "i64" {
					return "i64"
				}
				return "ptr"
			}
			// Check if either side is float
			if e.inferExprType(ex.Left) == "double" || e.inferExprType(ex.Right) == "double" {
				return "double"
			}
			return "i64"
		}
	case *ir.UnaryExpr:
		if ex.Op == "!" {
			return "i1"
		}
		return e.inferExprType(ex.Operand)
	case *ir.FmtSprintf:
		return "ptr"
	case *ir.StringConcat:
		return "ptr"
	case *ir.CallExpr:
		if ident, ok := ex.Callee.(*ir.Ident); ok {
			// Integer-pure user-defined functions return i64 directly
			if e.intUnboxFuncs[ident.Name] {
				return "i64"
			}
			switch ident.Name {
			case "time", "strtotime", "db_execute", "db_row_count", "db_last_insert_id",
				"count", "strlen", "strpos", "strrpos", "str_word_count", "strcmp",
				"intval", "intdiv", "array_length", "array_search", "rand", "argc",
				"time_now", "time_ms", "time_ns", "wolf_time_now", "wolf_time_ms", "wolf_time_ns",
				"date_create", "date_add_days", "date_add_months", "date_diff_days",
				"wolf_date_create", "wolf_date_add_days", "wolf_date_add_months", "wolf_date_diff_days",
				"wolf_intval", "wolf_intdiv", "wolf_count", "wolf_strcmp", "wolf_strlen", "wolf_strpos", "wolf_strrpos", "wolf_argc",
				"wolf_math_random", "wolf_rand_hex", "wolf_strings_length", "wolf_array_length",
				"preg_match_all", "wolf_preg_match_all",
				"redis_del", "wolf_redis_del", "randomint", "wolf_math_randomint",
				"system_exec", "wolf_system_exec",
				// Money arithmetic — all return i64 (cents)
				"money_add", "wolf_money_add",
				"money_subtract", "wolf_money_subtract",
				"money_multiply", "wolf_money_multiply",
				"money_divide", "wolf_money_divide",
				"money_percentage", "wolf_money_percentage",
				"socket_create", "wolf_socket_create", "socket_connect", "wolf_socket_connect", "socket_send", "wolf_socket_send":
				return "i64"
			case "wolf_http_request", "wolf_http_get", "wolf_http_post", "wolf_http_put", "wolf_http_delete", "wolf_http_patch",
				"wolf_http_client_res_body", "wolf_http_client_res_json", "wolf_http_client_res_header",
				"wolf_url_encode", "wolf_url_decode", "wolf_url_parse", "wolf_build_query", "wolf_dns_lookup", "wolf_get_client_ip", "http_query", "wolf_http_query", "redis_connect", "wolf_redis_connect", "redis_get", "wolf_redis_get",
				"socket_recv", "wolf_socket_recv":
				return "ptr"
			case "date", "env", "session_get", "date_to_iso", "wolf_date_to_iso":
				return "ptr"
			case "redis_exists", "wolf_redis_exists", "wolf_boolval", "wolf_is_numeric", "wolf_defined", "wolf_is_email",
				"date_is_past", "date_is_future", "isempty", "wolf_strings_isempty",
				"wolf_date_is_past", "wolf_date_is_future",
				"preg_match", "wolf_preg_match",
				// Filesystem ops — all return i1 (bool)
				"file_exists", "wolf_file_exists",
				"file_write", "wolf_file_write",
				"file_append", "wolf_file_append",
				"file_delete", "wolf_file_delete",
				"file_copy", "wolf_file_copy",
				"file_move", "wolf_file_move",
				"dir_exists", "wolf_dir_exists",
				"dir_create", "wolf_dir_create":
				return "i1"
			case "wolf_http_client_res_status", "wolf_http_client_res_ok", "wolf_http_client_res_failed":
				return "i64"
			case "http_header", "wolf_http_header", "http_status", "http_response_code", "wolf_http_status", "redis_set", "wolf_redis_set":
				return "void"
			case "similar_text", "wolf_similar_text", "array_mean", "wolf_array_mean", "array_std_dev", "wolf_array_std_dev", "round", "wolf_math_round":
				return "double"
			}
			if fnSig, exists := e.funcSigs[ident.Name]; exists && len(fnSig.ReturnTypes) > 0 {
				return e.wolfTypeToLLVM(fnSig.ReturnTypes[0])
			}
		}
		return "ptr" // default for function calls
	case *ir.MethodCallExpr:
		if entry, ok := methodDispatch[ex.Method]; ok {
			return entry.retType
		}

		var calleeName string
		expectedArgs := len(ex.Args) + 1 // +1 for explicit 'this'

		// 1. Try exact class dispatch if known
		if ident, ok := ex.Object.(*ir.Ident); ok {
			if className, hasClass := e.varClass[ident.Name]; hasClass {
				directName := fmt.Sprintf("%s_%s", className, ex.Method)
				if fnSig, found := e.funcSigs[directName]; found {
					calleeName = directName
					if len(fnSig.ReturnTypes) > 0 {
						return e.wolfTypeToLLVM(fnSig.ReturnTypes[0])
					}
					return "ptr"
				}
			}
		}

		// 2. Fallback to suffix search
		for name, sig := range e.funcSigs {
			if strings.HasSuffix(name, "_"+ex.Method) {
				if len(sig.Params) == expectedArgs {
					calleeName = name
					break
				}
			}
		}
		if calleeName == "" {
			calleeName = ex.Method
		}

		fnSig := e.funcSigs[calleeName]
		if fnSig != nil && len(fnSig.ReturnTypes) > 0 {
			return e.wolfTypeToLLVM(fnSig.ReturnTypes[0])
		}
		return "ptr"
	case *ir.StaticCall:
		// Convert Wolf_Math::Abs or math.abs to generic names
		cfunc := strings.ToLower(fmt.Sprintf("%s_%s", ex.Class, ex.Method))
		switch cfunc {
		case "wolf_math_abs", "wolf_math_ceil", "wolf_math_floor", "wolf_math_max", "wolf_math_min", "math_abs", "math_ceil", "math_floor", "math_max", "math_min",
			"wolf_math_sin", "wolf_math_cos", "wolf_math_tan", "wolf_math_asin", "wolf_math_acos", "wolf_math_atan", "wolf_math_atan2",
			"wolf_math_sqrt", "wolf_math_pow", "wolf_math_log", "wolf_math_log10", "wolf_math_exp",
			"wolf_math_round", "wolf_math_fmod", "wolf_math_pi",
			"math_sin", "math_cos", "math_tan", "math_asin", "math_acos", "math_atan", "math_atan2",
			"math_sqrt", "math_pow", "math_log", "math_log10", "math_exp",
			"math_round", "math_fmod", "math_pi":
			return "double"
		case "wolf_math_random", "math_random", "db_execute", "db_row_count", "db_last_insert_id", "wolf_array_length", "wolf_math_randomint", "wolf_strings_charcode_at", "wolf_strings_charcodeat", "strings_charcodeat", "wolf_strings_length", "strings_length":
			return "i64"
		case "wolf_number_format":
			return "ptr"
		case "wolf_json_encode", "wolf_json_decode", "wolf_strings_upper", "wolf_strings_join", "wolf_strings_replace", "wolf_redis_connect", "wolf_redis_get", "wolf_http_query", "wolf_strings_substring":
			return "ptr"
		case "wolf_strings_contains", "wolf_env_has", "wolf_strings_isempty", "wolf_redis_exists":
			return "i1"
		case "wolf_redis_set", "wolf_http_header", "wolf_http_status", "wolf_array_push", "arrays_array_push", "wolf_arrays_array_push":
			return "void"
		case "db_connect", "db_prepare", "db_fetch_all", "db_fetch_one":
			return "ptr"
		}
		return "ptr"
	case *ir.Ident:
		if t, ok := e.varTypes[ex.Name]; ok {
			return t
		}
		return "ptr"
	default:
		return "ptr"
	}
}

func (e *LLVMEmitter) emitExprStmt(s *ir.ExprStmt) {
	switch expr := s.Expr.(type) {
	case *ir.CallExpr:
		e.emitCallExpr(expr)
	case *ir.MethodCallExpr:
		e.emitMethodCall(expr)
	default:
		e.emitExpr(s.Expr, "")
	}
}

func (e *LLVMEmitter) emitReturn(s *ir.ReturnStmt) {
	if len(s.Values) == 0 {
		if e.currentRetType == "ptr" {
			e.writelnIndent("ret ptr null")
		} else {
			e.writelnIndent("ret void")
		}
	} else {
		llType := e.inferExprType(s.Values[0])
		val := e.emitExpr(s.Values[0], llType)

		// BUG-089 FIX: inferExprType can be wrong — it follows varTypes which tracks
		// declared/assigned types, not the actual LLVM type that emitExpr produced.
		// Example: `return $n % 2 == 0` where $n is ptr-tracked: inferExprType returns
		// "ptr" but emitExpr emits `icmp eq i64 -> i1`. Without this correction,
		// emitReturn sees llType="ptr", skips all coercions, and emits `ret ptr %icmp_reg`
		// which returns the raw 0/1 integer as a pointer address (raw memory address).
		// Use emittedTypes as ground truth — it is written by emitExpr after actual emission.
		if actual, ok := e.emittedTypes[val]; ok {
			llType = actual
		}

		// BUG-072 FIX: void functions must always emit "ret void" regardless of
		// what the return expression evaluates to. Emitting "ret ptr %x" inside
		// "define void @f()" is an LLVM type mismatch error. This happens in void
		// controller methods that contain early-return guards like:
		//   return $this->RouteProtection()
		// where RouteProtection() returns ptr but the caller is void.
		if e.currentRetType == "void" {
			_ = val // expression already emitted above for side-effects
			e.writelnIndent("ret void")
			return
		}

		// If the function explicitly or implicitly returns ptr, coerce mismatching types
		if e.currentRetType == "ptr" {
			if llType == "i1" {
				casted := e.nextLocal()
				// Use wolf_bool_to_string to box boolean returns into standard string representation
				// ("true"/"false"). wolf_val_bool was incorrectly used here and it produced
				// a tagged wolf_value_t* which broke wolf_boolval string-truthiness tests.
				e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_bool_to_string(i1 %s)", casted, val))
				val = casted
				llType = "ptr"
			} else if llType == "i64" {
				casted := e.nextLocal()
				e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_int_to_string(i64 %s)", casted, val))
				val = casted
				llType = "ptr"
			} else if llType == "double" {
				casted := e.nextLocal()
				e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_float_to_string(double %s)", casted, val))
				val = casted
				llType = "ptr"
			}
		} else if e.currentRetType == "i64" && llType == "ptr" {
			casted := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = call i64 @wolf_intval(ptr %s)", casted, val))
			val = casted
			llType = "i64"
		} else if e.currentRetType == "i64" && llType == "i1" {
			// BUG-089 companion: intUnboxFuncs promotes return type to i64 but the
			// body returned an icmp (i1). Zero-extend i1→i64 so the signature matches.
			// Example: `function is_even($n) { return $n % 2 == 0 }` gets i64 return
			// type from intUnboxFuncs, but `srem i64; icmp eq → i1`.
			casted := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = zext i1 %s to i64", casted, val))
			val = casted
			llType = "i64"
		} else if e.currentRetType == "i32" && llType == "i64" {
			casted := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = trunc i64 %s to i32", casted, val))
			val = casted
			llType = "i32"
		} else if e.currentRetType == "i32" && llType == "i1" {
			casted := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = zext i1 %s to i32", casted, val))
			val = casted
			llType = "i32"
		} else if e.currentRetType == "i32" && llType == "ptr" {
			intValue := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = call i64 @wolf_intval(ptr %s)", intValue, val))
			casted := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = trunc i64 %s to i32", casted, intValue))
			val = casted
			llType = "i32"
		} else if e.currentRetType == "double" && llType == "ptr" {
			casted := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = call double @wolf_floatval(ptr %s)", casted, val))
			val = casted
			llType = "double"
		} else if e.currentRetType == "double" && llType == "i1" {
			// Bool-to-double: uitofp i1→double (0.0 or 1.0)
			casted := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = uitofp i1 %s to double", casted, val))
			val = casted
			llType = "double"
		} else if e.currentRetType == "i1" && llType == "ptr" {
			casted := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = call i1 @wolf_boolval(ptr %s)", casted, val))
			val = casted
			llType = "i1"
		}

		e.writelnIndent(fmt.Sprintf("ret %s %s", llType, val))
	}
}

// ========== FIX: coerceToBool ==========
// coerceToBool guarantees the returned register is i1.
// Must be called on every branch condition before emitting br i1.
// Uses emittedTypes map as ground truth — inferExprType can be wrong
// when varTypes shadows the actual call return type (e.g. wolf_password_verify
// returns i1 but varTypes["token"] = "ptr" causes inferExprType to return "ptr").
func (e *LLVMEmitter) coerceToBool(val string, hintType string) string {
	// Use actual emitted type if tracked, otherwise fall back to hint
	actualType := hintType
	if tracked, ok := e.emittedTypes[val]; ok {
		actualType = tracked
	}
	switch actualType {
	case "i1":
		return val
	case "i64":
		casted := e.nextLocal()
		e.writelnIndent(fmt.Sprintf("%s = icmp ne i64 %s, 0", casted, val))
		return casted
	case "double":
		casted := e.nextLocal()
		e.writelnIndent(fmt.Sprintf("%s = fcmp one double %s, 0.0", casted, val))
		return casted
	default: // "ptr" or anything unexpected — treat as pointer truthiness
		casted := e.nextLocal()
		e.writelnIndent(fmt.Sprintf("%s = call i1 @wolf_boolval(ptr %s)", casted, val))
		return casted
	}
}

// ========== FIX: emitIf — uses coerceToBool for all branch conditions ==========
func (e *LLVMEmitter) emitIf(s *ir.IfStmt) {
	condType := e.inferExprType(s.Condition)
	condVal := e.emitExpr(s.Condition, condType)
	condVal = e.coerceToBool(condVal, condType) // FIX: guaranteed i1

	thenLabel := e.nextLabel("if.then")
	hasElseIfs := len(s.ElseIfs) > 0
	hasElse := s.ElseBody != nil
	endLabel := e.nextLabel("if.end")

	nextLabel := endLabel
	if hasElseIfs {
		nextLabel = e.nextLabel("if.elseif.cond")
	} else if hasElse {
		nextLabel = e.nextLabel("if.else")
	}

	e.writelnIndent(fmt.Sprintf("br i1 %s, label %%%s, label %%%s", condVal, thenLabel, nextLabel))

	// Then block
	e.writeln(fmt.Sprintf("%s:", thenLabel))
	for _, stmt := range s.Body {
		e.emitStmt(stmt)
	}
	e.writelnIndent(fmt.Sprintf("br label %%%s", endLabel))

	// Else If blocks
	for i, elif := range s.ElseIfs {
		e.writeln(fmt.Sprintf("%s:", nextLabel))
		// FIX: elseif conditions also go through coerceToBool
		elifCondType := e.inferExprType(elif.Condition)
		elifCondVal := e.emitExpr(elif.Condition, elifCondType)
		elifCondVal = e.coerceToBool(elifCondVal, elifCondType)

		elifThenLabel := e.nextLabel("if.elseif.then")

		if i < len(s.ElseIfs)-1 {
			nextLabel = e.nextLabel("if.elseif.cond")
		} else if hasElse {
			nextLabel = e.nextLabel("if.else")
		} else {
			nextLabel = endLabel
		}

		e.writelnIndent(fmt.Sprintf("br i1 %s, label %%%s, label %%%s", elifCondVal, elifThenLabel, nextLabel))

		// ElseIf Then block
		e.writeln(fmt.Sprintf("%s:", elifThenLabel))
		for _, stmt := range elif.Body {
			e.emitStmt(stmt)
		}
		e.writelnIndent(fmt.Sprintf("br label %%%s", endLabel))
	}

	// Else block
	if hasElse {
		e.writeln(fmt.Sprintf("%s:", nextLabel))
		for _, stmt := range s.ElseBody {
			e.emitStmt(stmt)
		}
		e.writelnIndent(fmt.Sprintf("br label %%%s", endLabel))
	}

	// End
	e.writeln(fmt.Sprintf("%s:", endLabel))
}

// ========== FIX: emitFor — uses coerceToBool for loop condition ==========
func (e *LLVMEmitter) emitFor(s *ir.ForStmt) {
	condLabel := e.nextLabel("for.cond")
	bodyLabel := e.nextLabel("for.body")
	updateLabel := e.nextLabel("for.update")
	endLabel := e.nextLabel("for.end")

	// Init
	if s.Init != nil {
		e.emitStmt(s.Init)
	}
	e.writelnIndent(fmt.Sprintf("br label %%%s", condLabel))

	// Condition
	e.writeln(fmt.Sprintf("%s:", condLabel))
	if s.Cond != nil {
		// FIX: for loop conditions also go through coerceToBool
		forCondType := e.inferExprType(s.Cond)
		condVal := e.emitExpr(s.Cond, forCondType)
		condVal = e.coerceToBool(condVal, forCondType)
		e.writelnIndent(fmt.Sprintf("br i1 %s, label %%%s, label %%%s", condVal, bodyLabel, endLabel))
	} else {
		e.writelnIndent(fmt.Sprintf("br label %%%s", bodyLabel))
	}

	// Body
	e.writeln(fmt.Sprintf("%s:", bodyLabel))
	// FIX: CPU Preemption checkpoint inside for loop body
	e.writelnIndent("call void @wolf_thread_yield()")
	e.inLoopDepth++
	for _, stmt := range s.Body {
		e.emitStmt(stmt)
	}
	e.inLoopDepth--
	e.writelnIndent(fmt.Sprintf("br label %%%s", updateLabel))

	// Update
	e.writeln(fmt.Sprintf("%s:", updateLabel))
	if s.Update != nil {
		e.emitStmt(s.Update)
	}
	e.writelnIndent(fmt.Sprintf("br label %%%s", condLabel))

	// End
	e.writeln(fmt.Sprintf("%s:", endLabel))
}

func (e *LLVMEmitter) emitRange(s *ir.RangeStmt) {
	arrVal := e.emitExpr(s.Iterable, "ptr")

	// Get length
	lenReg := e.nextLocal()
	e.writelnIndent(fmt.Sprintf("%s = call i64 @wolf_array_length(ptr %s)", lenReg, arrVal))

	// Loop counter setup
	idxPtr := e.nextLocal()
	e.writelnIndent(fmt.Sprintf("%s = alloca i64", idxPtr))
	e.writelnIndent(fmt.Sprintf("store i64 0, ptr %s", idxPtr))

	condLabel := e.nextLabel("range.cond")
	bodyLabel := e.nextLabel("range.body")
	endLabel := e.nextLabel("range.end")

	e.writelnIndent(fmt.Sprintf("br label %%%s", condLabel))
	e.writeln(fmt.Sprintf("%s:", condLabel))

	idxVal := e.nextLocal()
	e.writelnIndent(fmt.Sprintf("%s = load i64, ptr %s", idxVal, idxPtr))

	cmpReg := e.nextLocal()
	e.writelnIndent(fmt.Sprintf("%s = icmp slt i64 %s, %s", cmpReg, idxVal, lenReg))
	e.writelnIndent(fmt.Sprintf("br i1 %s, label %%%s, label %%%s", cmpReg, bodyLabel, endLabel))

	e.writeln(fmt.Sprintf("%s:", bodyLabel))
	// FIX: CPU Preemption checkpoint inside range loop body
	e.writelnIndent("call void @wolf_thread_yield()")

	// Assign value
	if s.Value != "" && s.Value != "_" {
		valReg := e.nextLocal()
		e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_array_get(ptr %s, i64 %s)", valReg, arrVal, idxVal))
		e.writelnIndent(fmt.Sprintf("store ptr %s, ptr %%%s", valReg, s.Value))
	}

	// Assign key
	if s.Key != "" && s.Key != "_" {
		e.writelnIndent(fmt.Sprintf("store i64 %s, ptr %%%s", idxVal, s.Key))
	}

	e.inLoopDepth++
	for _, stmt := range s.Body {
		e.emitStmt(stmt)
	}
	e.inLoopDepth--

	// Update loop counter
	nextIdx := e.nextLocal()
	e.writelnIndent(fmt.Sprintf("%s = add i64 %s, 1", nextIdx, idxVal))
	e.writelnIndent(fmt.Sprintf("store i64 %s, ptr %s", nextIdx, idxPtr))
	e.writelnIndent(fmt.Sprintf("br label %%%s", condLabel))

	e.writeln(fmt.Sprintf("%s:", endLabel))
}

func (e *LLVMEmitter) emitSwitch(s *ir.SwitchStmt) {
	subjType := e.inferExprType(s.Subject)
	if subjType == "" {
		subjType = "i64"
	}
	subjVal := e.emitExpr(s.Subject, subjType)
	endLabel := e.nextLabel("match.end")

	var nextCondLabel string
	if len(s.Cases) > 0 {
		nextCondLabel = e.nextLabel("match.case.cond")
		e.writelnIndent(fmt.Sprintf("br label %%%s", nextCondLabel))
	} else if len(s.Default) > 0 {
		nextCondLabel = e.nextLabel("match.default")
		e.writelnIndent(fmt.Sprintf("br label %%%s", nextCondLabel))
	} else {
		e.writelnIndent(fmt.Sprintf("br label %%%s", endLabel))
		e.writeln(fmt.Sprintf("%s:", endLabel))
		return
	}

	for i, c := range s.Cases {
		e.writeln(fmt.Sprintf("%s:", nextCondLabel))

		caseVal := e.emitExpr(c.Value, subjType)
		cmpReg := e.nextLocal()

		// Note: Using integer/pointer naive equality for now. Strings would need strcmp.
		e.writelnIndent(fmt.Sprintf("%s = icmp eq %s %s, %s", cmpReg, subjType, subjVal, caseVal))

		caseBodyLabel := e.nextLabel("match.case.body")

		if i < len(s.Cases)-1 {
			nextCondLabel = e.nextLabel("match.case.cond")
		} else if len(s.Default) > 0 {
			nextCondLabel = e.nextLabel("match.default")
		} else {
			nextCondLabel = endLabel
		}

		e.writelnIndent(fmt.Sprintf("br i1 %s, label %%%s, label %%%s", cmpReg, caseBodyLabel, nextCondLabel))

		e.writeln(fmt.Sprintf("%s:", caseBodyLabel))
		for _, stmt := range c.Body {
			e.emitStmt(stmt)
		}
		e.writelnIndent(fmt.Sprintf("br label %%%s", endLabel))
	}

	if len(s.Default) > 0 {
		e.writeln(fmt.Sprintf("%s:", nextCondLabel))
		for _, stmt := range s.Default {
			e.emitStmt(stmt)
		}
		e.writelnIndent(fmt.Sprintf("br label %%%s", endLabel))
	}

	e.writeln(fmt.Sprintf("%s:", endLabel))
}

// ========== Expression Emission ==========

// emitExpr emits LLVM IR for an expression and returns the register/value name.
func (e *LLVMEmitter) emitExpr(expr ir.Expr, expectedType string) string {
	switch ex := expr.(type) {
	case *ir.IntLit:
		return ex.Value
	case *ir.FloatLit:
		return ex.Value
	case *ir.BoolLit:
		if ex.Value {
			return "1"
		}
		return "0"
	case *ir.NilLit:
		return "null"
	case *ir.StringLit:
		label := e.addStringConst(ex.Value)
		reg := e.nextLocal()
		byteLen := len(ex.Value) + 1
		e.writelnIndent(fmt.Sprintf("%s = getelementptr [%d x i8], ptr %s, i64 0, i64 0", reg, byteLen, label))
		return reg
	case *ir.SafeBlockExpr:
		resAlloc := e.nextLocal()
		typ := expectedType
		if typ == "" {
			typ = "ptr"
		}
		e.writelnIndent(fmt.Sprintf("%s = alloca %s", resAlloc, typ))

		e.writelnIndent("call void @wolf_clear_error()")

		catchLabel := e.nextLabel("safe_catch")
		doneLabel := e.nextLabel("safe_done")
		safeStartLabel := e.nextLabel("safe_start")

		e.writelnIndent(fmt.Sprintf("br label %%%s", safeStartLabel))
		e.writeln("")
		e.writeln(fmt.Sprintf("%s:", safeStartLabel))

		e.errHandlerStack = append(e.errHandlerStack, catchLabel)

		val := e.emitExpr(ex.Expr, typ)
		e.writelnIndent(fmt.Sprintf("store %s %s, ptr %s", typ, val, resAlloc))

		e.errHandlerStack = e.errHandlerStack[:len(e.errHandlerStack)-1]
		e.writelnIndent(fmt.Sprintf("br label %%%s", doneLabel))

		// Catch block
		e.writeln("")
		e.writeln(fmt.Sprintf("%s:", catchLabel))
		e.indent++
		// The error value is returned as "false".
		var falseVal string
		if typ == "ptr" {
			falseLabel := e.addStringConst("false")
			falseVal = e.nextLocal()
			// length of "false" is 5, plus null terminator = 6
			e.writelnIndent(fmt.Sprintf("%s = getelementptr [6 x i8], ptr %s, i64 0, i64 0", falseVal, falseLabel))
		} else if typ == "i1" || typ == "i32" || typ == "i64" {
			falseVal = "0"
		} else if typ == "double" {
			falseVal = "0.0"
		} else {
			falseVal = "null"
		}

		e.writelnIndent(fmt.Sprintf("store %s %s, ptr %s", typ, falseVal, resAlloc))
		e.writelnIndent(fmt.Sprintf("br label %%%s", doneLabel))
		e.indent--

		e.writeln("")
		e.writeln(fmt.Sprintf("%s:", doneLabel))

		resLoad := e.nextLocal()
		e.writelnIndent(fmt.Sprintf("%s = load %s, ptr %s", resLoad, typ, resAlloc))

		return resLoad

	case *ir.Ident:
		// Check if it's a known function (function pointer)
		if fnSig, isFunc := e.funcSigs[ex.Name]; isFunc {
			fullFuncName := ex.Name
			if !strings.HasPrefix(fullFuncName, "wolf_") {
				fullFuncName = "wolf_" + fullFuncName
			}
			wrapperName := "__wrapper_" + fullFuncName
			if !e.funcWrappers[wrapperName] {
				e.funcWrappers[wrapperName] = true

				var paramParts []string
				paramParts = append(paramParts, "ptr %__env_ignored")
				var argsStr []string
				for i, p := range fnSig.Params {
					llType := e.wolfTypeToLLVM(p.Type)
					if llType == "" {
						llType = "ptr"
					}
					paramParts = append(paramParts, fmt.Sprintf("%s %%arg%d", llType, i))
					argsStr = append(argsStr, fmt.Sprintf("%s %%arg%d", llType, i))
				}

				retType := "ptr"
				if len(fnSig.ReturnTypes) > 0 {
					retType = e.wolfTypeToLLVM(fnSig.ReturnTypes[0])
				}
				if retType == "" {
					retType = "ptr"
				}

				e.closureDefs.WriteString(fmt.Sprintf("\ndefine ptr @%s(%s) {\nentry:\n", wrapperName, strings.Join(paramParts, ", ")))
				if retType == "void" {
					e.closureDefs.WriteString(fmt.Sprintf("  call void @%s(%s)\n", fullFuncName, strings.Join(argsStr, ", ")))
					e.closureDefs.WriteString("  ret ptr null\n")
				} else {
					e.closureDefs.WriteString(fmt.Sprintf("  %%res = call %s @%s(%s)\n", retType, fullFuncName, strings.Join(argsStr, ", ")))
					// If returning primitive, LLVM requires us to box it so the wrapper returns ptr!
					if retType == "i64" {
						e.closureDefs.WriteString("  %box = inttoptr i64 %res to ptr\n  ret ptr %box\n")
					} else if retType == "double" {
						e.closureDefs.WriteString("  %bcast = bitcast double %res to i64\n  %box = inttoptr i64 %bcast to ptr\n  ret ptr %box\n")
					} else if retType == "i1" {
						e.closureDefs.WriteString("  %zxt = zext i1 %res to i64\n  %box = inttoptr i64 %zxt to ptr\n  ret ptr %box\n")
					} else {
						e.closureDefs.WriteString("  ret ptr %res\n")
					}
				}
				e.closureDefs.WriteString("}\n")
			}
			reg := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_closure_create(ptr @%s, i64 0)", reg, wrapperName))
			return reg
		}

		loadType := "ptr"
		if t, ok := e.varTypes[ex.Name]; ok {
			loadType = t
		}
		reg := e.nextLocal()
		e.writelnIndent(fmt.Sprintf("%s = load %s, ptr %%%s", reg, loadType, ex.Name))
		return reg
	case *ir.FieldAccess:
		objVal := e.emitExpr(ex.Object, "ptr")
		keyLabel := e.addStringConst(ex.Field)
		keyReg := e.nextLocal()
		byteLen := len(ex.Field) + 1
		e.writelnIndent(fmt.Sprintf("%s = getelementptr [%d x i8], ptr %s, i64 0, i64 0", keyReg, byteLen, keyLabel))
		reg := e.nextLocal()
		e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_map_get(ptr %s, ptr %s)", reg, objVal, keyReg))
		return reg
	case *ir.BinaryExpr:
		return e.emitBinaryExpr(ex, expectedType)
	case *ir.UnaryExpr:
		return e.emitUnaryExpr(ex)
	case *ir.CallExpr:
		return e.emitCallExpr(ex)
	case *ir.MethodCallExpr:
		return e.emitMethodCall(ex)
	case *ir.StaticCall:
		return e.emitStaticCall(ex)
	case *ir.FmtSprintf:
		return e.emitFmtSprintf(ex)
	case *ir.StringConcat:
		return e.emitStringConcat(ex)
	case *ir.ErrorNew:
		msgVal := e.emitExpr(ex.Message, "ptr")
		e.writelnIndent(fmt.Sprintf("call void @wolf_throw(ptr %s)", msgVal))
		e.checkErrorPropagate()
		return "null" // return a valid string that isn't used due to branch
	case *ir.PostfixExpr:
		return e.emitPostfix(ex)
	case *ir.IndexExpr:
		return e.emitIndexExpr(ex)
	case *ir.SliceLit:
		return e.emitSliceLit(ex)
	case *ir.MapLit:
		return e.emitMapLit(ex)
	case *ir.FuncLit:
		return e.emitFuncLit(ex)
	default:
		e.writelnIndent(fmt.Sprintf("; TODO: unhandled expr type %T", expr))
		return "null"
	}
}

func (e *LLVMEmitter) emitIndexExpr(ex *ir.IndexExpr) string {
	objVal := e.emitExpr(ex.Object, "ptr")
	idxType := e.inferExprType(ex.Index)
	idxVal := e.emitExpr(ex.Index, idxType)
	reg := e.nextLocal()

	if idxType == "i64" {
		e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_array_get(ptr %s, i64 %s)", reg, objVal, idxVal))
	} else {
		// Default to map_get if the index parameter is not a pure integer
		if idxType != "ptr" {
			stringPtr := e.emitArgAsString(ex.Index)
			idxVal = stringPtr
		}
		e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_map_get(ptr %s, ptr %s)", reg, objVal, idxVal))
	}
	return reg
}

func (e *LLVMEmitter) emitSliceLit(ex *ir.SliceLit) string {
	arrReg := e.nextLocal()
	e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_array_create()", arrReg))
	for _, elem := range ex.Elements {
		elemType := e.inferExprType(elem)
		switch elemType {
		case "i64":
			intVal := e.emitExpr(elem, "i64")
			reg := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_val_int(i64 %s)", reg, intVal))
			e.writelnIndent(fmt.Sprintf("call void @wolf_array_push(ptr %s, ptr %s)", arrReg, reg))
		case "double":
			floatVal := e.emitExpr(elem, "double")
			reg := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_val_float(double %s)", reg, floatVal))
			e.writelnIndent(fmt.Sprintf("call void @wolf_array_push(ptr %s, ptr %s)", arrReg, reg))
		case "i1":
			boolVal := e.emitExpr(elem, "i1")
			reg := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_val_bool(i1 %s)", reg, boolVal))
			e.writelnIndent(fmt.Sprintf("call void @wolf_array_push(ptr %s, ptr %s)", arrReg, reg))
		default:
			elemVal := e.emitArgAsString(elem)
			e.writelnIndent(fmt.Sprintf("call void @wolf_array_push(ptr %s, ptr %s)", arrReg, elemVal))
		}
	}
	return arrReg
}

func (e *LLVMEmitter) emitMapLit(ex *ir.MapLit) string {
	mapReg := e.nextLocal()
	e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_map_create()", mapReg))
	for i := range ex.Keys {
		keyVal := e.emitArgAsString(ex.Keys[i])
		valType := e.inferExprType(ex.Values[i])
		switch valType {
		case "i64":
			intVal := e.emitExpr(ex.Values[i], "i64")
			e.writelnIndent(fmt.Sprintf("call void @wolf_map_set_int(ptr %s, ptr %s, i64 %s)", mapReg, keyVal, intVal))
		case "double":
			floatVal := e.emitExpr(ex.Values[i], "double")
			e.writelnIndent(fmt.Sprintf("call void @wolf_map_set_float(ptr %s, ptr %s, double %s)", mapReg, keyVal, floatVal))
		case "i1":
			boolVal := e.emitExpr(ex.Values[i], "i1")
			e.writelnIndent(fmt.Sprintf("call void @wolf_map_set_bool(ptr %s, ptr %s, i1 %s)", mapReg, keyVal, boolVal))
		default:
			rawType := e.inferExprType(ex.Values[i])
			if rawType == "ptr" {
				// Check if it's a slice/array literal — needs wrapping in wolf_value_t
				if _, isSlice := ex.Values[i].(*ir.SliceLit); isSlice {
					arrVal := e.emitExpr(ex.Values[i], "ptr")
					wrappedReg := e.nextLocal()
					e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_val_array(ptr %s)", wrappedReg, arrVal))
					e.writelnIndent(fmt.Sprintf("call void @wolf_map_set(ptr %s, ptr %s, ptr %s)", mapReg, keyVal, wrappedReg))
				} else {
					valVal := e.emitArgAsString(ex.Values[i])
					e.writelnIndent(fmt.Sprintf("call void @wolf_map_set(ptr %s, ptr %s, ptr %s)", mapReg, keyVal, valVal))
				}
			} else {
				valVal := e.emitArgAsString(ex.Values[i])
				e.writelnIndent(fmt.Sprintf("call void @wolf_map_set(ptr %s, ptr %s, ptr %s)", mapReg, keyVal, valVal))
			}
		}
	}
	return mapReg
}

func (e *LLVMEmitter) emitBinaryExpr(ex *ir.BinaryExpr, expectedType string) string {
	leftType := e.inferExprType(ex.Left)
	rightType := e.inferExprType(ex.Right)

	if ex.Op == "+" && (leftType == "ptr" || rightType == "ptr") {
		// If the other operand is explicitly numeric (i64 or double), we should do math, not string concat
		if leftType == "i64" || rightType == "i64" {
			left := e.emitExpr(ex.Left, leftType)
			right := e.emitExpr(ex.Right, rightType)

			leftI := e.nextLocal()
			rightI := e.nextLocal()
			if leftType == "ptr" {
				e.writelnIndent(fmt.Sprintf("%s = call i64 @wolf_intval(ptr %s)", leftI, left))
			} else {
				leftI = left
			}
			if rightType == "ptr" {
				e.writelnIndent(fmt.Sprintf("%s = call i64 @wolf_intval(ptr %s)", rightI, right))
			} else {
				rightI = right
			}
			reg := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = add i64 %s, %s", reg, leftI, rightI))
			e.emittedTypes[reg] = "i64"
			return reg
		}

		leftVal := e.emitArgAsString(ex.Left)
		rightVal := e.emitArgAsString(ex.Right)
		reg := e.nextLocal()
		e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_string_concat(ptr %s, ptr %s)", reg, leftVal, rightVal))
		e.emittedTypes[reg] = "ptr"
		return reg
	}

	commonType := "i64"
	if ex.Op == "&&" || ex.Op == "||" {
		commonType = "i1"
	} else if leftType == "double" || rightType == "double" {
		commonType = "double"
	} else if leftType == "ptr" || rightType == "ptr" {
		// If one side is actually an integer or bool, use i64 comparison not ptr/strcmp
		if leftType == "i64" || rightType == "i64" || leftType == "i1" || rightType == "i1" {
			commonType = "i64"
		} else {
			commonType = "ptr"
		}
	}

	left := e.emitExpr(ex.Left, commonType)
	right := e.emitExpr(ex.Right, commonType)
	reg := e.nextLocal()

	// Coerce i1 values to ptr when commonType is ptr
	// (e.g. wolf_password_verify returns i1 but is used in == / != string comparison)
	if commonType == "ptr" {
		if actual, ok := e.emittedTypes[left]; ok && actual == "i1" {
			casted := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_bool_to_string(i1 %s)", casted, left))
			left = casted
		}
		if actual, ok := e.emittedTypes[right]; ok && actual == "i1" {
			casted := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_bool_to_string(i1 %s)", casted, right))
			right = casted
		}
	}

	// Perform explicit casts if types don't match the required commonType
	if commonType == "i1" {
		if leftType == "ptr" {
			casted := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = call i1 @wolf_boolval(ptr %s)", casted, left))
			left = casted
		} else if leftType == "i64" {
			casted := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = icmp ne i64 %s, 0", casted, left))
			left = casted
		}

		if rightType == "ptr" {
			casted := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = call i1 @wolf_boolval(ptr %s)", casted, right))
			right = casted
		} else if rightType == "i64" {
			casted := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = icmp ne i64 %s, 0", casted, right))
			right = casted
		}
	}

	if commonType == "i64" {
		if leftType == "ptr" {
			casted := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = call i64 @wolf_intval(ptr %s)", casted, left))
			left = casted
		} else if leftType == "i1" {
			if _, isBoolLit := ex.Left.(*ir.BoolLit); !isBoolLit {
				casted := e.nextLocal()
				e.writelnIndent(fmt.Sprintf("%s = zext i1 %s to i64", casted, left))
				left = casted
			}
		}

		if rightType == "ptr" {
			casted := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = call i64 @wolf_intval(ptr %s)", casted, right))
			right = casted
		} else if rightType == "i1" {
			if _, isBoolLit := ex.Right.(*ir.BoolLit); !isBoolLit {
				casted := e.nextLocal()
				e.writelnIndent(fmt.Sprintf("%s = zext i1 %s to i64", casted, right))
				right = casted
			}
		}
	}

	if commonType == "double" {
		switch ex.Op {
		case "+":
			e.writelnIndent(fmt.Sprintf("%s = fadd double %s, %s", reg, left, right))
		case "-":
			e.writelnIndent(fmt.Sprintf("%s = fsub double %s, %s", reg, left, right))
		case "*":
			e.writelnIndent(fmt.Sprintf("%s = fmul double %s, %s", reg, left, right))
		case "/":
			e.writelnIndent(fmt.Sprintf("%s = fdiv double %s, %s", reg, left, right))
		case "%":
			e.writelnIndent(fmt.Sprintf("%s = frem double %s, %s", reg, left, right))
		case "==":
			e.writelnIndent(fmt.Sprintf("%s = fcmp oeq double %s, %s", reg, left, right))
			e.emittedTypes[reg] = "i1"
		case "!=":
			e.writelnIndent(fmt.Sprintf("%s = fcmp one double %s, %s", reg, left, right))
			e.emittedTypes[reg] = "i1"
		case "<":
			e.writelnIndent(fmt.Sprintf("%s = fcmp olt double %s, %s", reg, left, right))
			e.emittedTypes[reg] = "i1"
		case ">":
			e.writelnIndent(fmt.Sprintf("%s = fcmp ogt double %s, %s", reg, left, right))
			e.emittedTypes[reg] = "i1"
		case "<=":
			e.writelnIndent(fmt.Sprintf("%s = fcmp ole double %s, %s", reg, left, right))
			e.emittedTypes[reg] = "i1"
		case ">=":
			e.writelnIndent(fmt.Sprintf("%s = fcmp oge double %s, %s", reg, left, right))
			e.emittedTypes[reg] = "i1"
		default:
			e.writelnIndent(fmt.Sprintf("; unknown binary op for double: %s", ex.Op))
			return "0.0"
		}
	} else if commonType == "ptr" {
		switch ex.Op {
		case "==":
			if left == "null" || right == "null" {
				e.writelnIndent(fmt.Sprintf("%s = icmp eq ptr %s, %s", reg, left, right))
			} else {
				cmpReg := e.nextLocal()
				e.writelnIndent(fmt.Sprintf("%s = call i64 @wolf_strcmp(ptr %s, ptr %s)", cmpReg, left, right))
				e.writelnIndent(fmt.Sprintf("%s = icmp eq i64 %s, 0", reg, cmpReg))
			}
			e.emittedTypes[reg] = "i1"
		case "!=":
			if left == "null" || right == "null" {
				e.writelnIndent(fmt.Sprintf("%s = icmp ne ptr %s, %s", reg, left, right))
			} else {
				cmpReg := e.nextLocal()
				e.writelnIndent(fmt.Sprintf("%s = call i64 @wolf_strcmp(ptr %s, ptr %s)", cmpReg, left, right))
				e.writelnIndent(fmt.Sprintf("%s = icmp ne i64 %s, 0", reg, cmpReg))
			}
			e.emittedTypes[reg] = "i1"
		default:
			// For numeric comparisons and math on ptr, coerce both sides to i64 via wolf_intval
			if ex.Op == ">" || ex.Op == "<" || ex.Op == ">=" || ex.Op == "<=" || ex.Op == "-" || ex.Op == "*" || ex.Op == "/" || ex.Op == "%" {
				leftI := e.nextLocal()
				rightI := e.nextLocal()
				e.writelnIndent(fmt.Sprintf("%s = call i64 @wolf_intval(ptr %s)", leftI, left))
				e.writelnIndent(fmt.Sprintf("%s = call i64 @wolf_intval(ptr %s)", rightI, right))
				switch ex.Op {
				case ">":
					e.writelnIndent(fmt.Sprintf("%s = icmp sgt i64 %s, %s", reg, leftI, rightI))
					e.emittedTypes[reg] = "i1"
				case "<":
					e.writelnIndent(fmt.Sprintf("%s = icmp slt i64 %s, %s", reg, leftI, rightI))
					e.emittedTypes[reg] = "i1"
				case ">=":
					e.writelnIndent(fmt.Sprintf("%s = icmp sge i64 %s, %s", reg, leftI, rightI))
					e.emittedTypes[reg] = "i1"
				case "<=":
					e.writelnIndent(fmt.Sprintf("%s = icmp sle i64 %s, %s", reg, leftI, rightI))
					e.emittedTypes[reg] = "i1"
				case "-":
					e.writelnIndent(fmt.Sprintf("%s = sub i64 %s, %s", reg, leftI, rightI))
				case "*":
					e.writelnIndent(fmt.Sprintf("%s = mul i64 %s, %s", reg, leftI, rightI))
				case "/":
					e.writelnIndent(fmt.Sprintf("%s = sdiv i64 %s, %s", reg, leftI, rightI))
				case "%":
					e.writelnIndent(fmt.Sprintf("%s = srem i64 %s, %s", reg, leftI, rightI))
				}
			} else {
				e.writelnIndent(fmt.Sprintf("; unknown binary op for ptr: %s", ex.Op))
				return "null"
			}
		}
	} else if commonType == "i1" {
		switch ex.Op {
		case "&&":
			e.writelnIndent(fmt.Sprintf("%s = and i1 %s, %s", reg, left, right))
			e.emittedTypes[reg] = "i1"
		case "||":
			e.writelnIndent(fmt.Sprintf("%s = or i1 %s, %s", reg, left, right))
			e.emittedTypes[reg] = "i1"
		case "==":
			e.writelnIndent(fmt.Sprintf("%s = icmp eq i1 %s, %s", reg, left, right))
			e.emittedTypes[reg] = "i1"
		case "!=":
			e.writelnIndent(fmt.Sprintf("%s = icmp ne i1 %s, %s", reg, left, right))
			e.emittedTypes[reg] = "i1"
		default:
			e.writelnIndent(fmt.Sprintf("; unknown binary op for i1: %s", ex.Op))
			return "0"
		}
	} else {
		// commonType == "i64"
		switch ex.Op {
		case "+":
			e.writelnIndent(fmt.Sprintf("%s = add i64 %s, %s", reg, left, right))
		case "-":
			e.writelnIndent(fmt.Sprintf("%s = sub i64 %s, %s", reg, left, right))
		case "*":
			e.writelnIndent(fmt.Sprintf("%s = mul i64 %s, %s", reg, left, right))
		case "/":
			e.writelnIndent(fmt.Sprintf("%s = sdiv i64 %s, %s", reg, left, right))
		case "%":
			e.writelnIndent(fmt.Sprintf("%s = srem i64 %s, %s", reg, left, right))
		case "==":
			e.writelnIndent(fmt.Sprintf("%s = icmp eq i64 %s, %s", reg, left, right))
			e.emittedTypes[reg] = "i1"
		case "!=":
			e.writelnIndent(fmt.Sprintf("%s = icmp ne i64 %s, %s", reg, left, right))
			e.emittedTypes[reg] = "i1"
		case "<":
			e.writelnIndent(fmt.Sprintf("%s = icmp slt i64 %s, %s", reg, left, right))
			e.emittedTypes[reg] = "i1"
		case ">":
			e.writelnIndent(fmt.Sprintf("%s = icmp sgt i64 %s, %s", reg, left, right))
			e.emittedTypes[reg] = "i1"
		case "<=":
			e.writelnIndent(fmt.Sprintf("%s = icmp sle i64 %s, %s", reg, left, right))
			e.emittedTypes[reg] = "i1"
		case ">=":
			e.writelnIndent(fmt.Sprintf("%s = icmp sge i64 %s, %s", reg, left, right))
			e.emittedTypes[reg] = "i1"
		default:
			e.writelnIndent(fmt.Sprintf("; unknown binary op for i64: %s", ex.Op))
			return "0"
		}
	}
	return reg
}

func (e *LLVMEmitter) emitUnaryExpr(ex *ir.UnaryExpr) string {
	opType := e.inferExprType(ex.Operand)
	operand := e.emitExpr(ex.Operand, opType)
	reg := e.nextLocal()

	switch ex.Op {
	case "!":
		boolReg := e.coerceToBool(operand, opType)
		e.writelnIndent(fmt.Sprintf("%s = xor i1 %s, 1", reg, boolReg))
	case "-":
		if opType == "double" {
			e.writelnIndent(fmt.Sprintf("%s = fsub double 0.0, %s", reg, operand))
		} else {
			e.writelnIndent(fmt.Sprintf("%s = sub i64 0, %s", reg, operand))
		}
	default:
		e.writelnIndent(fmt.Sprintf("; unknown unary op: %s", ex.Op))
		return "0"
	}
	return reg
}

func (e *LLVMEmitter) emitCallExpr(call *ir.CallExpr) string {
	// Check for built-in print
	if ident, ok := call.Callee.(*ir.Ident); ok {
		// Flag HTTP/Redis dependencies for AST auto-linking
		if ident.Name == "wolf_http_get" || ident.Name == "wolf_http_post" || strings.HasPrefix(ident.Name, "wolf_mailer_") {
			e.RequiresCurl = true
		}
		if strings.HasPrefix(ident.Name, "wolf_redis_") {
			e.RequiresRedis = true
		}

		switch ident.Name {
		case "fmt_Println", "fmt.Println", "wolf_print", "print", "println", "wolf_println":
			return e.emitPrintCall(call)
		}
	}

	// Check if this is an indirect call (variable holding a function pointer) or a complex expression callee
	isIndirect := false
	var indirectPtrReg string

	if ident, ok := call.Callee.(*ir.Ident); ok {
		// A local variable has priority and is an indirect call.
		if _, isVar := e.varTypes[ident.Name]; isVar {
			isIndirect = true
			indirectPtrReg = e.emitExpr(ident, "ptr")
		}
	} else {
		// Complex expression callee (e.g. $arr[0]())
		isIndirect = true
		indirectPtrReg = e.emitExpr(call.Callee, "ptr")
	}

	// Indirect calls: the callee is a wolf_closure_t*. Extract the real fn ptr,
	// then call it with (closure_ptr, args...) matching our wrapper signature.
	if isIndirect {
		fnReg := e.nextLocal()
		e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_closure_get_fn(ptr %s)", fnReg, indirectPtrReg))
		var args []string
		// First arg: the closure env struct itself
		args = append(args, fmt.Sprintf("ptr %s", indirectPtrReg))
		for _, arg := range call.Args {
			val := e.emitArgAsString(arg)
			args = append(args, fmt.Sprintf("ptr %s", val))
		}
		reg := e.nextLocal()
		e.writelnIndent(fmt.Sprintf("%s = call ptr %s(%s)", reg, fnReg, strings.Join(args, ", ")))
		e.checkErrorPropagate()
		e.emittedTypes[reg] = "ptr"
		return reg
	}

	var fnSig *ir.Function
	if ident, ok := call.Callee.(*ir.Ident); ok {
		fnSig = e.funcSigs[ident.Name]
	}

	var calleeName string
	if ident, ok := call.Callee.(*ir.Ident); ok {
		calleeName = ident.Name

		// Map global wolf functions to C runtime equivalents
		switch calleeName {
		case "wolf_http_serve":
			if e.IsCGI {
				calleeName = "wolf_cgi_serve"
				if len(call.Args) >= 2 {
					call.Args = call.Args[1:]
				}
			}
		case "say":
			calleeName = "wolf_say"
		case "show":
			calleeName = "wolf_show"
		case "inspect":
			calleeName = "wolf_inspect"
		case "time":
			calleeName = "wolf_time_now"
		case "date":
			calleeName = "wolf_time_date"
		case "strtotime":
			calleeName = "wolf_time_strtotime"
		case "sleep":
			calleeName = "wolf_system_sleep"
		case "exit":
			calleeName = "wolf_system_exit"
		case "die":
			calleeName = "wolf_system_die"
		case "argc":
			calleeName = "wolf_argc"
		case "argv":
			calleeName = "wolf_argv"
		case "env":
			calleeName = "wolf_env_get"
		case "session_begin":
			calleeName = "wolf_session_begin"
		case "session_set":
			calleeName = "wolf_session_set"
		case "session_get":
			calleeName = "wolf_session_get"
		case "session_end":
			calleeName = "wolf_session_end"
		case "publish":
			calleeName = "wolf_publish"
		case "subscribe":
			calleeName = "wolf_subscribe"
		case "define":
			calleeName = "wolf_define"
		case "defined":
			calleeName = "wolf_defined"
		case "define_get":
			calleeName = "wolf_define_get"
		case "number_format":
			calleeName = "wolf_number_format"

		// --- Database (Mock) ---
		case "db_connect":
			calleeName = "wolf_db_connect"
		case "db_prepare":
			calleeName = "wolf_db_prepare"
		case "db_bind":
			calleeName = "wolf_db_bind"
		case "db_execute":
			calleeName = "wolf_db_execute"
		case "db_fetch_all":
			calleeName = "wolf_db_fetch_all"
		case "db_fetch_one":
			calleeName = "wolf_db_fetch_one"
		case "db_row_count":
			calleeName = "wolf_db_row_count"
		case "db_last_insert_id":
			calleeName = "wolf_db_last_insert_id"
		case "db_close":
			calleeName = "wolf_db_close"
		case "db_begin_transaction":
			calleeName = "wolf_db_begin_transaction"
		case "db_commit":
			calleeName = "wolf_db_commit"
		case "db_rollback":
			calleeName = "wolf_db_rollback"

		// --- Math globals (both sin(x) and math.sin(x) work) ---
		case "sin":
			calleeName = "wolf_math_sin"
		case "cos":
			calleeName = "wolf_math_cos"
		case "tan":
			calleeName = "wolf_math_tan"
		case "asin":
			calleeName = "wolf_math_asin"
		case "acos":
			calleeName = "wolf_math_acos"
		case "atan":
			calleeName = "wolf_math_atan"
		case "atan2":
			calleeName = "wolf_math_atan2"
		case "sqrt":
			calleeName = "wolf_math_sqrt"
		case "pow":
			calleeName = "wolf_math_pow"
		case "log":
			calleeName = "wolf_math_log"
		case "log10":
			calleeName = "wolf_math_log10"
		case "exp":
			calleeName = "wolf_math_exp"
		case "round":
			calleeName = "wolf_math_round"
		case "ceil":
			calleeName = "wolf_math_ceil"
		case "floor":
			calleeName = "wolf_math_floor"
		case "abs":
			calleeName = "wolf_math_abs"
		case "fmod":
			calleeName = "wolf_math_fmod"
		case "pi":
			calleeName = "wolf_math_pi"
		case "min":
			calleeName = "wolf_math_min"
		case "max":
			calleeName = "wolf_math_max"
		case "rand":
			calleeName = "wolf_math_random"
		case "deg2rad":
			calleeName = "wolf_deg2rad"
		case "rad2deg":
			calleeName = "wolf_rad2deg"
		case "clamp":
			calleeName = "wolf_clamp"
		case "rand_float":
			calleeName = "wolf_rand_float"
		case "rand_secure":
			calleeName = "wolf_rand_secure"
		case "math_inf", "INF":
			calleeName = "wolf_math_inf"
		case "math_nan", "NAN":
			calleeName = "wolf_math_nan"
		case "is_nan":
			calleeName = "wolf_is_nan"
		case "is_inf":
			calleeName = "wolf_is_inf"
		case "is_finite":
			calleeName = "wolf_is_finite"
		case "log_base":
			calleeName = "wolf_math_log_base"
		case "hypot":
			calleeName = "wolf_math_hypot"

		// --- Strings ---
		case "strlen":
			calleeName = "wolf_strings_length"
		case "strtoupper":
			calleeName = "wolf_strtoupper"
		case "strtolower":
			calleeName = "wolf_strtolower"
		case "ucfirst":
			calleeName = "wolf_ucfirst"
		case "ucwords":
			calleeName = "wolf_ucwords"
		case "lcfirst":
			calleeName = "wolf_lcfirst"
		case "trim":
			calleeName = "wolf_trim"
		case "ltrim":
			calleeName = "wolf_ltrim"
		case "rtrim":
			calleeName = "wolf_rtrim"
		case "str_contains":
			calleeName = "wolf_str_contains"
		case "str_starts_with":
			calleeName = "wolf_str_starts_with"
		case "str_ends_with":
			calleeName = "wolf_str_ends_with"
		case "str_replace":
			calleeName = "wolf_str_replace"
		case "str_repeat":
			calleeName = "wolf_str_repeat"
		case "str_pad":
			calleeName = "wolf_str_pad"
		case "explode":
			calleeName = "wolf_explode"
		case "implode":
			calleeName = "wolf_implode"
		case "substr":
			calleeName = "wolf_substr"
		case "strpos":
			calleeName = "wolf_strpos"
		case "strrpos":
			calleeName = "wolf_strrpos"
		case "sprintf":
			calleeName = "wolf_sprintf"
		case "str_word_count":
			calleeName = "wolf_str_word_count"
		case "nl2br":
			calleeName = "wolf_nl2br"
		case "strip_tags":
			calleeName = "wolf_strip_tags"
		case "htmlspecialchars":
			calleeName = "wolf_htmlspecialchars"
		case "addslashes":
			calleeName = "wolf_addslashes"
		case "stripslashes":
			calleeName = "wolf_stripslashes"
		case "str_ireplace":
			calleeName = "wolf_str_ireplace"
		case "htmlspecialchars_decode":
			calleeName = "wolf_htmlspecialchars_decode"
		case "similar_text":
			calleeName = "wolf_similar_text"
		case "wordwrap":
			calleeName = "wolf_wordwrap"
		case "quoted_printable_encode":
			calleeName = "wolf_quoted_printable_encode"
		case "preg_match":
			calleeName = "wolf_preg_match"
		case "preg_match_captures":
			calleeName = "wolf_preg_match_captures"
		case "preg_match_all":
			calleeName = "wolf_preg_match_all"
		case "preg_replace":
			calleeName = "wolf_preg_replace"
		case "preg_split":
			calleeName = "wolf_preg_split"
		case "strcmp":
			calleeName = "wolf_strcmp"

		// --- Type Casting ---
		case "intval":
			calleeName = "wolf_intval"
		case "floatval":
			calleeName = "wolf_floatval"
		case "strval":
			calleeName = "wolf_strval"
		case "boolval":
			calleeName = "wolf_boolval"
		case "intdiv":
			calleeName = "wolf_intdiv"
		case "gettype":
			calleeName = "wolf_gettype"
		case "is_numeric":
			calleeName = "wolf_is_numeric"
		// STDLIB-09: Type inspection additions
		case "typeof":
			calleeName = "wolf_typeof"
		case "is_string":
			calleeName = "wolf_is_string"
		case "is_int":
			calleeName = "wolf_is_int"
		case "is_float":
			calleeName = "wolf_is_float"
		case "is_bool":
			calleeName = "wolf_is_bool"
		case "is_null":
			calleeName = "wolf_is_null"
		case "is_array":
			calleeName = "wolf_is_array"
		case "settype":
			calleeName = "wolf_settype"
		// STDLIB-10: Wolf-Specific Utilities
		case "money_format":
			calleeName = "wolf_money_format"
		case "money_add":
			calleeName = "wolf_money_add"
		case "money_subtract":
			calleeName = "wolf_money_subtract"
		case "money_multiply":
			calleeName = "wolf_money_multiply"
		case "money_divide":
			calleeName = "wolf_money_divide"
		case "money_percentage":
			calleeName = "wolf_money_percentage"
		case "pluralise", "pluralize":
			calleeName = "wolf_pluralise"
		case "phone_format":
			calleeName = "wolf_phone_format"
		case "log_debug":
			calleeName = "wolf_log_debug"
		case "retry_sleep":
			calleeName = "wolf_retry_sleep"

		// --- Encoding ---
		case "base64_encode":
			calleeName = "wolf_base64_encode"
		case "base64_decode":
			calleeName = "wolf_base64_decode"
		case "url_encode":
			calleeName = "wolf_url_encode"
		case "url_decode":
			calleeName = "wolf_url_decode"
		case "json_encode":
			calleeName = "wolf_json_encode"
		case "json_decode":
			calleeName = "wolf_json_decode"
		case "json_pretty":
			calleeName = "wolf_json_pretty"

		// --- Security ---
		case "md5":
			calleeName = "wolf_md5"
		case "sha256":
			calleeName = "wolf_sha256"
		case "password_hash":
			calleeName = "wolf_password_hash"
		case "password_verify":
			calleeName = "wolf_password_verify"
		case "uuid_v4":
			calleeName = "wolf_uuid_v4"
		case "rand_hex":
			calleeName = "wolf_rand_hex"

		// --- Output ---
		case "dump":
			calleeName = "wolf_dump"
		case "dd":
			calleeName = "wolf_dd"
		case "log_info":
			calleeName = "wolf_log_info"
		case "log_warning":
			calleeName = "wolf_log_warning"
		case "log_error":
			calleeName = "wolf_log_error"

		// --- Arrays ---
		case "count":
			calleeName = "wolf_count"
		case "in_array":
			calleeName = "wolf_in_array"
		case "array_search":
			calleeName = "wolf_array_search"
		case "array_push":
			calleeName = "wolf_array_push"
		case "array_pop":
			calleeName = "wolf_array_pop"
		case "array_shift":
			calleeName = "wolf_array_shift"
		case "array_unshift":
			calleeName = "wolf_array_unshift"
		case "array_reverse":
			calleeName = "wolf_array_reverse"
		case "array_unique":
			calleeName = "wolf_array_unique"
		case "array_merge":
			calleeName = "wolf_array_merge"
		case "array_slice":
			calleeName = "wolf_array_slice"
		case "sort":
			calleeName = "wolf_sort"
		case "rsort":
			calleeName = "wolf_rsort"
		case "array_sum":
			calleeName = "wolf_array_sum"
		case "array_keys":
			calleeName = "wolf_array_keys"
		case "array_values":
			calleeName = "wolf_array_values"
		case "array_diff":
			calleeName = "wolf_array_diff"
		case "array_intersect":
			calleeName = "wolf_array_intersect"
		case "array_flip":
			calleeName = "wolf_array_flip"
		case "range":
			calleeName = "wolf_range"
		case "array_fill":
			calleeName = "wolf_array_fill"
		case "array_combine":
			calleeName = "wolf_array_combine"
		case "array_chunk":
			calleeName = "wolf_array_chunk"
		case "array_column":
			calleeName = "wolf_array_column"
		case "array_product":
			calleeName = "wolf_array_product"
		case "array_diff_key":
			calleeName = "wolf_array_diff_key"
		case "array_splice":
			calleeName = "wolf_array_splice"
		case "array_pad":
			calleeName = "wolf_array_pad"
		case "array_count_values":
			calleeName = "wolf_array_count_values"
		case "array_rand":
			calleeName = "wolf_array_rand_one"
		case "array_mean":
			calleeName = "wolf_array_mean"
		case "array_median":
			calleeName = "wolf_array_median"
		case "array_mode":
			calleeName = "wolf_array_mode"
		case "array_variance":
			calleeName = "wolf_array_variance"
		case "array_std_dev":
			calleeName = "wolf_array_std_dev"
		case "array_percentile":
			calleeName = "wolf_array_percentile"

		// --- Phase 3: Date/Time ---
		case "time_ms":
			calleeName = "wolf_time_ms"
		case "time_ns":
			calleeName = "wolf_time_ns"
		case "mktime":
			calleeName = "wolf_mktime"
		case "date_diff":
			calleeName = "wolf_date_diff"
		case "date_format":
			calleeName = "wolf_date_format"
		case "day_of_week":
			calleeName = "wolf_day_of_week"
		case "days_in_month":
			calleeName = "wolf_days_in_month"
		case "is_leap_year":
			calleeName = "wolf_is_leap_year"
		case "date_create":
			calleeName = "wolf_date_create"
		case "date_add_days":
			calleeName = "wolf_date_add_days"
		case "date_add_months":
			calleeName = "wolf_date_add_months"
		case "date_diff_days":
			calleeName = "wolf_date_diff_days"
		case "date_is_past":
			calleeName = "wolf_date_is_past"
		case "date_is_future":
			calleeName = "wolf_date_is_future"
		case "date_to_iso":
			calleeName = "wolf_date_to_iso"

		// --- Phase 3: Validation ---
		case "is_email":
			calleeName = "wolf_is_email"
		case "is_url":
			calleeName = "wolf_is_url"
		case "is_phone":
			calleeName = "wolf_is_phone"
		case "is_uuid":
			calleeName = "wolf_is_uuid"
		case "is_json":
			calleeName = "wolf_is_json"
		case "is_ip":
			calleeName = "wolf_is_ip"
		case "is_alpha":
			calleeName = "wolf_is_alpha"
		case "is_alpha_num":
			calleeName = "wolf_is_alpha_num"

		// --- Phase 3: File System ---
		case "file_exists":
			calleeName = "wolf_file_exists"
		case "file_read":
			calleeName = "wolf_file_read"
		case "file_write":
			calleeName = "wolf_file_write"
		case "file_append":
			calleeName = "wolf_file_append"
		case "file_delete":
			calleeName = "wolf_file_delete"
		case "file_size":
			calleeName = "wolf_file_size"
		case "file_extension":
			calleeName = "wolf_file_extension"
		case "file_basename":
			calleeName = "wolf_file_basename"
		case "file_dirname":
			calleeName = "wolf_file_dirname"
		case "dir_exists":
			calleeName = "wolf_dir_exists"
		// STDLIB-07 additions
		case "file_copy":
			calleeName = "wolf_file_copy"
		case "file_move":
			calleeName = "wolf_file_move"
		case "dir_create":
			calleeName = "wolf_dir_create"
		case "path_join":
			calleeName = "wolf_path_join"
		case "scan_dir":
			calleeName = "wolf_scan_dir"
		case "file_list_dir":
			calleeName = "wolf_file_list_dir"
		case "sys_getenv":
			calleeName = "wolf_sys_getenv"
		case "os_exec":
			calleeName = "wolf_os_exec"

		// --- Phase 3: Utilities ---
		case "slug":
			calleeName = "wolf_slug"
		case "truncate":
			calleeName = "wolf_truncate"

		// --- STDLIB-08: Validation Rules Engine ---
		case "validate":
			calleeName = "wolf_validate"
		case "validator_passes", "passes":
			calleeName = "wolf_validator_passes"
		case "validator_errors", "errors":
			calleeName = "wolf_validator_errors"
		case "validator_validated", "validated":
			calleeName = "wolf_validator_validated"

		// --- DB-01: Query Builder ---
		case "builder":
			calleeName = "wolf_qb_create"
		case "qb_with":
			calleeName = "wolf_qb_with"
		case "qb_where":
			calleeName = "wolf_qb_where"
		case "qb_order_by":
			calleeName = "wolf_qb_order_by"
		case "qb_limit":
			calleeName = "wolf_qb_limit"
		case "qb_offset":
			calleeName = "wolf_qb_offset"
		case "qb_get":
			calleeName = "wolf_qb_get"
		case "qb_first":
			calleeName = "wolf_qb_first"
		case "qb_insert":
			calleeName = "wolf_qb_insert"
		case "qb_update":
			calleeName = "wolf_qb_update"
		case "qb_delete":
			calleeName = "wolf_qb_delete"
		case "qb_paginate":
			calleeName = "wolf_qb_paginate"

		// --- Redis ---
		case "redis_connect":
			calleeName = "wolf_redis_connect"
		case "redis_set":
			calleeName = "wolf_redis_set"
		case "redis_get":
			calleeName = "wolf_redis_get"
		case "redis_del":
			calleeName = "wolf_redis_del"
		case "redis_exists":
			calleeName = "wolf_redis_exists"
		case "redis_hset":
			calleeName = "wolf_redis_hset"
		case "redis_hget":
			calleeName = "wolf_redis_hget"
		case "redis_close":
			calleeName = "wolf_redis_close"

		// --- STDLIB-06: HTTP Client (outbound requests via libcurl) ---
		case "http_request":
			calleeName = "wolf_http_request"
		case "http_get":
			calleeName = "wolf_http_get"
		case "http_post":
			calleeName = "wolf_http_post"
		case "http_put":
			calleeName = "wolf_http_put"
		case "http_delete":
			calleeName = "wolf_http_delete"
		case "http_patch":
			calleeName = "wolf_http_patch"

		// --- Thread-Local Request Context ---
		case "wolf_get_request_body":
			calleeName = "wolf_get_request_body"
		case "wolf_get_request_header":
			calleeName = "wolf_get_request_header"
		case "wolf_get_request_method":
			calleeName = "wolf_get_request_method"
		case "wolf_get_request_path":
			calleeName = "wolf_get_request_path"
		case "wolf_http_req_query":
			calleeName = "wolf_http_req_query"
		case "wolf_http_res_header":
			calleeName = "wolf_http_res_header"
		case "wolf_http_res_status":
			calleeName = "wolf_http_res_status"
		case "http_response_code", "http_status":
			calleeName = "wolf_http_status"
		case "http_header":
			calleeName = "wolf_http_header"
		case "wolf_http_write_response":
			calleeName = "wolf_http_write_response"
		case "wolf_set_current_context":
			calleeName = "wolf_set_current_context"

		// --- Sanitization ---
		case "sanitize_string":
			calleeName = "wolf_sanitize_string"
		case "sanitize_email":
			calleeName = "wolf_sanitize_email"
		case "sanitize_url":
			calleeName = "wolf_sanitize_url"
		case "sanitize_int":
			calleeName = "wolf_sanitize_int"
		case "sanitize_float":
			calleeName = "wolf_sanitize_float"

		// --- Network Helpers & URL Parsing ---
		case "url_parse", "parse_url":
			calleeName = "wolf_url_parse"
		case "build_query":
			calleeName = "wolf_build_query"
		case "dns_lookup":
			calleeName = "wolf_dns_lookup"
		case "get_client_ip", "client_ip":
			calleeName = "wolf_get_client_ip"
		case "socket_create":
			calleeName = "wolf_socket_create"
		case "socket_connect":
			calleeName = "wolf_socket_connect"
		case "socket_send":
			calleeName = "wolf_socket_send"
		case "socket_recv":
			calleeName = "wolf_socket_recv"
		case "socket_close":
			calleeName = "wolf_socket_close"

		// --- JWT ---
		case "sha512":
			calleeName = "wolf_sha512"
		case "hash":
			calleeName = "wolf_hash"
		case "hash_hmac":
			calleeName = "wolf_hash_hmac"
		case "hash_equals":
			calleeName = "wolf_hash_equals"
		case "password_needs_rehash":
			calleeName = "wolf_password_needs_rehash"
		case "encrypt":
			calleeName = "wolf_encrypt"
		case "decrypt":
			calleeName = "wolf_decrypt"
		case "rand_bytes":
			calleeName = "wolf_rand_bytes"
		case "rand_token":
			calleeName = "wolf_rand_token"
		case "uuid_v7":
			calleeName = "wolf_uuid_v7"
		case "nanoid":
			calleeName = "wolf_nanoid"
		case "custom_id":
			calleeName = "wolf_custom_id"
		case "base64_url_encode":
			calleeName = "wolf_base64_url_encode"
		case "base64_url_decode":
			calleeName = "wolf_base64_url_decode"
		case "hex_encode":
			calleeName = "wolf_hex_encode"
		case "hex_decode":
			calleeName = "wolf_hex_decode"
		case "jwt_encode":
			calleeName = "wolf_jwt_encode"
		case "jwt_decode":
			calleeName = "wolf_jwt_decode"
		case "jwt_decode_unverified":
			calleeName = "wolf_jwt_decode_unverified"
		case "jwt_expired":
			calleeName = "wolf_jwt_expired"
		case "curve25519_keypair":
			calleeName = "wolf_curve25519_keypair"
		case "curve25519_shared":
			calleeName = "wolf_curve25519_shared"
		case "sign":
			calleeName = "wolf_sign"
		case "verify":
			calleeName = "wolf_verify"

		// --- Phoenix Channels (WebSockets) ---
		case "broadcast":
			calleeName = "wolf_ws_broadcast_to"
		case "broadcast_to_all":
			calleeName = "wolf_ws_broadcast"
		case "socket_join":
			calleeName = "wolf_ws_join"
		case "presence_track":
			calleeName = "wolf_presence_track"
		case "presence_list":
			calleeName = "wolf_presence_list"
		default:
			// Prefix all other Wolf-defined global functions
			if !strings.HasPrefix(calleeName, "wolf_") && !e.cgoFuncsMap[calleeName] {
				calleeName = "wolf_" + calleeName
			}
		}
	}

	// Re-lookup signature after mapping
	if fnSig == nil && calleeName != "" {
		fnSig = e.funcSigs[calleeName]
	}

	// Pad optional arguments for HTTP Client
	if calleeName == "wolf_http_get" || calleeName == "wolf_http_delete" {
		for len(call.Args) < 2 {
			call.Args = append(call.Args, &ir.NilLit{})
		}
	} else if calleeName == "wolf_http_post" || calleeName == "wolf_http_put" || calleeName == "wolf_http_patch" {
		for len(call.Args) < 3 {
			call.Args = append(call.Args, &ir.NilLit{})
		}
	} else if calleeName == "wolf_http_request" {
		for len(call.Args) < 4 {
			call.Args = append(call.Args, &ir.NilLit{})
		}
	}

	// ── Integer Unboxing: fast-path for integer-pure user functions ──────────
	// If this callee is a provably integer-pure Wolf function, we can call it
	// with raw i64 arguments and expect an i64 return — no wolf_val_int() boxes.
	origCalleeForUnbox := ""
	if ident, okI := call.Callee.(*ir.Ident); okI {
		origCalleeForUnbox = ident.Name
	}
	if e.intUnboxFuncs[origCalleeForUnbox] {
		// Emit each arg as i64
		unboxArgs := make([]string, len(call.Args))
		for i, arg := range call.Args {
			argType := e.inferExprType(arg)
			val := e.emitExpr(arg, argType)
			if argType == "ptr" {
				// Arg came in as ptr — unbox to i64
				casted := e.nextLocal()
				e.writelnIndent(fmt.Sprintf("%s = call i64 @wolf_intval(ptr %s)", casted, val))
				val = casted
			} else if argType == "i1" {
				casted := e.nextLocal()
				e.writelnIndent(fmt.Sprintf("%s = zext i1 %s to i64", casted, val))
				val = casted
			}
			unboxArgs[i] = fmt.Sprintf("i64 %s", val)
		}
		reg := e.nextLocal()
		e.writelnIndent(fmt.Sprintf("%s = call i64 @%s(%s)", reg, calleeName, strings.Join(unboxArgs, ", ")))
		e.emittedTypes[reg] = "i64"
		return reg
	}

	args := make([]string, len(call.Args))
	for i, arg := range call.Args {
		expectedType := "ptr"
		if fnSig != nil && i < len(fnSig.Params) {
			expectedType = e.wolfTypeToLLVM(fnSig.Params[i].Type)
		} else if fnSig == nil {
			switch calleeName {
			case "wolf_system_sleep", "wolf_system_exit":
				expectedType = "i64"
			case "wolf_time_date":
				if i == 0 {
					expectedType = "ptr"
				}
				if i == 1 {
					expectedType = "i64"
				}
			case "wolf_argv":
				expectedType = "i64"
			// wolf_ws_broadcast_to(room: ptr, message: ptr), wolf_presence_list(room: ptr)
			case "wolf_ws_broadcast", "wolf_ws_broadcast_to", "wolf_presence_list":
				expectedType = "ptr"
			// wolf_ws_join(req_id: i64, room: ptr), wolf_presence_track(req_id: i64, user_id: ptr)
			case "wolf_ws_join", "wolf_presence_track":
				if i == 0 {
					expectedType = "i64"
				} else {
					expectedType = "ptr"
				}
			// wolf_ws_on_message(handler: ptr), wolf_ws_on_close(handler: ptr) — single ptr function pointer
			case "wolf_ws_on_message", "wolf_ws_on_close":
				expectedType = "ptr"
			// wolf_ws_close(req_id: i64) — single i64 connection ID
			case "wolf_ws_close":
				expectedType = "i64"
			case "wolf_http_serve", "wolf_http_req_method", "wolf_http_req_path", "wolf_http_req_query", "wolf_http_req_header", "wolf_http_req_body", "wolf_http_res_header", "wolf_http_res_status", "wolf_http_res_write",
				"wolf_http_req_file", "wolf_http_req_file_count", "wolf_ws_send":
				if i == 0 {
					expectedType = "i64" // the request/response/ws ID or port is always i64
				} else if calleeName == "wolf_http_res_status" && i == 1 {
					expectedType = "i64" // status code
				} else {
					expectedType = "ptr"
				}
			case "wolf_redis_connect":
				if i == 1 {
					expectedType = "i64"
				} else {
					expectedType = "ptr"
				}
			case "wolf_socket_create", "wolf_socket_recv", "wolf_socket_close":
				expectedType = "i64"
			case "wolf_socket_connect":
				if i == 0 || i == 2 {
					expectedType = "i64"
				} else {
					expectedType = "ptr"
				}
			case "wolf_socket_send":
				if i == 0 {
					expectedType = "i64"
				} else {
					expectedType = "ptr"
				}
			case "wolf_redis_set":
				if i == 3 {
					expectedType = "i64"
				} else {
					expectedType = "ptr"
				}
			case "wolf_math_abs", "wolf_math_ceil", "wolf_math_floor",
				"wolf_math_sin", "wolf_math_cos", "wolf_math_tan",
				"wolf_math_asin", "wolf_math_acos", "wolf_math_atan",
				"wolf_math_sqrt", "wolf_math_log", "wolf_math_log10", "wolf_math_exp":
				expectedType = "double"
			case "wolf_math_max", "wolf_math_min", "wolf_math_atan2", "wolf_math_pow", "wolf_math_fmod":
				expectedType = "double"
			case "wolf_math_random":
				expectedType = "i64"
			case "wolf_range":
				expectedType = "i64"
			case "wolf_array_slice":
				if i == 0 {
					expectedType = "ptr"
				} else {
					expectedType = "i64"
				}
			case "wolf_deg2rad", "wolf_rad2deg":
				expectedType = "double"
			case "wolf_rand_secure":
				expectedType = "i64"
			case "wolf_is_nan", "wolf_is_inf", "wolf_is_finite":
				expectedType = "double"
			case "wolf_math_log_base", "wolf_math_hypot":
				expectedType = "double"
			case "wolf_clamp":
				expectedType = "double"
			case "wolf_math_round", "wolf_number_format":
				if i == 0 {
					expectedType = "double"
				} else if i == 1 {
					expectedType = "i64"
				} else {
					expectedType = "ptr"
				}
			case "wolf_http_response_code":
				expectedType = "i64"
			case "wolf_strval":
				expectedType = "i64"
			case "wolf_set_current_context":
				expectedType = "ptr"
			case "wolf_count", "wolf_array_length":
				expectedType = "ptr"
			case "wolf_str_repeat":
				if i == 0 {
					expectedType = "ptr"
				} else {
					expectedType = "i64"
				}
			case "wolf_substr":
				if i == 0 {
					expectedType = "ptr"
				} else {
					expectedType = "i64"
				}
			case "wolf_strpos", "wolf_strrpos":
				expectedType = "ptr"
			case "wolf_str_pad":
				if i == 1 {
					expectedType = "i64"
				} else {
					expectedType = "ptr"
				}
			case "wolf_mktime":
				expectedType = "i64"
			case "wolf_date_diff":
				expectedType = "i64"
			case "wolf_date_create", "wolf_date_is_past", "wolf_date_is_future", "wolf_date_to_iso":
				expectedType = "i64" // timestamp or ID
				if calleeName == "wolf_date_create" || calleeName == "wolf_date_to_iso" {
					// wait, date_create(str) -> str is ptr, to_iso(ts) -> ts is i64
					if calleeName == "wolf_date_create" {
						expectedType = "ptr"
					} else {
						expectedType = "i64"
					}
				}
			case "wolf_date_add_days", "wolf_date_add_months", "wolf_date_diff_days":
				expectedType = "i64"
			case "wolf_intdiv":
				expectedType = "i64"
			case "wolf_similar_text":
				expectedType = "ptr"
			case "wolf_wordwrap":
				if i == 0 {
					expectedType = "ptr"
				} else if i == 1 {
					expectedType = "i64"
				} else if i == 2 {
					expectedType = "ptr"
				} else if i == 3 {
					expectedType = "i1"
				}
			case "wolf_rand_hex", "wolf_rand_bytes", "wolf_nanoid":
				expectedType = "i64"
			case "wolf_array_fill":
				if i == 0 || i == 1 {
					expectedType = "i64"
				}
				if i == 2 {
					expectedType = "ptr"
				}
			case "wolf_array_chunk":
				if i == 0 {
					expectedType = "ptr"
				}
				if i == 1 {
					expectedType = "i64"
				}
			case "wolf_array_splice":
				if i == 0 {
					expectedType = "ptr"
				}
				if i == 1 || i == 2 {
					expectedType = "i64"
				}
			case "wolf_array_pad":
				if i == 0 {
					expectedType = "ptr"
				}
				if i == 1 {
					expectedType = "i64"
				}
				if i == 2 {
					expectedType = "ptr"
				}
			case "wolf_array_percentile":
				if i == 0 {
					expectedType = "ptr"
				}
				if i == 1 {
					expectedType = "double"
				}
			case "wolf_custom_id":
				if i == 0 {
					expectedType = "ptr"
				}
				if i == 1 {
					expectedType = "i64"
				}
			case "wolf_sprintf":
				expectedType = "ptr"
			// Money functions: arg0 = i64 cents, arg1 = ptr (currency symbol or i64)
			case "wolf_money_format":
				if i == 0 {
					expectedType = "i64"
				} else {
					expectedType = "ptr"
				}
			case "wolf_money_add", "wolf_money_subtract":
				expectedType = "i64"
			case "wolf_money_multiply", "wolf_money_divide", "wolf_money_percentage":
				if i == 0 {
					expectedType = "i64"
				} else {
					expectedType = "double"
				}
			}
		}
		var val string
		if expectedType == "ptr" {
			val = e.emitArgAsString(arg)
		} else {
			llType := e.inferExprType(arg)
			val = e.emitExpr(arg, expectedType)

			// Coerce ptr arguments to expected primitive type if necessary
			if llType == "ptr" {
				if expectedType == "i64" {
					casted := e.nextLocal()
					e.writelnIndent(fmt.Sprintf("%s = call i64 @wolf_intval(ptr %s)", casted, val))
					val = casted
				} else if expectedType == "double" {
					casted := e.nextLocal()
					e.writelnIndent(fmt.Sprintf("%s = call double @wolf_floatval(ptr %s)", casted, val))
					val = casted
				} else if expectedType == "i1" {
					casted := e.nextLocal()
					e.writelnIndent(fmt.Sprintf("%s = call i1 @wolf_boolval(ptr %s)", casted, val))
					val = casted
				}
			}
		}
		args[i] = fmt.Sprintf("%s %s", expectedType, val)
	}

	retType := "void"
	if fnSig != nil {
		if len(fnSig.ReturnTypes) > 0 {
			retType = e.wolfTypeToLLVM(fnSig.ReturnTypes[0])
		} else if functionHasReturnValue(fnSig.Body) {
			retType = "ptr"
		}
	} else if fnSig == nil {
		switch calleeName {
		case "wolf_say", "wolf_show", "wolf_inspect", "wolf_system_sleep", "wolf_system_exit", "wolf_system_die", "wolf_session_begin", "wolf_session_set", "wolf_session_end", "wolf_define",
			"wolf_dump", "wolf_dd", "wolf_log_info", "wolf_log_warning", "wolf_log_error",
			"wolf_redis_set", "wolf_redis_hset", "wolf_redis_close",
			"wolf_array_unshift", "wolf_sort", "wolf_rsort", "wolf_array_push",
			"wolf_ws_broadcast", "wolf_ws_broadcast_to", "wolf_ws_close", "wolf_ws_join", "wolf_presence_track",
			"wolf_log_debug", "wolf_retry_sleep":
			retType = "void"
		case "wolf_math_abs", "wolf_math_ceil", "wolf_math_floor", "wolf_math_max", "wolf_math_min",
			"wolf_math_sin", "wolf_math_cos", "wolf_math_tan",
			"wolf_math_asin", "wolf_math_acos", "wolf_math_atan", "wolf_math_atan2",
			"wolf_math_sqrt", "wolf_math_pow", "wolf_math_log", "wolf_math_log10", "wolf_math_exp",
			"wolf_math_round", "wolf_math_fmod", "wolf_math_pi",
			"wolf_deg2rad", "wolf_rad2deg", "wolf_clamp", "wolf_floatval",
			"wolf_rand_float", "wolf_math_inf", "wolf_math_nan",
			"wolf_math_log_base", "wolf_math_hypot",
			"wolf_array_sum", "wolf_similar_text":
			retType = "double"
		case "wolf_rand_secure":
			retType = "i64"
		case "wolf_is_nan", "wolf_is_inf", "wolf_is_finite":
			retType = "i1"
		case "wolf_time_now", "wolf_time_strtotime", "wolf_redis_del",
			"wolf_count", "wolf_array_search", "wolf_intval", "wolf_intdiv", "wolf_strpos", "wolf_strrpos", "wolf_str_word_count", "wolf_strcmp",
			"wolf_time_ms", "wolf_time_ns", "wolf_mktime", "wolf_date_diff", "wolf_day_of_week", "wolf_days_in_month",
			"wolf_date_create", "wolf_date_add_days", "wolf_date_add_months", "wolf_date_diff_days",
			"wolf_strtotime", "wolf_file_size", "wolf_db_execute", "wolf_db_row_count", "wolf_db_last_insert_id", "wolf_math_random",
			"wolf_string_length", "wolf_array_length", "wolf_argc",
			"wolf_preg_match_all",
			"wolf_qb_insert", "wolf_qb_update", "wolf_qb_delete",
			"wolf_system_exec",
			// Money arithmetic — return i64 (cents)
			"wolf_money_add", "wolf_money_subtract",
			"wolf_money_multiply", "wolf_money_divide", "wolf_money_percentage",
			// Sockets
			"wolf_socket_create", "wolf_socket_connect", "wolf_socket_send":
			retType = "i64"
		case "wolf_date_to_iso":
			retType = "ptr"
		case "wolf_instantiate_dynamic":
			if e.CompilerMode == "mcu" {
				e.Errors = append(e.Errors, "Dynamic instantiation (new $className) is banned in MCU mode.")
			}
			e.usedDynamicInst = true
			retType = "ptr"
		case "wolf_http_get", "wolf_http_post", "wolf_http_put", "wolf_http_delete", "wolf_http_patch", "wolf_http_set_header":
			retType = "ptr"
		case "wolf_path_join", "wolf_path_dir", "wolf_scan_dir", "wolf_file_list_dir", "wolf_sys_getenv", "wolf_os_exec":
			retType = "ptr"
		case "wolf_typeof", "wolf_settype", "wolf_money_format", "wolf_pluralise", "wolf_phone_format":
			retType = "ptr"
		case "wolf_array_rand_one":
			retType = "i64"
		case "wolf_array_product", "wolf_array_mean", "wolf_array_median",
			"wolf_array_variance", "wolf_array_std_dev", "wolf_array_percentile":
			retType = "double"
		case "wolf_defined", "wolf_redis_exists",
			"wolf_str_contains", "wolf_str_starts_with", "wolf_str_ends_with",
			"wolf_boolval", "wolf_is_numeric", "wolf_password_verify",
			"wolf_password_needs_rehash", "wolf_hash_equals",
			"wolf_jwt_expired", "wolf_verify",
			"wolf_in_array",
			"wolf_is_email", "wolf_is_url", "wolf_is_phone", "wolf_is_uuid", "wolf_is_json",
			"wolf_is_ip", "wolf_is_alpha", "wolf_is_alpha_num", "wolf_is_leap_year",
			"wolf_date_is_past", "wolf_date_is_future",
			"wolf_file_exists", "wolf_file_write", "wolf_file_append", "wolf_file_delete", "wolf_dir_exists",
			"wolf_file_copy", "wolf_file_move", "wolf_dir_create",
			"wolf_is_string", "wolf_is_int", "wolf_is_float", "wolf_is_bool", "wolf_is_null", "wolf_is_array",
			"wolf_preg_match",
			"wolf_validator_passes":
			retType = "i1"
		default:
			retType = "ptr" // Call to unknown func (e.g. external) typically returns ptr
		}
	}

	reg := e.nextLocal()
	callParams := ""
	if calleeName == "wolf_sprintf" {
		callParams = "(ptr, ...)"
	}

	if retType == "void" {
		if callParams != "" {
			e.writelnIndent(fmt.Sprintf("call void %s @%s(%s)", callParams, calleeName, strings.Join(args, ", ")))
		} else {
			e.writelnIndent(fmt.Sprintf("call void @%s(%s)", calleeName, strings.Join(args, ", ")))
		}
		e.checkErrorPropagate()
		return "null" // return null as dummy
	}

	if callParams != "" {
		e.writelnIndent(fmt.Sprintf("%s = call %s %s @%s(%s)", reg, retType, callParams, calleeName, strings.Join(args, ", ")))
	} else {
		e.writelnIndent(fmt.Sprintf("%s = call %s @%s(%s)", reg, retType, calleeName, strings.Join(args, ", ")))
	}
	e.checkErrorPropagate()
	e.emittedTypes[reg] = retType
	return reg
}

func (e *LLVMEmitter) emitPrintCall(call *ir.CallExpr) string {
	for i, arg := range call.Args {
		// Add space between arguments (like Go's fmt.Println)
		if i > 0 {
			spaceLabel := e.addStringConst(" ")
			spaceReg := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = getelementptr [2 x i8], ptr %s, i64 0, i64 0", spaceReg, spaceLabel))
			e.writelnIndent(fmt.Sprintf("call void @wolf_print_str(ptr %s)", spaceReg))
		}

		switch ex := arg.(type) {
		case *ir.StringLit:
			val := e.emitExpr(arg, "ptr")
			e.writelnIndent(fmt.Sprintf("call void @wolf_print_str(ptr %s)", val))
		case *ir.IntLit:
			e.writelnIndent(fmt.Sprintf("call void @wolf_print_int(i64 %s)", ex.Value))
		case *ir.FloatLit:
			e.writelnIndent(fmt.Sprintf("call void @wolf_print_float(double %s)", ex.Value))
		case *ir.BoolLit:
			val := "0"
			if ex.Value {
				val = "1"
			}
			e.writelnIndent(fmt.Sprintf("call void @wolf_print_bool(i1 %s)", val))
		case *ir.NilLit:
			e.writelnIndent("call void @wolf_print_nil()")
		case *ir.FmtSprintf:
			val := e.emitFmtSprintf(ex)
			e.writelnIndent(fmt.Sprintf("call void @wolf_print_str(ptr %s)", val))
		default:
			// For all other types, convert to string using emitArgAsString and print as string
			val := e.emitArgAsString(arg)
			e.writelnIndent(fmt.Sprintf("call void @wolf_print_str(ptr %s)", val))
		}
	}

	// Newline at end
	e.writelnIndent("call void @wolf_println()")
	return "0"
}

func (e *LLVMEmitter) emitFmtSprintf(ex *ir.FmtSprintf) string {
	// For string interpolation: build the result by concatenating parts
	// The FmtSprintf has a Go-style format string and args.
	// We'll decompose it into concat calls.

	// Simple approach: emit each arg as a string, then concat them all
	parts := make([]string, 0)

	// Split the format string by %v and emit literal parts + args
	fmtStr := ex.Format
	argIdx := 0
	lastIdx := 0

	for i := 0; i < len(fmtStr)-1; i++ {
		if fmtStr[i] == '%' && fmtStr[i+1] == 'v' {
			// Emit literal part before %v
			if i > lastIdx {
				literal := fmtStr[lastIdx:i]
				val := e.emitExpr(&ir.StringLit{Value: literal}, "ptr")
				parts = append(parts, val)
			}
			// Emit the arg converted to string
			if argIdx < len(ex.Args) {
				argVal := e.emitArgAsString(ex.Args[argIdx])
				parts = append(parts, argVal)
				argIdx++
			}
			lastIdx = i + 2
			i++ // skip 'v'
		}
	}
	// Emit trailing literal
	if lastIdx < len(fmtStr) {
		literal := fmtStr[lastIdx:]
		val := e.emitExpr(&ir.StringLit{Value: literal}, "ptr")
		parts = append(parts, val)
	}

	// Concatenate all parts
	if len(parts) == 0 {
		return e.emitExpr(&ir.StringLit{Value: ""}, "ptr")
	}
	result := parts[0]
	for i := 1; i < len(parts); i++ {
		reg := e.nextLocal()
		e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_string_concat(ptr %s, ptr %s)", reg, result, parts[i]))
		result = reg
	}
	return result
}

func (e *LLVMEmitter) emitArgAsString(arg ir.Expr) string {
	switch ex := arg.(type) {
	case *ir.StringLit:
		return e.emitExpr(ex, "ptr")
	case *ir.IntLit:
		reg := e.nextLocal()
		e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_int_to_string(i64 %s)", reg, ex.Value))
		return reg
	case *ir.FloatLit:
		reg := e.nextLocal()
		e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_float_to_string(double %s)", reg, ex.Value))
		return reg
	case *ir.BoolLit:
		val := "0"
		if ex.Value {
			val = "1"
		}
		reg := e.nextLocal()
		e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_bool_to_string(i1 %s)", reg, val))
		return reg
	default:
		llType := e.inferExprType(arg)
		val := e.emitExpr(arg, llType)

		if actual, ok := e.emittedTypes[val]; ok {
			llType = actual
		}

		switch llType {
		case "i64":
			reg := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_int_to_string(i64 %s)", reg, val))
			return reg
		case "double":
			reg := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_float_to_string(double %s)", reg, val))
			return reg
		case "i1":
			reg := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_bool_to_string(i1 %s)", reg, val))
			return reg
		default:
			return val
		}
	}
}

func (e *LLVMEmitter) emitStringConcat(ex *ir.StringConcat) string {
	left := e.emitArgAsString(ex.Left)
	right := e.emitArgAsString(ex.Right)
	reg := e.nextLocal()
	e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_string_concat(ptr %s, ptr %s)", reg, left, right))
	return reg
}

func (e *LLVMEmitter) emitPostfix(ex *ir.PostfixExpr) string {
	ident, ok := ex.Operand.(*ir.Ident)
	if !ok {
		e.writelnIndent(fmt.Sprintf("; TODO: postfix on non-ident %T", ex.Operand))
		return "null"
	}

	llType := e.inferExprType(ex.Operand)
	val := e.emitExpr(ex.Operand, llType)
	reg := e.nextLocal()

	switch ex.Op {
	case "++":
		if llType == "double" {
			e.writelnIndent(fmt.Sprintf("%s = fadd double %s, 1.0", reg, val))
		} else {
			e.writelnIndent(fmt.Sprintf("%s = add i64 %s, 1", reg, val))
		}
	case "--":
		if llType == "double" {
			e.writelnIndent(fmt.Sprintf("%s = fsub double %s, 1.0", reg, val))
		} else {
			e.writelnIndent(fmt.Sprintf("%s = sub i64 %s, 1", reg, val))
		}
	default:
		e.writelnIndent(fmt.Sprintf("; unknown postfix op: %s", ex.Op))
		return "null"
	}

	e.writelnIndent(fmt.Sprintf("store %s %s, ptr %%%s", llType, reg, ident.Name))
	return reg
}

// methodDispatch maps Wolf method names to their C runtime function names and return types.
// This powers object-oriented method chaining: $obj->where("x", "1")->get()
var methodDispatch = map[string]struct {
	callee  string
	retType string
}{
	// Query Builder methods
	"builder":  {"wolf_qb_create", "ptr"},
	"with":     {"wolf_qb_with", "ptr"},
	"where":    {"wolf_qb_where", "ptr"},
	"orderBy":  {"wolf_qb_order_by", "ptr"},
	"limit":    {"wolf_qb_limit", "ptr"},
	"offset":   {"wolf_qb_offset", "ptr"},
	"get":      {"wolf_qb_get", "ptr"},
	"first":    {"wolf_qb_first", "ptr"},
	"insert":   {"wolf_qb_insert", "i64"},
	"update":   {"wolf_qb_update", "i64"},
	"delete":   {"wolf_qb_delete", "i64"},
	"paginate": {"wolf_qb_paginate", "ptr"},
	// Validator methods
	"passes":    {"wolf_validator_passes", "i1"},
	"errors":    {"wolf_validator_errors", "ptr"},
	"validated": {"wolf_validator_validated", "ptr"},
	// HTTP Response
	"body":   {"wolf_http_client_res_body", "ptr"},
	"json":   {"wolf_http_client_res_json", "ptr"},
	"status": {"wolf_http_client_res_status", "i64"},
	"ok":     {"wolf_http_client_res_ok", "i64"},
	"failed": {"wolf_http_client_res_failed", "i64"},
	"header": {"wolf_http_client_res_header", "ptr"},
}

// emitResolvedMethodCall handles static dispatch once the className is known.
// Used by both varClass (local var) and propClass (property) dispatch paths.
func (e *LLVMEmitter) emitResolvedMethodCall(
	className string,
	methodName string,
	objVal string,
	args []ir.Expr,
) string {
	directName := fmt.Sprintf("%s_%s", className, methodName)

	// Walk inheritance chain
	fnSig, found := e.funcSigs[directName]
	currClass := className
	for !found {
		parent, hasParent := e.classExtends[currClass]
		if !hasParent || parent == "" {
			break
		}
		parentMethod := fmt.Sprintf("%s_%s", parent, methodName)
		if parentSig, foundParent := e.funcSigs[parentMethod]; foundParent {
			fnSig = parentSig
			directName = parentMethod
			found = true
			break
		}
		currClass = parent
	}

	e.writelnIndent(fmt.Sprintf("; DEBUG directName=%s, foundInSigs=%v", directName, found))

	if !found {
		// NOTE: When found == false, we assume all params are ptr type.
		// This is safe for model factory methods today but will miscompile
		// methods with i64/i32 params. Proper fix: ensure all linked classes
		// are parsed before emitting call sites. Tracked as Option A (vtable).
		emitName := "wolf_" + directName
		argStrs := []string{fmt.Sprintf("ptr %s", objVal)}
		for _, arg := range args {
			val := e.emitArgAsString(arg)
			argStrs = append(argStrs, fmt.Sprintf("ptr %s", val))
		}
		reg := e.nextLocal()
		e.writelnIndent(fmt.Sprintf("%s = call ptr @%s(%s)", reg, emitName, strings.Join(argStrs, ", ")))
		return reg
	}

	// Build arg list
	argStrs := []string{fmt.Sprintf("ptr %s", objVal)}
	for i, arg := range args {
		expectedType := "ptr"
		if fnSig != nil && i+1 < len(fnSig.Params) {
			expectedType = e.wolfTypeToLLVM(fnSig.Params[i+1].Type)
		}
		val := e.emitArgAsString(arg)
		if expectedType == "i64" {
			casted := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = call i64 @wolf_intval(ptr %s)", casted, val))
			argStrs = append(argStrs, fmt.Sprintf("i64 %s", casted))
		} else {
			argStrs = append(argStrs, fmt.Sprintf("ptr %s", val))
		}
	}

	// Determine return type
	retType := "void"
	if fnSig != nil {
		if len(fnSig.ReturnTypes) > 0 {
			retType = e.wolfTypeToLLVM(fnSig.ReturnTypes[0])
		} else if functionHasReturnValue(fnSig.Body) {
			retType = "ptr"
		}
	}

	emitName := directName
	if !strings.HasPrefix(emitName, "wolf_") {
		emitName = "wolf_" + emitName
	}

	reg := e.nextLocal()
	if retType == "void" {
		e.writelnIndent(fmt.Sprintf("call void @%s(%s)", emitName, strings.Join(argStrs, ", ")))
		e.checkErrorPropagate()
		return "null"
	}
	e.writelnIndent(fmt.Sprintf("%s = call %s @%s(%s)", reg, retType, emitName, strings.Join(argStrs, ", ")))
	e.checkErrorPropagate()
	e.emittedTypes[reg] = retType
	return reg
}

func (e *LLVMEmitter) emitMethodCall(mc *ir.MethodCallExpr) string {
	objVal := e.emitExpr(mc.Object, "ptr")

	if e.inLoopDepth > 0 {
		isDbExec := mc.Method == "query" || mc.Method == "execute" || mc.Method == "get" || mc.Method == "all" || mc.Method == "first" || mc.Method == "update" || mc.Method == "delete" || mc.Method == "insert" || mc.Method == "paginate"
		if isDbExec {
			warning := fmt.Sprintf("warning: N+1 query detected. Database call '%s' inside a loop", mc.Method)
			e.Warnings = append(e.Warnings, warning)
		}
	}

	// 0. If object is a named variable with a known class, dispatch directly
	//    to ClassName_method to avoid non-deterministic suffix search.
	if ident, ok := mc.Object.(*ir.Ident); ok {
		e.writelnIndent(fmt.Sprintf("; DEBUG ident.Name=%s, varClass=%s", ident.Name, e.varClass[ident.Name]))
		if className, hasClass := e.varClass[ident.Name]; hasClass {
			if result := e.emitResolvedMethodCall(className, mc.Method, objVal, mc.Args); result != "" {
				return result
			}
		}
	}

	if fa, ok := mc.Object.(*ir.FieldAccess); ok {
		if className, hasClass := e.propClass[fa.Field]; hasClass {
			if result := e.emitResolvedMethodCall(className, mc.Method, objVal, mc.Args); result != "" {
				return result
			}
		}
	}

	// 1. Check explicit dispatch table first (QB / validator methods)
	if entry, ok := methodDispatch[mc.Method]; ok {
		fnSig := e.funcSigs[entry.callee]
		args := []string{fmt.Sprintf("ptr %s", objVal)}
		for i, arg := range mc.Args {
			expectedType := "ptr"
			if fnSig != nil && i+1 < len(fnSig.Params) {
				expectedType = fnSig.Params[i+1].Type
			}
			if expectedType == "i64" {
				llType := e.inferExprType(arg)
				val := e.emitExpr(arg, "i64")
				if llType == "ptr" {
					casted := e.nextLocal()
					e.writelnIndent(fmt.Sprintf("%s = call i64 @wolf_intval(ptr %s)", casted, val))
					val = casted
				}
				args = append(args, fmt.Sprintf("i64 %s", val))
			} else {
				val := e.emitArgAsString(arg)
				args = append(args, fmt.Sprintf("ptr %s", val))
			}
		}
		retType := entry.retType
		reg := e.nextLocal()
		if retType == "void" {
			e.writelnIndent(fmt.Sprintf("call void @%s(%s)", entry.callee, strings.Join(args, ", ")))
			e.checkErrorPropagate()
			return "null"
		}
		e.writelnIndent(fmt.Sprintf("%s = call %s @%s(%s)", reg, retType, entry.callee, strings.Join(args, ", ")))
		e.checkErrorPropagate()
		e.emittedTypes[reg] = retType
		return reg
	}

	// 2. Fall back: search funcSigs for a function with matching suffix and arity
	var candidates []string
	expectedArgs := len(mc.Args) + 1
	for name, sig := range e.funcSigs {
		if strings.HasSuffix(name, "_"+mc.Method) {
			if len(sig.Params) == expectedArgs {
				candidates = append(candidates, name)
			}
		}
	}

	if len(candidates) == 0 {
		// No match at all, fallback to the raw method name (will likely cause a link error)
		candidates = append(candidates, mc.Method)
	}

	if len(candidates) == 1 {
		// Only one candidate, we can statically call it!
		calleeName := candidates[0]
		fnSig := e.funcSigs[calleeName]

		args := []string{fmt.Sprintf("ptr %s", objVal)}
		for i, arg := range mc.Args {
			expectedType := "ptr"
			if fnSig != nil && i+1 < len(fnSig.Params) {
				expectedType = e.wolfTypeToLLVM(fnSig.Params[i+1].Type)
			}
			var val string
			if expectedType == "ptr" {
				val = e.emitArgAsString(arg)
			} else {
				llType := e.inferExprType(arg)
				val = e.emitExpr(arg, expectedType)
				if llType == "ptr" {
					if expectedType == "i64" {
						casted := e.nextLocal()
						e.writelnIndent(fmt.Sprintf("%s = call i64 @wolf_intval(ptr %s)", casted, val))
						val = casted
					} else if expectedType == "double" {
						casted := e.nextLocal()
						e.writelnIndent(fmt.Sprintf("%s = call double @wolf_floatval(ptr %s)", casted, val))
						val = casted
					}
				}
			}
			if expectedType == "i64" {
				args = append(args, fmt.Sprintf("i64 %s", val))
			} else if expectedType == "double" {
				args = append(args, fmt.Sprintf("double %s", val))
			} else {
				args = append(args, fmt.Sprintf("ptr %s", val))
			}
		}

		retType := "void"
		if fnSig != nil {
			if len(fnSig.ReturnTypes) > 0 {
				retType = e.wolfTypeToLLVM(fnSig.ReturnTypes[0])
			} else if functionHasReturnValue(fnSig.Body) {
				retType = "ptr"
			}
		}
		emitName := calleeName
		if !strings.HasPrefix(emitName, "wolf_") && fnSig != nil {
			emitName = "wolf_" + emitName
		}
		reg := e.nextLocal()
		if retType == "void" {
			e.writelnIndent(fmt.Sprintf("call void @%s(%s)", emitName, strings.Join(args, ", ")))
			e.checkErrorPropagate()
			return "null"
		}
		e.writelnIndent(fmt.Sprintf("%s = call %s @%s(%s)", reg, retType, emitName, strings.Join(args, ", ")))
		e.checkErrorPropagate()
		e.emittedTypes[reg] = retType
		return reg
	}

	// 3. Multiple candidates: Inline Dynamic Dispatch!
	e.writelnIndent("; === Dynamic Method Dispatch ===")

	classKeyLabel := e.addStringConst("__class")
	classKeyLen := len("__class") + 1
	classKeyPtr := e.nextLocal()
	e.writelnIndent(fmt.Sprintf("%s = getelementptr [%d x i8], ptr %s, i64 0, i64 0", classKeyPtr, classKeyLen, classKeyLabel))

	classNamePtr := e.nextLocal()
	e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_map_get(ptr %s, ptr %s)", classNamePtr, objVal, classKeyPtr))

	// Pre-evaluate arguments so we don't duplicate argument emission in every branch!
	var emittedArgs []string
	for _, arg := range mc.Args {
		val := e.emitArgAsString(arg) // Always pass ptr to dynamically dispatched methods for safety, they must downcast if needed (Wolf generic boundary)
		emittedArgs = append(emittedArgs, val)
	}

	// We'll use an alloca to store the return value since branches converge
	retAlloca := e.nextLocal()
	e.writelnIndent(fmt.Sprintf("%s = alloca ptr", retAlloca))
	e.writelnIndent(fmt.Sprintf("store ptr null, ptr %s", retAlloca))

	endBlock := fmt.Sprintf("dyn_end_%d", e.labelCounter)
	e.labelCounter++

	for i, callee := range candidates {
		// "UsersController_index" -> "UsersController"
		className := strings.TrimSuffix(callee, "_"+mc.Method)

		checkBlock := fmt.Sprintf("dyn_check_%d_%d", e.labelCounter, i)
		matchBlock := fmt.Sprintf("dyn_match_%d_%d", e.labelCounter, i)
		e.writelnIndent(fmt.Sprintf("br label %%%s", checkBlock))
		e.writeln(fmt.Sprintf("%s:", checkBlock))

		lbl := e.addStringConst(className)
		lblLen := len(className) + 1
		nPtr := e.nextLocal()
		e.writelnIndent(fmt.Sprintf("%s = getelementptr [%d x i8], ptr %s, i64 0, i64 0", nPtr, lblLen, lbl))

		cmpRes := e.nextLocal()
		e.writelnIndent(fmt.Sprintf("%s = call i32 @strcmp(ptr %s, ptr %s)", cmpRes, classNamePtr, nPtr))

		isMatch := e.nextLocal()
		e.writelnIndent(fmt.Sprintf("%s = icmp eq i32 %s, 0", isMatch, cmpRes))

		nextBlock := endBlock
		if i < len(candidates)-1 {
			nextBlock = fmt.Sprintf("dyn_check_%d_%d", e.labelCounter, i+1)
		}

		e.writelnIndent(fmt.Sprintf("br i1 %s, label %%%s, label %%%s", isMatch, matchBlock, nextBlock))
		e.writeln(fmt.Sprintf("%s:", matchBlock))

		// Build arg string using the precise signature of this candidate (Option A)
		fnSig := e.funcSigs[callee]
		callArgs := []string{fmt.Sprintf("ptr %s", objVal)}
		for argIdx, argVal := range emittedArgs {
			expectedType := "ptr"
			if fnSig != nil && argIdx+1 < len(fnSig.Params) {
				expectedType = e.wolfTypeToLLVM(fnSig.Params[argIdx+1].Type)
			}

			if expectedType == "i64" {
				casted := e.nextLocal()
				e.writelnIndent(fmt.Sprintf("%s = call i64 @wolf_intval(ptr %s)", casted, argVal))
				callArgs = append(callArgs, fmt.Sprintf("i64 %s", casted))
			} else if expectedType == "double" {
				casted := e.nextLocal()
				e.writelnIndent(fmt.Sprintf("%s = call double @wolf_floatval(ptr %s)", casted, argVal))
				callArgs = append(callArgs, fmt.Sprintf("double %s", casted))
			} else {
				callArgs = append(callArgs, fmt.Sprintf("ptr %s", argVal))
			}
		}

		// BUG-074 FIX: callee may already be a fully-qualified stdlib name (e.g.
		// "wolf_db_bind" from funcSigs). Blindly prepending "wolf_" produces
		// "wolf_wolf_db_bind". Apply the same HasPrefix guard used elsewhere.
		emitName := callee
		if !strings.HasPrefix(emitName, "wolf_") {
			emitName = "wolf_" + emitName
		}

		retType := "void"
		if fnSig != nil {
			if len(fnSig.ReturnTypes) > 0 {
				retType = e.wolfTypeToLLVM(fnSig.ReturnTypes[0])
			} else if functionHasReturnValue(fnSig.Body) {
				retType = "ptr"
			}
		}

		callRes := e.nextLocal()
		if retType == "void" {
			e.writelnIndent(fmt.Sprintf("call void @%s(%s)", emitName, strings.Join(callArgs, ", ")))
			e.writelnIndent(fmt.Sprintf("store ptr null, ptr %s", retAlloca))
		} else {
			e.writelnIndent(fmt.Sprintf("%s = call %s @%s(%s)", callRes, retType, emitName, strings.Join(callArgs, ", ")))
			if retType == "i64" {
				boxed := e.nextLocal()
				e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_int_to_string(i64 %s)", boxed, callRes))
				e.writelnIndent(fmt.Sprintf("store ptr %s, ptr %s", boxed, retAlloca))
			} else if retType == "double" {
				boxed := e.nextLocal()
				e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_float_to_string(double %s)", boxed, callRes))
				e.writelnIndent(fmt.Sprintf("store ptr %s, ptr %s", boxed, retAlloca))
			} else {
				e.writelnIndent(fmt.Sprintf("store ptr %s, ptr %s", callRes, retAlloca))
			}
		}
		e.writelnIndent(fmt.Sprintf("br label %%%s", endBlock))
	}

	e.writeln(fmt.Sprintf("%s:", endBlock))
	finalRet := e.nextLocal()
	e.writelnIndent(fmt.Sprintf("%s = load ptr, ptr %s", finalRet, retAlloca))
	e.emittedTypes[finalRet] = "ptr"
	return finalRet
}

// emitFuncLit lifts a closure / anonymous function to a top-level named LLVM
// function and returns a typed function pointer (ptr) to it.
// The closure is appended to e.closureDefs and flushed at the end of Emit.
func (e *LLVMEmitter) emitFuncLit(fl *ir.FuncLit) string {
	closureName := fmt.Sprintf("__wolf_closure_%d", e.closureCounter)
	e.closureCounter++

	var captures []string
	var captureTypes []string
	for name, typ := range e.varTypes {
		captures = append(captures, name)
		captureTypes = append(captureTypes, typ)
	}

	closureReg := e.nextLocal()
	e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_closure_create(ptr @%s, i64 %d)", closureReg, closureName, len(captures)))

	for i, name := range captures {
		e.writelnIndent(fmt.Sprintf("call void @wolf_closure_set_env(ptr %s, i64 %d, ptr %%%s)", closureReg, i, name))
	}

	var paramParts []string
	var paramNames []string
	paramParts = append(paramParts, "ptr %__env_closure_ptr")
	for _, p := range fl.Params {
		// Closure calls use the uniform dynamic-value ABI: the indirect-call
		// path boxes every argument before invoking the function pointer.
		// Convert to an explicitly declared parameter type in the wrapper body.
		paramParts = append(paramParts, fmt.Sprintf("ptr %%%s.arg", p.Name))
		paramNames = append(paramNames, p.Name)
	}
	paramSig := strings.Join(paramParts, ", ")

	savedBuf := e.buf
	savedLocal := e.localCounter
	savedIndent := e.indent
	savedVarTypes := e.varTypes
	savedRetType := e.currentRetType
	savedCaptured := e.capturedVars
	savedErrHandlerStack := e.errHandlerStack

	e.buf = strings.Builder{}
	e.localCounter = 0
	e.indent = 1
	e.varTypes = make(map[string]string)
	e.capturedVars = make(map[string]bool)
	e.currentRetType = "ptr"
	e.errHandlerStack = nil

	for _, p := range fl.Params {
		llType := e.wolfTypeToLLVM(p.Type)
		if llType == "" {
			llType = "ptr"
		}
		e.varTypes[p.Name] = llType
	}
	for i, name := range captures {
		e.varTypes[name] = captureTypes[i]
	}

	e.collectLocalVars(fl.Body)
	scanCaptured(fl.Body, e.varTypes, e.capturedVars)

	// Don't alloca captured variables inside the closure, they will be initialized from environment!
	for name, llType := range e.varTypes {
		isCaptured := false
		for _, capName := range captures {
			if capName == name {
				isCaptured = true
				break
			}
		}
		if !isCaptured {
			if e.capturedVars[name] {
				size := 8
				if llType == "i1" {
					size = 1
				}
				e.writelnIndent(fmt.Sprintf("%%%s = call ptr @wolf_req_alloc(i64 %d)", name, size))
			} else {
				e.writelnIndent(fmt.Sprintf("%%%s = alloca %s", name, llType))
			}
		}
	}

	for _, p := range fl.Params {
		llType := e.varTypes[p.Name]
		switch llType {
		case "i64":
			reg := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = call i64 @wolf_intval(ptr %%%s.arg)", reg, p.Name))
			e.writelnIndent(fmt.Sprintf("store i64 %s, ptr %%%s", reg, p.Name))
		case "double":
			reg := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = call double @wolf_floatval(ptr %%%s.arg)", reg, p.Name))
			e.writelnIndent(fmt.Sprintf("store double %s, ptr %%%s", reg, p.Name))
		case "i1":
			reg := e.nextLocal()
			e.writelnIndent(fmt.Sprintf("%s = call i1 @wolf_boolval(ptr %%%s.arg)", reg, p.Name))
			e.writelnIndent(fmt.Sprintf("store i1 %s, ptr %%%s", reg, p.Name))
		default:
			e.writelnIndent(fmt.Sprintf("store ptr %%%s.arg, ptr %%%s", p.Name, p.Name))
		}
	}

	for i, name := range captures {
		e.writelnIndent(fmt.Sprintf("%%%s = call ptr @wolf_closure_get_env(ptr %%__env_closure_ptr, i64 %d)", name, i))
	}

	for _, stmt := range fl.Body {
		e.emitStmt(stmt)
	}

	e.writelnIndent("ret ptr null")
	closureBody := e.buf.String()

	e.buf = savedBuf
	e.localCounter = savedLocal
	e.indent = savedIndent
	e.varTypes = savedVarTypes
	e.capturedVars = savedCaptured
	e.currentRetType = savedRetType
	e.errHandlerStack = savedErrHandlerStack

	e.closureDefs.WriteString(fmt.Sprintf("\ndefine ptr @%s(%s) {\nentry:\n", closureName, paramSig))
	e.closureDefs.WriteString(closureBody)
	e.closureDefs.WriteString("}\n")

	return closureReg
}

func (e *LLVMEmitter) emitStaticCall(sc *ir.StaticCall) string {
	// Standardize names: Wolf_Math::Abs or math.abs -> wolf_math_abs
	calleeName := strings.ToLower(fmt.Sprintf("%s_%s", sc.Class, sc.Method))

	switch strings.ToLower(sc.Class) {
	case "math", "wolf_math":
		if strings.ToLower(sc.Method) == "randomint" {
			calleeName = "wolf_math_randomint"
		} else {
			calleeName = strings.ToLower(fmt.Sprintf("wolf_math_%s", sc.Method))
		}
	case "strings", "wolf_strings":
		if strings.ToLower(sc.Method) == "isempty" {
			calleeName = "wolf_strings_isempty"
		} else if strings.ToLower(sc.Method) == "charcodeat" {
			calleeName = "wolf_strings_charcode_at"
		} else if strings.ToLower(sc.Method) == "starts_with" {
			calleeName = "wolf_str_starts_with"
		} else if strings.ToLower(sc.Method) == "ends_with" {
			calleeName = "wolf_str_ends_with"
		} else if strings.ToLower(sc.Method) == "contains" {
			calleeName = "wolf_str_contains"
		} else if strings.ToLower(sc.Method) == "split" {
			calleeName = "wolf_str_split"
		} else if strings.ToLower(sc.Method) == "substring" {
			calleeName = "wolf_strings_substring"
		} else if strings.ToLower(sc.Method) == "length" {
			calleeName = "wolf_strings_length"
		} else {
			calleeName = strings.ToLower(fmt.Sprintf("wolf_strings_%s", sc.Method))
		}
	case "arrays", "wolf_arrays":
		if strings.ToLower(sc.Method) == "array_push" || strings.ToLower(sc.Method) == "push" {
			calleeName = "wolf_array_push"
			// Ensure it returns void by marking the method as returning void implicitly
			// wait, static calls to array_push will expect ptr return in emitStaticCall unless handled
		} else {
			calleeName = strings.ToLower(fmt.Sprintf("wolf_arrays_%s", sc.Method))
		}
	case "json", "wolf_json":
		calleeName = strings.ToLower(fmt.Sprintf("wolf_json_%s", sc.Method))
	case "redis", "wolf_redis":
		calleeName = strings.ToLower(fmt.Sprintf("wolf_redis_%s", sc.Method))
		if strings.ToLower(sc.Method) == "connect" && len(sc.Args) == 0 {
			sc.Args = []ir.Expr{
				&ir.StringLit{Value: "127.0.0.1"},
				&ir.IntLit{Value: "6379"},
				&ir.StringLit{Value: ""},
			}
		}
	}

	args := make([]string, len(sc.Args))
	sig, hasSig := e.funcSigs[calleeName]
	for i, arg := range sc.Args {
		llType := e.inferExprType(arg)
		val := e.emitExpr(arg, llType)

		if hasSig && i < len(sig.Params) {
			expectedType := sig.Params[i].Type
			if expectedType == "i64" && llType == "ptr" {
				reg := e.nextLocal()
				e.writelnIndent(fmt.Sprintf("%s = call i64 @wolf_intval(ptr %s)", reg, val))
				val = reg
				llType = "i64"
			} else if expectedType == "double" && llType == "ptr" {
				reg := e.nextLocal()
				e.writelnIndent(fmt.Sprintf("%s = call double @wolf_floatval(ptr %s)", reg, val))
				val = reg
				llType = "double"
			}
		}

		args[i] = fmt.Sprintf("%s %s", llType, val)
	}

	retType := e.inferExprType(sc)
	if retType == "void" {
		e.writelnIndent(fmt.Sprintf("call void @%s(%s)", calleeName, strings.Join(args, ", ")))
		return "null"
	}

	reg := e.nextLocal()
	e.writelnIndent(fmt.Sprintf("%s = call %s @%s(%s)", reg, retType, calleeName, strings.Join(args, ", ")))
	return reg
}

// ========== Type Mapping ==========

func (e *LLVMEmitter) wolfTypeToLLVM(wolfType string) string {
	switch wolfType {
	case "int", "int64", "i64":
		return "i64"
	case "float", "float64", "double":
		return "double"
	case "bool", "i1":
		return "i1"
	case "string", "ptr", "":
		return "ptr"
	case "void":
		return "void"
	default:
		return "ptr" // Default to pointer for complex types
	}
}

// ========== Output Helpers ==========

func (e *LLVMEmitter) writeln(s string) {
	e.buf.WriteString(s)
	e.buf.WriteByte('\n')
}

func (e *LLVMEmitter) writelnIndent(s string) {
	for i := 0; i < e.indent; i++ {
		e.buf.WriteString("  ")
	}
	e.buf.WriteString(s)
	e.buf.WriteByte('\n')
}

// emitDynamicRegistry generates the wolf_instantiate_dynamic function, which
// performs a series of strcmp calls against known class names to dynamically
// dispatch to the correct constructor.
func (e *LLVMEmitter) emitDynamicRegistry(program *ir.Program) {
	e.writeln("; === Dynamic Class Registry ===")
	e.writeln("define ptr @wolf_instantiate_dynamic(ptr %className) {")
	e.writeln("entry:")

	var blocks []string
	for i := range program.Classes {
		blocks = append(blocks, fmt.Sprintf("check_%d", i))
	}
	blocks = append(blocks, "fallback")

	if len(program.Classes) > 0 {
		e.writelnIndent(fmt.Sprintf("br label %%%s", blocks[0]))
	} else {
		e.writelnIndent("br label %fallback")
	}

	for i, cls := range program.Classes {
		e.writeln(fmt.Sprintf("%s:", blocks[i]))

		clsLabel := e.addStringConst(cls.Name)
		clsLen := len(cls.Name) + 1
		namePtr := e.nextLocal()
		e.writelnIndent(fmt.Sprintf("%s = getelementptr [%d x i8], ptr %s, i64 0, i64 0", namePtr, clsLen, clsLabel))

		cmpRes := e.nextLocal()
		e.writelnIndent(fmt.Sprintf("%s = call i32 @strcmp(ptr %%className, ptr %s)", cmpRes, namePtr))

		isMatch := e.nextLocal()
		e.writelnIndent(fmt.Sprintf("%s = icmp eq i32 %s, 0", isMatch, cmpRes))

		nextBlock := "fallback"
		if i < len(program.Classes)-1 {
			nextBlock = blocks[i+1]
		}

		matchBlock := fmt.Sprintf("match_%d", i)
		e.writelnIndent(fmt.Sprintf("br i1 %s, label %%%s, label %%%s", isMatch, matchBlock, nextBlock))

		e.writeln(fmt.Sprintf("%s:", matchBlock))
		retPtr := e.nextLocal()
		e.writelnIndent(fmt.Sprintf("%s = call ptr @wolf_New%s()", retPtr, cls.Name))
		e.writelnIndent(fmt.Sprintf("ret ptr %s", retPtr))
	}

	e.writeln("fallback:")
	e.writelnIndent("call void @wolf_system_die(ptr %className)")
	e.writelnIndent("unreachable")
	e.writeln("}")
}
