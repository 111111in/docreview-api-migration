package impact

import (
	"fmt"
	"go/ast"
	"go/types"
	"reflect"
	"strconv"
	"strings"

	"docreview/internal/contract"
	"docreview/internal/patch"
)

type member struct {
	node    ast.Node
	tag     string
	jsonTag string
}

type sourceEdit struct {
	file string
	patch.Edit
}

func (a *analysis) evaluate(literal *ast.CompositeLit, delta []contract.Change) ([]contract.Change, []sourceEdit, string) {
	fields, evidence := a.fields(literal)
	if fields == nil {
		return delta, nil, evidence
	}
	var affected []contract.Change
	var edits []sourceEdit
	var manual string
	for _, change := range delta {
		field, exists := fields[change.Field]
		if change.Kind == contract.Required {
			if !exists {
				affected = append(affected, change)
				manual = "新增必填字段，需要确认业务取值"
			}
			continue
		}
		if !exists {
			continue
		}
		affected = append(affected, change)
		if change.Kind != contract.Renamed {
			manual = "字段契约变化，需要确认下游行为"
			continue
		}
		if _, collision := fields[change.Replacement]; collision {
			manual = "请求体同时包含旧字段和新字段，需要确认应保留的值"
			continue
		}
		edit, ok := a.rename(field, change.Replacement)
		if !ok {
			manual = "无法安全改写这个序列化字段"
			continue
		}
		edits = append(edits, edit)
		delete(fields, change.Field)
		fields[change.Replacement] = field
	}
	if manual != "" {
		return affected, nil, manual
	}
	return affected, edits, evidence
}

func (a *analysis) fields(literal *ast.CompositeLit) (map[string]member, string) {
	const unknown = "请求体来源或序列化字段需要人工确认"
	const inline = "追踪到 json.Marshal 的独占请求体，迁移只改 JSON 键名"
	if literal == nil || a.info.TypeOf(literal) == nil {
		return nil, unknown
	}
	switch shape := ast.Unparen(literal.Type).(type) {
	case *ast.MapType:
		if fields := a.mapFields(literal); fields != nil {
			return fields, inline
		}
	case *ast.StructType:
		if fields := structFields(shape); fields != nil {
			return fields, inline
		}
	case *ast.Ident:
		if object, ok := a.info.Uses[shape].(*types.TypeName); ok {
			return a.namedFields(object)
		}
	}
	return nil, unknown
}

func (a *analysis) namedFields(object *types.TypeName) (map[string]member, string) {
	spec := a.structs[object]
	switch {
	case spec == nil:
		return nil, "具名请求体没有可追踪的本包结构体声明"
	case object.Exported():
		return nil, "导出的请求类型可能被其他包引用，需要人工确认"
	case a.uses[object] != 1:
		return nil, "具名请求类型有多个引用，需要确认其他调用是否共享这些标签"
	case !a.coverage.whole || a.coverage.incomplete || a.coverage.otherNames[object.Name()]:
		return nil, "具名请求类型可能在未参与类型检查的文件中使用，需要人工确认"
	case types.NewMethodSet(types.NewPointer(object.Type())).Len() != 0:
		return nil, "具名请求类型带有方法，需要确认实际序列化行为"
	}
	shape := ast.Unparen(spec.Type).(*ast.StructType)
	fields := structFields(shape)
	if fields == nil {
		return nil, "具名请求类型的 JSON 字段需要人工确认"
	}
	pos := a.fset.Position(spec.Pos())
	return fields, fmt.Sprintf("包内请求类型 %s 在 %s:%d 声明，唯一引用进入该请求的 json.Marshal", object.Name(), pos.Filename, pos.Line)
}

func (a *analysis) mapFields(literal *ast.CompositeLit) map[string]member {
	mapped, ok := a.info.TypeOf(literal).Underlying().(*types.Map)
	if !ok || !types.Identical(mapped.Key(), types.Typ[types.String]) {
		return nil
	}
	fields := make(map[string]member)
	for _, value := range literal.Elts {
		entry, ok := value.(*ast.KeyValueExpr)
		if !ok {
			return nil
		}
		key, ok := a.stringValue(entry.Key)
		if !ok {
			return nil
		}
		if _, exists := fields[key]; exists {
			return nil
		}
		fields[key] = member{node: entry.Key}
	}
	return fields
}

func structFields(shape *ast.StructType) map[string]member {
	fields := make(map[string]member)
	for _, f := range shape.Fields.List {
		if len(f.Names) != 1 {
			return nil
		}
		name := f.Names[0]
		if !name.IsExported() {
			continue
		}
		field, info, ok := jsonMember(name.Name, f)
		if !ok {
			return nil
		}
		if field == "" {
			continue
		}
		if _, exists := fields[field]; exists {
			return nil
		}
		fields[field] = info
	}
	return fields
}

func jsonMember(name string, f *ast.Field) (string, member, bool) {
	if f.Tag == nil {
		return name, member{}, true
	}
	tag, err := strconv.Unquote(f.Tag.Value)
	if err != nil {
		return "", member{}, false
	}
	value, ok := reflect.StructTag(tag).Lookup("json")
	if !ok {
		return name, member{}, true
	}
	if value == "-" {
		return "", member{}, true
	}
	key, _, _ := strings.Cut(value, ",")
	if key == "" {
		return name, member{}, true
	}
	return key, member{node: f.Tag, tag: tag, jsonTag: value}, true
}

func (a *analysis) rename(old member, replacement string) (sourceEdit, bool) {
	if old.node == nil {
		return sourceEdit{}, false
	}
	next := strconv.Quote(replacement)
	if old.tag != "" {
		if strings.ContainsAny(replacement, ",\"\x60\r\n") || replacement == "-" || replacement == "" {
			return sourceEdit{}, false
		}
		_, options, hasOptions := strings.Cut(old.jsonTag, ",")
		part := replacement
		if hasOptions {
			part += "," + options
		}
		target := "json:" + strconv.Quote(old.jsonTag)
		i := strings.Index(old.tag, target)
		if i < 0 || i > 0 && old.tag[i-1] != ' ' {
			return sourceEdit{}, false
		}
		after := old.tag[:i] + "json:" + strconv.Quote(part) + old.tag[i+len(target):]
		if lit := old.node.(*ast.BasicLit); strings.HasPrefix(lit.Value, "\x60") && !strings.ContainsRune(after, '\x60') {
			next = "\x60" + after + "\x60"
		} else {
			next = strconv.Quote(after)
		}
	}
	file := a.fset.File(old.node.Pos())
	return sourceEdit{
		file: file.Name(),
		Edit: patch.Edit{Start: file.Offset(old.node.Pos()), End: file.Offset(old.node.End()), Replacement: next},
	}, true
}
