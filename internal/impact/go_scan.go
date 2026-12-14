package impact

import (
	"context"
	"fmt"
	"go/ast"
	"go/build"
	"go/constant"
	"go/parser"
	"go/scanner"
	"go/token"
	"go/types"
	"io"
	"maps"
	"net/url"
	"path"
	"slices"
	"strings"

	"docreview/internal/contract"
	"docreview/internal/document"
	"docreview/internal/patch"
)

type inputFile struct {
	name string
	text string
	tree *ast.File
}

type analysis struct {
	fset     *token.FileSet
	info     types.Info
	origins  map[types.Object]bool
	uses     map[types.Object]int
	marshal  map[types.Object]ast.Expr
	unstable map[types.Object]bool
	locals   map[types.Object]ast.Expr
	structs  map[*types.TypeName]*ast.TypeSpec
	coverage packageCoverage
}

type packageCoverage struct {
	whole      bool
	incomplete bool
	otherNames map[string]bool
}

func (c *packageCoverage) addExcluded(text string) {
	if c.otherNames == nil {
		c.otherNames = make(map[string]bool)
	}
	fset := token.NewFileSet()
	file := fset.AddFile("", -1, len(text))
	var lexer scanner.Scanner
	lexer.Init(file, []byte(text), nil, 0)
	for {
		_, tok, lit := lexer.Scan()
		if tok == token.EOF {
			return
		}
		if tok == token.IDENT {
			c.otherNames[lit] = true
		}
	}
}

func scan(ctx context.Context, c Consumer, tree goSnapshot, standard types.Importer, doc *contract.Document,
	changes map[string][]contract.Change, result ConsumerReport, buildContext build.Context, generatePatch bool) (ConsumerReport, error) {
	names, err := tree.Go(c.Roots)
	if err != nil {
		return result, err
	}
	fset := token.NewFileSet()
	groups := make(map[string][]inputFile)
	coverage := make(map[string]*packageCoverage)
	result.MatchedOperations = make(map[string]int)
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		dir := path.Dir(name)
		scope := coverage[dir]
		if scope == nil {
			scope = &packageCoverage{whole: slices.ContainsFunc(c.Roots, func(root string) bool {
				return root == "." || dir == root || strings.HasPrefix(dir, root+"/")
			})}
			coverage[dir] = scope
		}
		isTest := strings.HasSuffix(name, "_test.go")
		data, err := tree.Read(name)
		if err != nil {
			if isTest {
				scope.incomplete = true
				result.Warnings = append(result.Warnings, fmt.Sprintf("%s: unable to check type references: %v", name, err))
				continue
			}
			return result, err
		}
		text := string(data)
		if isTest {
			scope.addExcluded(text)
			continue
		}
		buildContext.OpenFile = func(string) (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(text)), nil }
		applicable, err := buildContext.MatchFile(".", path.Base(name))
		if err != nil {
			scope.incomplete = true
			result.Warnings = append(result.Warnings, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		if !applicable {
			scope.addExcluded(text)
			continue
		}
		file, err := parser.ParseFile(fset, name, text, parser.SkipObjectResolution)
		if err != nil {
			scope.incomplete = true
			result.Warnings = append(result.Warnings, fmt.Sprintf("%s: file could not be parsed: %v", name, err))
			continue
		}
		result.Files++
		key := dir + ":" + file.Name.Name
		groups[key] = append(groups[key], inputFile{name, text, file})
	}
	if result.Files == 0 {
		result.Warnings = append(result.Warnings, "未扫描到适用的 Go 源文件")
	}
	var diffs strings.Builder
	for _, key := range slices.Sorted(maps.Keys(groups)) {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		files := groups[key]
		a, typeErr := analyzePackage(key, files, fset, standard, c, *coverage[path.Dir(files[0].name)], types.SizesFor("gc", buildContext.GOARCH))
		if typeErr != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("%s: %v", key, typeErr))
		}
		fileEdits := make(map[string][]patch.Edit)
		for _, file := range files {
			ast.Inspect(file.tree, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok || ctx.Err() != nil {
					return true
				}
				op, body, origin := a.matchRequest(call, c, doc)
				if op == "" {
					return true
				}
				result.Requests++
				if len(changes[op]) == 0 {
					return true
				}
				result.ChangedRequests++
				result.MatchedOperations[op]++
				literal := a.requestLiteral(body)
				affected, replacements, evidence := a.evaluate(literal, changes[op])
				if len(affected) == 0 {
					return true
				}
				if typeErr != nil {
					evidence = "所在包类型检查不完整"
				}
				finding := Finding{
					File: file.name, Line: fset.Position(call.Pos()).Line, Operation: op,
					Status: Manual, Evidence: origin + " · " + evidence, Changes: affected,
				}
				if generatePatch && typeErr == nil && len(replacements) > 0 {
					finding.Status = PatchReady
					for _, replacement := range replacements {
						fileEdits[replacement.file] = append(fileEdits[replacement.file], replacement.Edit)
					}
				}
				result.Findings = append(result.Findings, finding)
				return true
			})
		}
		for _, file := range files {
			edits := fileEdits[file.name]
			if len(edits) == 0 {
				continue
			}
			slices.SortFunc(edits, func(a, b patch.Edit) int { return a.Start - b.Start })
			updated, err := patch.Apply(file.text, edits)
			if err != nil {
				return result, fmt.Errorf("%s: %w", file.name, err)
			}
			if _, err := parser.ParseFile(token.NewFileSet(), file.name, updated, parser.SkipObjectResolution); err != nil {
				return result, fmt.Errorf("generated patch for %s has invalid Go syntax: %w", file.name, err)
			}
			diff, err := patch.Unified(file.name, file.text, updated)
			if err != nil {
				return result, err
			}
			diffs.WriteString(diff)
		}
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	result.Patch = diffs.String()
	return result, nil
}

func analyzePackage(name string, files []inputFile, fset *token.FileSet, standard types.Importer, c Consumer, coverage packageCoverage, sizes types.Sizes) (*analysis, error) {
	a := &analysis{
		fset: fset, info: types.Info{
			Types: make(map[ast.Expr]types.TypeAndValue), Uses: make(map[*ast.Ident]types.Object),
			Defs: make(map[*ast.Ident]types.Object),
		},
		origins: make(map[types.Object]bool), uses: make(map[types.Object]int),
		marshal: make(map[types.Object]ast.Expr), unstable: make(map[types.Object]bool),
		locals: make(map[types.Object]ast.Expr), structs: make(map[*types.TypeName]*ast.TypeSpec), coverage: coverage,
	}
	asts := make([]*ast.File, 0, len(files))
	for _, file := range files {
		asts = append(asts, file.tree)
	}
	config := types.Config{Importer: standard, Sizes: sizes, Error: func(error) {}}
	_, err := config.Check(name, fset, asts, &a.info)
	for _, obj := range a.info.Uses {
		a.uses[obj]++
	}
	for _, tree := range asts {
		ast.Inspect(tree, func(node ast.Node) bool {
			switch n := node.(type) {
			case *ast.TypeSpec:
				if _, ok := ast.Unparen(n.Type).(*ast.StructType); ok && !n.Assign.IsValid() && n.TypeParams == nil {
					if obj, ok := a.info.Defs[n.Name].(*types.TypeName); ok {
						a.structs[obj] = n
					}
				}
			case *ast.FuncType:
				if n.Params != nil {
					for _, field := range n.Params.List {
						for _, id := range field.Names {
							if obj := a.info.Defs[id]; obj != nil && slices.Contains(c.OriginParams, id.Name) &&
								types.Identical(obj.Type(), types.Typ[types.String]) {
								a.origins[obj] = true
							}
						}
					}
				}
			case *ast.AssignStmt:
				for _, lhs := range n.Lhs {
					a.markUnstable(lhs)
				}
				if n.Tok == token.DEFINE && len(n.Rhs) == 1 && len(n.Lhs) == 1 {
					if id, ok := n.Lhs[0].(*ast.Ident); ok {
						if obj := a.info.Defs[id]; obj != nil {
							a.locals[obj] = n.Rhs[0]
						}
					}
				}
				if n.Tok == token.DEFINE && len(n.Rhs) == 1 && len(n.Lhs) == 2 {
					call, ok := ast.Unparen(n.Rhs[0]).(*ast.CallExpr)
					id, idOK := n.Lhs[0].(*ast.Ident)
					if ok && idOK && len(call.Args) == 1 && a.packageFunction(call.Fun, "encoding/json", "Marshal") {
						if obj := a.info.Defs[id]; obj != nil {
							a.marshal[obj] = call.Args[0]
						}
					}
				}
			case *ast.UnaryExpr:
				if n.Op == token.AND {
					a.markUnstable(n.X)
				}
			case *ast.RangeStmt:
				if n.Tok == token.ASSIGN {
					a.markUnstable(n.Key)
					a.markUnstable(n.Value)
				}
			}
			return true
		})
	}
	return a, err
}

func (a *analysis) markUnstable(expr ast.Expr) {
	if id, ok := ast.Unparen(expr).(*ast.Ident); ok {
		if obj := a.info.Uses[id]; obj != nil {
			a.unstable[obj] = true
		}
	}
}

func (a *analysis) packageFunction(expr ast.Expr, owner, name string) bool {
	var id *ast.Ident
	switch node := ast.Unparen(expr).(type) {
	case *ast.SelectorExpr:
		id = node.Sel
	case *ast.Ident:
		id = node
	}
	fn, ok := a.info.Uses[id].(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != owner || fn.Name() != name {
		return false
	}
	sig, ok := fn.Type().(*types.Signature)
	return ok && sig.Recv() == nil
}

func (a *analysis) stringValue(expr ast.Expr) (string, bool) {
	value := a.info.Types[expr].Value
	if value == nil || value.Kind() != constant.String {
		return "", false
	}
	return constant.StringVal(value), true
}

func (a *analysis) matchRequest(call *ast.CallExpr, c Consumer, doc *contract.Document) (string, ast.Expr, string) {
	start := 0
	if a.packageFunction(call.Fun, "net/http", "NewRequestWithContext") {
		start = 1
	} else if !a.packageFunction(call.Fun, "net/http", "NewRequest") {
		return "", nil, ""
	}
	if len(call.Args) != start+3 {
		return "", nil, ""
	}
	method, ok := a.stringValue(call.Args[start])
	if !ok {
		return "", nil, ""
	}
	route, origin := a.route(call.Args[start+1], c)
	key, _ := document.Explicit(document.Example{Method: method, Route: route}, doc.Operations)
	if route == "" || key == "" {
		return "", nil, ""
	}
	return key, call.Args[start+2], origin + " · " + method + " " + route
}

func (a *analysis) route(expr ast.Expr, c Consumer) (string, string) {
	if value, ok := a.stringValue(expr); ok {
		u, err := url.Parse(value)
		if err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.User == nil &&
			slices.ContainsFunc(c.Hosts, func(host string) bool { return strings.EqualFold(host, u.Host) }) {
			return u.Path, "已登记主机 " + u.Host
		}
		return "", ""
	}
	joined, ok := ast.Unparen(expr).(*ast.BinaryExpr)
	if !ok || joined.Op != token.ADD {
		return "", ""
	}
	left, ok := ast.Unparen(joined.X).(*ast.Ident)
	if !ok {
		return "", ""
	}
	obj := a.info.Uses[left]
	if !a.origins[obj] || a.unstable[obj] {
		return "", ""
	}
	suffix, ok := a.stringValue(joined.Y)
	if !ok || !strings.HasPrefix(suffix, "/") || strings.HasPrefix(suffix, "//") {
		return "", ""
	}
	u, err := url.Parse(suffix)
	if err != nil || u.Host != "" {
		return "", ""
	}
	return u.Path, "已登记的服务地址参数 " + left.Name
}

func (a *analysis) requestLiteral(body ast.Expr) *ast.CompositeLit {
	reader, ok := ast.Unparen(body).(*ast.CallExpr)
	if !ok || len(reader.Args) != 1 || !a.packageFunction(reader.Fun, "bytes", "NewReader") {
		return nil
	}
	variable, ok := ast.Unparen(reader.Args[0]).(*ast.Ident)
	if !ok {
		return nil
	}
	obj := a.info.Uses[variable]
	value := a.marshal[obj]
	if value == nil || a.uses[obj] != 1 || a.unstable[obj] {
		return nil
	}
	value = ast.Unparen(value)
	if id, ok := value.(*ast.Ident); ok {
		local := a.info.Uses[id]
		if a.uses[local] != 1 || a.unstable[local] || a.locals[local] == nil {
			return nil
		}
		value = ast.Unparen(a.locals[local])
	}
	if address, ok := value.(*ast.UnaryExpr); ok && address.Op == token.AND {
		value = ast.Unparen(address.X)
	}
	literal, _ := value.(*ast.CompositeLit)
	return literal
}
