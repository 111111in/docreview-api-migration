package impact

import (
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

func (a *analysis) evaluate(literal *ast.CompositeLit, delta []contract.Change) ([]contract.Change, []patch.Edit, string) {
	fields, ok := a.fields(literal)
	if !ok {
		return delta, nil, "请求体来源或序列化字段需要人工确认"
	}
	var affected []contract.Change
	var edits []patch.Edit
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
	return affected, edits, ""
}

func (a *analysis) fields(literal *ast.CompositeLit) (map[string]member, bool) {
	if literal == nil {
		return nil, false
	}
	t := a.info.TypeOf(literal)
	if t == nil {
		return nil, false
	}
	fields := make(map[string]member)
	switch shape := ast.Unparen(literal.Type).(type) {
	case *ast.MapType:
		mapped, ok := t.Underlying().(*types.Map)
		if !ok || !types.Identical(mapped.Key(), types.Typ[types.String]) {
			return nil, false
		}
		for _, value := range literal.Elts {
			entry, ok := value.(*ast.KeyValueExpr)
			if !ok {
				return nil, false
			}
			key, ok := a.stringValue(entry.Key)
			if !ok {
				return nil, false
			}
			if _, exists := fields[key]; exists {
				return nil, false
			}
			fields[key] = member{node: entry.Key}
		}
	case *ast.StructType:
		for _, f := range shape.Fields.List {
			if len(f.Names) != 1 {
				return nil, false
			}
			name := f.Names[0]
			if !name.IsExported() {
				continue
			}
			field, info, ok := jsonMember(name.Name, f)
			if !ok {
				return nil, false
			}
			if field == "" {
				continue
			}
			if _, exists := fields[field]; exists {
				return nil, false
			}
			fields[field] = info
		}
	default:
		return nil, false
	}
	return fields, true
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

func (a *analysis) rename(old member, replacement string) (patch.Edit, bool) {
	if old.node == nil {
		return patch.Edit{}, false
	}
	next := strconv.Quote(replacement)
	if old.tag != "" {
		if strings.ContainsAny(replacement, ",\"\x60\r\n") || replacement == "-" || replacement == "" {
			return patch.Edit{}, false
		}
		_, options, hasOptions := strings.Cut(old.jsonTag, ",")
		part := replacement
		if hasOptions {
			part += "," + options
		}
		target := "json:" + strconv.Quote(old.jsonTag)
		i := strings.Index(old.tag, target)
		if i < 0 || i > 0 && old.tag[i-1] != ' ' {
			return patch.Edit{}, false
		}
		after := old.tag[:i] + "json:" + strconv.Quote(part) + old.tag[i+len(target):]
		if lit := old.node.(*ast.BasicLit); strings.HasPrefix(lit.Value, "\x60") && !strings.ContainsRune(after, '\x60') {
			next = "\x60" + after + "\x60"
		} else {
			next = strconv.Quote(after)
		}
	}
	file := a.fset.File(old.node.Pos())
	return patch.Edit{Start: file.Offset(old.node.Pos()), End: file.Offset(old.node.End()), Replacement: next}, true
}
