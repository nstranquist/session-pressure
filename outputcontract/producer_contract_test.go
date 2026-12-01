package outputcontract

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode"
)

// The session.pressure operations each declare one closed output schema built
// by the producer packages in this repository. This test reads the producer
// source directly, not samples of its output. It type-checks the producer
// packages using only the Go standard library (go list + go/parser + go/types),
// finds each result envelope (a map[string]any literal with an "action" key,
// plus later payload["key"] assignments), and walks the static Go type of every
// value against the embedded schema document. It fails on:
//   - a serialized Go field or envelope key that the schema does not declare;
//   - a Go type that does not match the declared JSON type;
//   - a required property that a producer can omit (omitempty) or never emits;
//   - a declared property that no producer emits;
//   - a nil pointer or nil literal in an envelope where the schema is not
//     nullable (a map literal always emits its key, so nil becomes null);
//   - a string the producer can emit that the declared enum lacks: each
//     constant of a named string type, and each constant string an envelope
//     key gets directly or through a variable;
//   - an emitPressure call whose payload is not an envelope this test sees.
// Untyped values and intentionally narrowed enums need a reasoned entry in
// sessionPressureOpaqueValues or sessionPressureNarrowedEnums; a stale entry
// fails too.

var sessionPressureProducerPackages = []string{
	"./sessionpressurecmd",
	"./sessionpressure",
}

// sessionPressureEnvelopeRoots routes each producer file to the output schema
// of the operation that emits it. Other files emit the shared result.
var sessionPressureEnvelopeRoots = map[string]string{
	"sessionpressurecmd/session_pressure_cleanup.go":  "nicos.session.pressure-cleanup-result.v1",
	"sessionpressurecmd/session_pressure_io.go":       "nicos.session.pressure-io-result.v1",
	"sessionpressurecmd/session_pressure_identity.go": "nicos.session.pressure-identity-result.v1",
}

const sessionPressureDefaultRoot = "nicos.session.pressure-result.v1"

func TestOutputSchemasCoverProducerTypes(t *testing.T) {
	doc, producers := loadProducerContractInputs(t)
	problems, envelopes, reached := checkSessionPressureProducers(doc, producers)
	if envelopes < 50 {
		t.Fatalf("found %d result envelopes; the envelope scan no longer matches the producer", envelopes)
	}
	roots := []string{sessionPressureDefaultRoot}
	for _, root := range sessionPressureEnvelopeRoots {
		roots = append(roots, root)
	}
	for _, root := range roots {
		if !reached[root] {
			t.Errorf("no producer envelope reached %s; update sessionPressureEnvelopeRoots", root)
		}
	}
	for _, problem := range problems {
		t.Error(problem)
	}
}

// TestProducerContractCheckerDetectsDrift proves the guard is not vacuous:
// each seeded schema drift must produce its finding.
func TestProducerContractCheckerDetectsDrift(t *testing.T) {
	doc, producers := loadProducerContractInputs(t)
	mutate := func(id string, change func(root *OutputSchemaNode)) {
		for index := range doc.Schemas {
			if doc.Schemas[index].ID == id {
				root := cloneSchemaNode(doc.Schemas[index].Root)
				change(&root)
				doc.Schemas[index].Root = root
				return
			}
		}
		t.Fatalf("schema %s is absent", id)
	}
	property := func(root *OutputSchemaNode, name string) *OutputSchemaProperty {
		for index := range root.Properties {
			if root.Properties[index].Name == name {
				return &root.Properties[index]
			}
		}
		t.Fatalf("property %s is absent", name)
		return nil
	}
	mutate("nicos.session.pressure-work-review-signals.v1", func(root *OutputSchemaNode) {
		root.Properties = slices.DeleteFunc(root.Properties, func(p OutputSchemaProperty) bool { return p.Name == "swap_thrash_external_bypasses" })
	})
	mutate("nicos.session.pressure-work-swap-derate-cost.v1", func(root *OutputSchemaNode) {
		property(root, "note").Required = true
	})
	mutate("nicos.session.pressure-doctor-host.v1", func(root *OutputSchemaNode) {
		root.Properties = append(root.Properties, OutputSchemaProperty{Name: "ghost_field", Schema: OutputSchemaNode{Type: OutputSchemaString}})
	})
	mutate("nicos.session.pressure-thresholds.v1", func(root *OutputSchemaNode) {
		property(root, "swap_out_thrash_mb_per_s").Schema = OutputSchemaNode{Type: OutputSchemaString}
	})
	mutate(sessionPressureDefaultRoot, func(root *OutputSchemaNode) {
		root.Properties = slices.DeleteFunc(root.Properties, func(p OutputSchemaProperty) bool { return p.Name == "readiness_scope" })
		root.Properties = slices.DeleteFunc(root.Properties, func(p OutputSchemaProperty) bool { return p.Name == "skipped_events" })
	})
	mutate("nicos.session.pressure-work-event.v1", func(root *OutputSchemaNode) {
		blocker := property(root, "blocker")
		blocker.Schema.Enum = slices.DeleteFunc(blocker.Schema.Enum, func(value string) bool { return value == "state_lock" })
	})
	mutate("nicos.session.pressure-io-result.v1", func(root *OutputSchemaNode) {
		scope := property(root, "output_scope")
		scope.Schema.Enum = slices.DeleteFunc(scope.Schema.Enum, func(value string) bool { return value == "persisted_lead" })
	})
	problems, _, _ := checkSessionPressureProducers(doc, producers)
	report := strings.Join(problems, "\n")
	for _, want := range []string{
		`nicos.session.pressure-work-review-signals.v1: sessionpressure.WorkReviewSignals.SwapThrashExternalBypasses (json "swap_thrash_external_bypasses") is not declared`,
		`nicos.session.pressure-work-swap-derate-cost.v1: "note" is required, but sessionpressure.WorkSwapDerateCost.Note has omitempty`,
		`nicos.session.pressure-doctor-host.v1: "ghost_field" is declared, but no producer emits it`,
		`nicos.session.pressure-thresholds.v1.swap_out_thrash_mb_per_s: declared string, but the producer emits number`,
		`nicos.session.pressure-result.v1: key "readiness_scope"`,
		`nicos.session.pressure-result.v1: key "skipped_events"`,
		`nicos.session.pressure-work-event.v1.blocker: enum lacks "state_lock", which constant sessionpressure.WorkBlockerStateLock emits`,
		`nicos.session.pressure-io-result.v1.output_scope: enum lacks "persisted_lead", which the envelope at`,
	} {
		if !strings.Contains(report, want) {
			t.Errorf("seeded drift not reported: %s\nreport:\n%s", want, report)
		}
	}
	if len(problems) != 8 {
		t.Errorf("want exactly the 8 seeded findings, got %d:\n%s", len(problems), report)
	}
}

var producerContractInputs struct {
	once      sync.Once
	producers []producerPackage
	err       error
}

// loadProducerContractInputs returns a fresh copy of the embedded schema
// document and type-checks the producer packages once per test binary.
func loadProducerContractInputs(t *testing.T) (SchemaDocument, []producerPackage) {
	t.Helper()
	doc := Document()
	moduleDir, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	producerContractInputs.once.Do(func() {
		producerContractInputs.producers, producerContractInputs.err = loadProducerPackages(moduleDir, sessionPressureProducerPackages)
	})
	if producerContractInputs.err != nil {
		t.Fatal(producerContractInputs.err)
	}
	return doc, producerContractInputs.producers
}

func checkSessionPressureProducers(doc SchemaDocument, producers []producerPackage) ([]string, int, map[string]bool) {
	checker := newProducerContractChecker(doc)
	for _, producer := range producers {
		checker.indexConstants(producer)
	}
	envelopes := 0
	for _, producer := range producers {
		envelopes += checker.scanEnvelopes(producer)
	}
	return checker.finish(), envelopes, checker.reached
}

// producerPackage is one type-checked producer package.
type producerPackage struct {
	path  string
	name  string
	fset  *token.FileSet
	files map[string]*ast.File
	info  *types.Info
	types *types.Package
}

type goListPackage struct {
	Dir             string            `json:"Dir"`
	ImportPath      string            `json:"ImportPath"`
	Name            string            `json:"Name"`
	Export          string            `json:"Export"`
	DepOnly         bool              `json:"DepOnly"`
	CompiledGoFiles []string          `json:"CompiledGoFiles"`
	ImportMap       map[string]string `json:"ImportMap"`
	Error           *struct {
		Err string `json:"Err"`
	} `json:"Error"`
}

// loadProducerPackages type-checks producer packages from source against the
// export data of their dependencies using only the standard library and
// `go list -json -compiled -export -deps`.
func loadProducerPackages(moduleDir string, patterns []string) ([]producerPackage, error) {
	return loadProducerPackagesWithEnv(moduleDir, patterns, nil, true)
}

func loadProducerPackagesWithEnv(moduleDir string, patterns []string, extraEnv []string, allowPrivateCacheRetry bool) ([]producerPackage, error) {
	args := append([]string{"list", "-json", "-compiled", "-export", "-deps"}, patterns...)
	cmd := exec.Command("go", args...)
	cmd.Dir = moduleDir
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("go %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}

	decoder := json.NewDecoder(&stdout)
	var allPkgs []goListPackage
	var targets []goListPackage
	for {
		var pkg goListPackage
		if err := decoder.Decode(&pkg); err != nil {
			if err == io.EOF {
				break
			}
			return nil, fmt.Errorf("decode go list output: %w", err)
		}
		if pkg.Error != nil {
			return nil, fmt.Errorf("go list %s: %s", pkg.ImportPath, pkg.Error.Err)
		}
		allPkgs = append(allPkgs, pkg)
		if !pkg.DepOnly {
			targets = append(targets, pkg)
		}
	}
	if len(targets) != len(patterns) {
		return nil, fmt.Errorf("load %v: got %d target packages", patterns, len(targets))
	}

	exports := make(map[string]string, len(allPkgs))
	missingFile := false
	for _, pkg := range allPkgs {
		if pkg.Export != "" {
			exports[pkg.ImportPath] = pkg.Export
			if _, statErr := os.Stat(pkg.Export); statErr != nil {
				missingFile = true
			}
		}
	}
	for _, pkg := range targets {
		for _, file := range pkg.CompiledGoFiles {
			fullPath := file
			if !filepath.IsAbs(fullPath) {
				fullPath = filepath.Join(pkg.Dir, fullPath)
			}
			if _, statErr := os.Stat(fullPath); statErr != nil {
				missingFile = true
			}
		}
	}
	if missingFile && allowPrivateCacheRetry {
		// Per-client GOCACHEPROG paths (such as gocache-lru clients/client-N)
		// can be reaped as soon as `go list` exits. Retry once with an isolated
		// disk cache so os.Open(exportFile) stays deterministic on every runner.
		tmpCache, cacheErr := os.MkdirTemp("", "outputcontract-gocache-*")
		if cacheErr == nil {
			defer os.RemoveAll(tmpCache)
			return loadProducerPackagesWithEnv(moduleDir, patterns, []string{"GOENV=off", "GOCACHEPROG=", "GOCACHE=" + tmpCache}, false)
		}
	}

	fset := token.NewFileSet()
	producers := make([]producerPackage, 0, len(targets))
	for _, pkg := range targets {
		producer := producerPackage{
			path:  pkg.ImportPath,
			name:  pkg.Name,
			fset:  fset,
			files: map[string]*ast.File{},
			info: &types.Info{
				Types: map[ast.Expr]types.TypeAndValue{},
				Defs:  map[*ast.Ident]types.Object{},
				Uses:  map[*ast.Ident]types.Object{},
			},
		}
		syntax := make([]*ast.File, 0, len(pkg.CompiledGoFiles))
		for _, rawPath := range pkg.CompiledGoFiles {
			fullPath := rawPath
			if !filepath.IsAbs(fullPath) {
				fullPath = filepath.Join(pkg.Dir, fullPath)
			}
			file, err := parser.ParseFile(fset, fullPath, nil, parser.SkipObjectResolution)
			if err != nil {
				return nil, err
			}
			fileKey := filepath.Base(fullPath)
			if filepath.Dir(fullPath) != pkg.Dir {
				fileKey = fullPath
			}
			producer.files[fileKey] = file
			syntax = append(syntax, file)
		}
		imports := pkg.ImportMap
		lookup := func(path string) (io.ReadCloser, error) {
			if resolved, ok := imports[path]; ok {
				path = resolved
			}
			exportFile, ok := exports[path]
			if !ok {
				return nil, fmt.Errorf("no export data for %s", path)
			}
			return os.Open(exportFile)
		}
		checker := types.Config{Importer: importer.ForCompiler(fset, "gc", lookup), FakeImportC: true}
		checked, err := checker.Check(pkg.ImportPath, fset, syntax, producer.info)
		if err != nil {
			return nil, fmt.Errorf("type-check %s: %w", pkg.ImportPath, err)
		}
		producer.types = checked
		producers = append(producers, producer)
	}
	return producers, nil
}

type producerContractChecker struct {
	schemas map[string]OutputSchemaNode
	// visited stops recursion per (Go type, schema) pair.
	visited map[string]bool
	// objects holds every object schema location the walk checked, named by
	// schema ID or by an inline path below one.
	objects map[string]OutputSchemaNode
	// emitted holds, per object location, the property names some producer
	// emits. A declaration must cover the union across producers.
	emitted  map[string]map[string]bool
	reached  map[string]bool
	problems map[string]bool
	// opaque holds locations whose producer value is untyped (any or
	// map[string]any), so this test cannot check them.
	opaque map[string]string
	// constants holds, per named string type, the values of its declared
	// constants. Each value must be in the enum of every location the type
	// fills, except a location in sessionPressureNarrowedEnums.
	constants map[string][]producerConstant
	narrowed  map[string]bool
	// assigned holds, per variable, the constant strings the package assigns
	// to it, so `scope := "live"; payload["scope"] = scope` is checked too.
	assigned map[types.Object][]string
}

// sessionPressureOpaqueValues lists untyped producer values with the reason
// each one stays unchecked. Any other untyped value fails the test: type it
// in the producer or declare it here with a reason.
var sessionPressureOpaqueValues = map[string]string{
	"nicos.session.pressure-audit-category.v1.metrics": "per-category audit metrics mix booleans, numbers, and strings under " +
		"category-specific keys; the output schema IR has no open-value type, " +
		"so audit --full metrics stay unvalidated until the IR gains one",
}

// sessionPressureNarrowedEnums lists enum locations that declare fewer values
// than the constants of their Go type, because the producer rejects the rest
// before it stores or emits the value. Each entry names that validation.
var sessionPressureNarrowedEnums = map[string]string{
	"nicos.session.pressure-policy.v1.block_new_at": "policy validation accepts only red or critical " +
		"(sessionpressure/policy.go, BlockNewAt check)",
	"nicos.session.pressure-storage-policy.v1.block_new_at": "storage policy validation accepts only red or critical " +
		"(sessionpressure/policy.go, storage BlockNewAt check)",
	"nicos.session.pressure-cleanup-policy.v1.trigger_level": "cleanup policy validation accepts only red or critical " +
		"(internal/hostcleanup/types.go and the helper's cleanup bridge)",
}

// sessionPressureEmitFunction is the producer's only JSON writer. Every call
// must pass an envelope this test checks, so a payload built without an
// "action" key cannot escape the scan.
const sessionPressureEmitFunction = "emitPressure"

// sessionPressureEnvelopeBuilders are producer functions that return an
// envelope literal checked in their own package.
var sessionPressureEnvelopeBuilders = map[string]bool{"RescheduleWork": true, "pressureSelfTestPayload": true}

func newProducerContractChecker(doc SchemaDocument) *producerContractChecker {
	schemas := make(map[string]OutputSchemaNode, len(doc.Schemas))
	for _, schema := range doc.Schemas {
		schemas[schema.ID] = schema.Root
	}
	return &producerContractChecker{
		schemas:   schemas,
		visited:   map[string]bool{},
		objects:   map[string]OutputSchemaNode{},
		emitted:   map[string]map[string]bool{},
		reached:   map[string]bool{},
		problems:  map[string]bool{},
		opaque:    map[string]string{},
		constants: map[string][]producerConstant{},
		narrowed:  map[string]bool{},
		assigned:  map[types.Object][]string{},
	}
}

type producerConstant struct {
	name  string
	value string
}

// indexConstants records the string constants of every named string type the
// package declares, exported or not.
func (checker *producerContractChecker) indexConstants(pkg producerPackage) {
	scope := pkg.types.Scope()
	for _, name := range scope.Names() {
		object, ok := scope.Lookup(name).(*types.Const)
		if !ok || object.Val().Kind() != constant.String {
			continue
		}
		named, ok := types.Unalias(object.Type()).(*types.Named)
		if !ok {
			continue
		}
		key := types.TypeString(named, nil)
		checker.constants[key] = append(checker.constants[key], producerConstant{
			name: pkg.name + "." + name, value: constant.StringVal(object.Val()),
		})
	}
	record := func(target *ast.Ident, value ast.Expr) {
		object := pkg.info.ObjectOf(target)
		typed, ok := pkg.info.Types[value]
		if object == nil || !ok || typed.Value == nil || typed.Value.Kind() != constant.String {
			return
		}
		checker.assigned[object] = append(checker.assigned[object], constant.StringVal(typed.Value))
	}
	for _, file := range pkg.files {
		ast.Inspect(file, func(node ast.Node) bool {
			switch node := node.(type) {
			case *ast.AssignStmt:
				if len(node.Lhs) != len(node.Rhs) {
					return true
				}
				for index, left := range node.Lhs {
					if ident, ok := left.(*ast.Ident); ok {
						record(ident, node.Rhs[index])
					}
				}
			case *ast.ValueSpec:
				if len(node.Names) != len(node.Values) {
					return true
				}
				for index, name := range node.Names {
					record(name, node.Values[index])
				}
			}
			return true
		})
	}
}

// checkEnum reports a producer string value that the declared enum lacks.
func (checker *producerContractChecker) checkEnum(node OutputSchemaNode, location, value, source string) {
	if len(node.Enum) == 0 || slices.Contains(node.Enum, value) {
		return
	}
	checker.report("%s: enum lacks %q, which %s emits; add it to the enum", location, value, source)
}

func (checker *producerContractChecker) report(format string, args ...any) {
	checker.problems[fmt.Sprintf(format, args...)] = true
}

func (checker *producerContractChecker) markEmitted(location string, node OutputSchemaNode, name string) {
	checker.objects[location] = node
	if checker.emitted[location] == nil {
		checker.emitted[location] = map[string]bool{}
	}
	checker.emitted[location][name] = true
}

// scanEnvelopes checks every result envelope in the package's non-test files
// and returns how many it found.
func (checker *producerContractChecker) scanEnvelopes(pkg producerPackage) int {
	count := 0
	names := make([]string, 0, len(pkg.files))
	for name := range pkg.files {
		if !strings.HasSuffix(name, "_test.go") {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		rootID := sessionPressureEnvelopeRoots[pkg.name+"/"+name]
		if rootID == "" {
			rootID = sessionPressureDefaultRoot
		}
		root := OutputSchemaNode{Ref: rootID}
		envelopeVars := map[types.Object]bool{}
		ast.Inspect(pkg.files[name], func(node ast.Node) bool {
			switch node := node.(type) {
			case *ast.CallExpr:
				checker.checkEnvelopeHelper(pkg, root, rootID, node, envelopeVars, map[types.Object]bool{})
				if ident, ok := node.Fun.(*ast.Ident); ok && ident.Name == sessionPressureEmitFunction && len(node.Args) >= 2 {
					if !isCheckedEnvelope(pkg.info, node.Args[1], envelopeVars) {
						checker.report("%s: %s passes a payload this test cannot see; build it as a map[string]any literal with an \"action\" key",
							rootID, pkg.fset.Position(node.Args[1].Pos()))
					}
				}
			case *ast.AssignStmt:
				for position, right := range node.Rhs {
					// `payload := map...{}` pairs sides; `result, err := Builder()`
					// binds the first result.
					target := position
					if len(node.Rhs) == 1 {
						target = 0
					}
					if target >= len(node.Lhs) {
						continue
					}
					ident, ok := node.Lhs[target].(*ast.Ident)
					if !ok {
						continue
					}
					object := pkg.info.ObjectOf(ident)
					if object == nil {
						continue
					}
					literal, isLiteral := right.(*ast.CompositeLit)
					call, isCall := right.(*ast.CallExpr)
					if (isLiteral && isEnvelopeLiteral(pkg.info, literal)) || (isCall && isEnvelopeBuilderCall(call)) {
						envelopeVars[object] = true
					}
				}
				for position, left := range node.Lhs {
					index, ok := left.(*ast.IndexExpr)
					if !ok || position >= len(node.Rhs) {
						continue
					}
					ident, ok := index.X.(*ast.Ident)
					if !ok || !envelopeVars[pkg.info.ObjectOf(ident)] {
						continue
					}
					key, ok := stringLiteral(index.Index)
					if !ok {
						checker.report("%s: envelope key at %s is not a string literal", rootID, pkg.fset.Position(index.Pos()))
						continue
					}
					checker.checkKey(pkg, root, rootID, key, node.Rhs[position])
				}
			case *ast.CompositeLit:
				if isEnvelopeLiteral(pkg.info, node) {
					count++
					checker.checkLiteral(pkg, root, rootID, node)
					return false
				}
			}
			return true
		})
	}
	return count
}

// checkEnvelopeHelper follows same-package calls that receive a checked
// envelope. Mutations through map parameters are part of the emitted contract,
// including diagnostics that are absent on healthy histories.
func (checker *producerContractChecker) checkEnvelopeHelper(pkg producerPackage, root OutputSchemaNode, rootID string, call *ast.CallExpr, envelopes map[types.Object]bool, visited map[types.Object]bool) {
	name, ok := call.Fun.(*ast.Ident)
	if !ok {
		return
	}
	function := pkg.info.ObjectOf(name)
	if function == nil || visited[function] {
		return
	}
	var declaration *ast.FuncDecl
	for _, file := range pkg.files {
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && pkg.info.ObjectOf(fn.Name) == function {
				declaration = fn
			}
		}
	}
	if declaration == nil || declaration.Body == nil {
		return
	}
	params := map[types.Object]bool{}
	position := 0
	for _, field := range declaration.Type.Params.List {
		for _, param := range field.Names {
			if position < len(call.Args) && isCheckedEnvelope(pkg.info, call.Args[position], envelopes) {
				params[pkg.info.ObjectOf(param)] = true
			}
			position++
		}
	}
	if len(params) == 0 {
		return
	}
	visited[function] = true
	defer delete(visited, function)
	ast.Inspect(declaration.Body, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.CallExpr:
			checker.checkEnvelopeHelper(pkg, root, rootID, node, params, visited)
		case *ast.AssignStmt:
			for i, left := range node.Lhs {
				index, ok := left.(*ast.IndexExpr)
				if !ok || i >= len(node.Rhs) {
					continue
				}
				ident, ok := index.X.(*ast.Ident)
				if !ok || !params[pkg.info.ObjectOf(ident)] {
					continue
				}
				key, ok := stringLiteral(index.Index)
				if !ok {
					checker.report("%s: envelope key at %s is not a string literal", rootID, pkg.fset.Position(index.Pos()))
					continue
				}
				checker.checkKey(pkg, root, rootID, key, node.Rhs[i])
			}
		}
		return true
	})
}

// isCheckedEnvelope reports whether an emit argument is an envelope the scan
// checks: an envelope literal, a variable bound to one, or a builder result.
func isCheckedEnvelope(info *types.Info, argument ast.Expr, envelopeVars map[types.Object]bool) bool {
	switch argument := argument.(type) {
	case *ast.CompositeLit:
		return isEnvelopeLiteral(info, argument)
	case *ast.Ident:
		return envelopeVars[info.ObjectOf(argument)]
	case *ast.CallExpr:
		return isEnvelopeBuilderCall(argument)
	}
	return false
}

func isEnvelopeBuilderCall(call *ast.CallExpr) bool {
	switch function := call.Fun.(type) {
	case *ast.Ident:
		return sessionPressureEnvelopeBuilders[function.Name]
	case *ast.SelectorExpr:
		return sessionPressureEnvelopeBuilders[function.Sel.Name]
	}
	return false
}

func isEnvelopeLiteral(info *types.Info, literal *ast.CompositeLit) bool {
	if !isStringAnyMap(info.TypeOf(literal)) {
		return false
	}
	for _, element := range literal.Elts {
		if pair, ok := element.(*ast.KeyValueExpr); ok {
			if key, ok := stringLiteral(pair.Key); ok && key == "action" {
				return true
			}
		}
	}
	return false
}

func isStringAnyMap(typ types.Type) bool {
	if typ == nil {
		return false
	}
	mapType, ok := typ.Underlying().(*types.Map)
	if !ok {
		return false
	}
	key, ok := mapType.Key().Underlying().(*types.Basic)
	if !ok || key.Kind() != types.String {
		return false
	}
	_, isInterface := mapType.Elem().Underlying().(*types.Interface)
	return isInterface
}

func stringLiteral(expression ast.Expr) (string, bool) {
	literal, ok := expression.(*ast.BasicLit)
	if !ok || literal.Kind != token.STRING {
		return "", false
	}
	value, err := strconv.Unquote(literal.Value)
	return value, err == nil
}

// checkLiteral checks a map[string]any literal against an object schema.
func (checker *producerContractChecker) checkLiteral(pkg producerPackage, node OutputSchemaNode, location string, literal *ast.CompositeLit) {
	for _, element := range literal.Elts {
		pair, ok := element.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := stringLiteral(pair.Key)
		if !ok {
			checker.report("%s: map key at %s is not a string literal", location, pkg.fset.Position(pair.Pos()))
			continue
		}
		checker.checkKey(pkg, node, location, key, pair.Value)
	}
}

// checkKey checks one emitted key and its value expression.
func (checker *producerContractChecker) checkKey(pkg producerPackage, node OutputSchemaNode, location, key string, value ast.Expr) {
	node, location, ok := checker.resolve(node, location)
	if !ok {
		return
	}
	if node.Type != OutputSchemaObject {
		checker.report("%s: is %s, but %s emits key %q into it", location, node.Type, pkg.fset.Position(value.Pos()), key)
		return
	}
	checker.markEmitted(location, node, key)
	valueType := pkg.info.TypeOf(value)
	property, declared := findProperty(node, key)
	if !declared {
		if node.AdditionalProperties != nil {
			checker.walkValue(pkg, *node.AdditionalProperties, location+".*", value)
			return
		}
		checker.report("%s: key %q (%s at %s) is not declared; add property %s with schema %s to outputcontract/schemas.json",
			location, key, typeLabel(valueType), pkg.fset.Position(value.Pos()), key, suggestSchema(valueType))
		return
	}
	if mayBeNull(valueType) && !property.Schema.Nullable {
		checker.report("%s.%s: %s emits a %s that can be nil, so JSON can carry null; declare `nullable: true` or emit a value",
			location, key, pkg.fset.Position(value.Pos()), typeLabel(valueType))
	}
	checker.walkValue(pkg, property.Schema, location+"."+key, value)
}

// mayBeNull reports whether a map-literal value of this type can encode as
// null. Slices and maps are excluded because producers often normalize them.
func mayBeNull(typ types.Type) bool {
	if typ == nil {
		return false
	}
	if basic, ok := typ.(*types.Basic); ok && basic.Kind() == types.UntypedNil {
		return true
	}
	_, isPointer := typ.Underlying().(*types.Pointer)
	return isPointer
}

func (checker *producerContractChecker) walkValue(pkg producerPackage, node OutputSchemaNode, location string, value ast.Expr) {
	if literal, ok := value.(*ast.CompositeLit); ok && isStringAnyMap(pkg.info.TypeOf(literal)) {
		resolved, resolvedLocation, ok := checker.resolve(node, location)
		if !ok {
			return
		}
		checker.checkLiteral(pkg, resolved, resolvedLocation, literal)
		return
	}
	if resolved, resolvedLocation, ok := checker.resolve(node, location); ok && resolved.Type == OutputSchemaString && len(resolved.Enum) > 0 {
		source := "the envelope at " + pkg.fset.Position(value.Pos()).String()
		if typed, ok := pkg.info.Types[value]; ok && typed.Value != nil && typed.Value.Kind() == constant.String {
			checker.checkEnum(resolved, resolvedLocation, constant.StringVal(typed.Value), source)
		} else if ident, ok := value.(*ast.Ident); ok {
			for _, assigned := range checker.assigned[pkg.info.ObjectOf(ident)] {
				checker.checkEnum(resolved, resolvedLocation, assigned, source+" (through "+ident.Name+")")
			}
		}
	}
	checker.walkType(pkg.info.TypeOf(value), node, location)
}

// resolve follows refs; the location becomes the schema ID it lands on.
func (checker *producerContractChecker) resolve(node OutputSchemaNode, location string) (OutputSchemaNode, string, bool) {
	for depth := 0; node.Ref != ""; depth++ {
		next, ok := checker.schemas[node.Ref]
		if !ok || depth > 32 {
			checker.report("%s: unresolved schema ref %q", location, node.Ref)
			return OutputSchemaNode{}, "", false
		}
		location = node.Ref
		checker.reached[location] = true
		node = next
	}
	return node, location, true
}

func typeLabel(typ types.Type) string {
	if typ == nil {
		return "untyped"
	}
	return types.TypeString(typ, func(pkg *types.Package) string { return pkg.Name() })
}

func (checker *producerContractChecker) walkType(typ types.Type, node OutputSchemaNode, location string) {
	if typ == nil {
		return
	}
	if basic, ok := typ.(*types.Basic); ok && basic.Kind() == types.UntypedNil {
		return
	}
	viaRef := node.Ref != ""
	node, location, ok := checker.resolve(node, location)
	if !ok {
		return
	}
	for {
		pointer, ok := types.Unalias(typ).(*types.Pointer)
		if !ok {
			break
		}
		typ = pointer.Elem()
	}
	if viaRef {
		visitKey := types.TypeString(typ, nil) + "|" + location
		if checker.visited[visitKey] {
			return
		}
		checker.visited[visitKey] = true
	}
	if named, ok := types.Unalias(typ).(*types.Named); ok && named.Obj().Pkg() != nil {
		switch named.Obj().Pkg().Path() + "." + named.Obj().Name() {
		case "time.Time":
			checker.expect(node, location, typ, OutputSchemaString)
			return
		case "encoding/json.RawMessage", "encoding/json.Number":
			return
		}
	}
	if hasMethod(typ, "MarshalJSON") {
		// The producer's marshalers normalize zero values and then marshal
		// the struct's own fields through a local alias type, so the struct
		// fields remain the wire shape. A marshaler on a non-struct type has
		// an unknown shape.
		if _, isStruct := typ.Underlying().(*types.Struct); !isStruct {
			return
		}
	} else if hasMethod(typ, "MarshalText") {
		checker.expect(node, location, typ, OutputSchemaString)
		return
	}
	switch underlying := typ.Underlying().(type) {
	case *types.Interface:
		checker.opaque[location] = typeLabel(typ)
	case *types.Struct:
		if checker.expect(node, location, typ, OutputSchemaObject) {
			checker.walkStruct(typ, underlying, node, location)
		}
	case *types.Map:
		if _, isInterface := underlying.Elem().Underlying().(*types.Interface); isInterface {
			checker.opaque[location] = typeLabel(typ)
			return
		}
		if !checker.expect(node, location, typ, OutputSchemaObject) {
			return
		}
		if node.AdditionalProperties == nil {
			checker.report("%s: is a closed object, but %s has dynamic keys; declare `additional_properties: %s`",
				location, typeLabel(typ), suggestSchema(underlying.Elem()))
			return
		}
		checker.walkType(underlying.Elem(), *node.AdditionalProperties, location+".*")
	case *types.Slice:
		if isByte(underlying.Elem()) {
			checker.expect(node, location, typ, OutputSchemaString)
			return
		}
		if checker.expect(node, location, typ, OutputSchemaArray) && node.Items != nil {
			checker.walkType(underlying.Elem(), *node.Items, location+"[]")
		}
	case *types.Array:
		if checker.expect(node, location, typ, OutputSchemaArray) && node.Items != nil {
			checker.walkType(underlying.Elem(), *node.Items, location+"[]")
		}
	case *types.Basic:
		switch {
		case underlying.Info()&types.IsBoolean != 0:
			checker.expect(node, location, typ, OutputSchemaBoolean)
		case underlying.Info()&types.IsString != 0:
			if checker.expect(node, location, typ, OutputSchemaString) {
				for _, declared := range checker.constants[types.TypeString(typ, nil)] {
					if _, narrowed := sessionPressureNarrowedEnums[location]; narrowed && !slices.Contains(node.Enum, declared.value) {
						checker.narrowed[location] = true
						continue
					}
					checker.checkEnum(node, location, declared.value, "constant "+declared.name)
				}
			}
		case underlying.Info()&types.IsInteger != 0:
			if node.Type != OutputSchemaNumber {
				checker.expect(node, location, typ, OutputSchemaInteger)
			}
		case underlying.Info()&types.IsFloat != 0:
			checker.expect(node, location, typ, OutputSchemaNumber)
		}
	}
}

func (checker *producerContractChecker) expect(node OutputSchemaNode, location string, typ types.Type, want OutputSchemaType) bool {
	if node.Type == want {
		return true
	}
	checker.report("%s: declared %s, but the producer emits %s (%s); use `%s`",
		location, node.Type, want, typeLabel(typ), suggestSchema(typ))
	return false
}

type producerJSONField struct {
	name      string
	goName    string
	typ       types.Type
	omitEmpty bool
}

func (checker *producerContractChecker) walkStruct(owner types.Type, structure *types.Struct, node OutputSchemaNode, location string) {
	checker.objects[location] = node
	byName := map[string]producerJSONField{}
	for _, field := range jsonFields(structure) {
		byName[field.name] = field
		checker.markEmitted(location, node, field.name)
		property, declared := findProperty(node, field.name)
		if !declared {
			if node.AdditionalProperties != nil {
				checker.walkType(field.typ, *node.AdditionalProperties, location+".*")
				continue
			}
			required := ""
			if !field.omitEmpty {
				required = "required: true, "
			}
			checker.report("%s: %s.%s (json %q) is not declared; add property %s (%sschema %s) to outputcontract/schemas.json",
				location, typeLabel(owner), field.goName, field.name, field.name, required, suggestSchema(field.typ))
			continue
		}
		checker.walkType(field.typ, property.Schema, location+"."+field.name)
	}
	for _, property := range node.Properties {
		if !property.Required {
			continue
		}
		field, emitted := byName[property.Name]
		switch {
		case !emitted:
			checker.report("%s: %q is required, but %s never emits it; make it optional", location, property.Name, typeLabel(owner))
		case field.omitEmpty:
			checker.report("%s: %q is required, but %s.%s has omitempty, so a zero value drops it; make it optional", location, property.Name, typeLabel(owner), field.goName)
		}
	}
}

// jsonFields lists the fields encoding/json serializes, flattening embedded
// structs without a JSON name.
func jsonFields(structure *types.Struct) []producerJSONField {
	fields := make([]producerJSONField, 0, structure.NumFields())
	for index := range structure.NumFields() {
		field := structure.Field(index)
		tag := reflect.StructTag(structure.Tag(index)).Get("json")
		if tag == "-" {
			continue
		}
		name, options, _ := strings.Cut(tag, ",")
		if field.Embedded() && name == "" {
			embedded := field.Type()
			if pointer, ok := embedded.(*types.Pointer); ok {
				embedded = pointer.Elem()
			}
			if inner, ok := embedded.Underlying().(*types.Struct); ok {
				fields = append(fields, jsonFields(inner)...)
				continue
			}
		}
		if !field.Exported() {
			continue
		}
		if name == "" {
			name = field.Name()
		}
		optionList := strings.Split(options, ",")
		fields = append(fields, producerJSONField{
			name: name, goName: field.Name(), typ: field.Type(),
			omitEmpty: slices.Contains(optionList, "omitempty") || slices.Contains(optionList, "omitzero"),
		})
	}
	return fields
}

func findProperty(node OutputSchemaNode, name string) (OutputSchemaProperty, bool) {
	for _, property := range node.Properties {
		if property.Name == name {
			return property, true
		}
	}
	return OutputSchemaProperty{}, false
}

func hasMethod(typ types.Type, name string) bool {
	for _, candidate := range []types.Type{typ, types.NewPointer(typ)} {
		methods := types.NewMethodSet(candidate)
		for index := range methods.Len() {
			if methods.At(index).Obj().Name() == name {
				return true
			}
		}
	}
	return false
}

func isByte(typ types.Type) bool {
	basic, ok := typ.Underlying().(*types.Basic)
	return ok && basic.Kind() == types.Byte
}

// suggestSchema renders the schema expression a declaration needs for a Go type.
func suggestSchema(typ types.Type) string {
	if typ == nil {
		return "{type: object}"
	}
	for {
		pointer, ok := types.Unalias(typ).(*types.Pointer)
		if !ok {
			break
		}
		typ = pointer.Elem()
	}
	if named, ok := types.Unalias(typ).(*types.Named); ok && named.Obj().Pkg() != nil {
		if named.Obj().Pkg().Path()+"."+named.Obj().Name() == "time.Time" {
			return "{type: string}"
		}
	}
	switch underlying := typ.Underlying().(type) {
	case *types.Struct:
		return "{ref: nicos.session.pressure-" + kebabTypeName(typ) + ".v1}"
	case *types.Map:
		return "{type: object, additional_properties: " + suggestSchema(underlying.Elem()) + "}"
	case *types.Slice:
		if isByte(underlying.Elem()) {
			return "{type: string}"
		}
		return "{type: array, items: " + suggestSchema(underlying.Elem()) + "}"
	case *types.Basic:
		switch {
		case underlying.Info()&types.IsBoolean != 0:
			return "{type: boolean}"
		case underlying.Info()&types.IsString != 0:
			return "{type: string}"
		case underlying.Info()&types.IsInteger != 0:
			return "{type: integer}"
		case underlying.Info()&types.IsFloat != 0:
			return "{type: number}"
		}
	}
	return "{type: object}"
}

// kebabTypeName turns WorkLeaseCPUStats into work-lease-cpu-stats.
func kebabTypeName(typ types.Type) string {
	named, ok := types.Unalias(typ).(*types.Named)
	if !ok {
		return "anonymous"
	}
	runes := []rune(named.Obj().Name())
	var builder strings.Builder
	for index, r := range runes {
		if unicode.IsUpper(r) && index > 0 {
			previousLower := unicode.IsLower(runes[index-1]) || unicode.IsDigit(runes[index-1])
			acronymEnds := index+1 < len(runes) && unicode.IsUpper(runes[index-1]) && unicode.IsLower(runes[index+1])
			if previousLower || acronymEnds {
				builder.WriteByte('-')
			}
		}
		builder.WriteRune(unicode.ToLower(r))
	}
	return builder.String()
}

// finish adds stale-declaration findings and returns sorted problems.
func (checker *producerContractChecker) finish() []string {
	for location, node := range checker.objects {
		emitted := checker.emitted[location]
		for _, property := range node.Properties {
			if !emitted[property.Name] {
				checker.report("%s: %q is declared, but no producer emits it; remove it or restore the field", location, property.Name)
			}
		}
	}
	for location, label := range checker.opaque {
		if _, allowed := sessionPressureOpaqueValues[location]; !allowed {
			checker.report("%s: the producer emits an untyped %s, so its shape is unchecked; give it a Go type or list it in sessionPressureOpaqueValues with a reason", location, label)
		}
	}
	for location := range sessionPressureOpaqueValues {
		if _, seen := checker.opaque[location]; !seen {
			checker.report("%s: listed in sessionPressureOpaqueValues, but the producer value is typed now; remove the entry", location)
		}
	}
	for location := range sessionPressureNarrowedEnums {
		if !checker.narrowed[location] {
			checker.report("%s: listed in sessionPressureNarrowedEnums, but its enum covers every constant now; remove the entry", location)
		}
	}
	problems := make([]string, 0, len(checker.problems))
	for problem := range checker.problems {
		problems = append(problems, problem)
	}
	sort.Strings(problems)
	return problems
}
