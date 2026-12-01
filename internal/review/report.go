package review

import (
	"fmt"
	"html"
	"strings"
)

func (r *Report) Markdown() string {
	var out strings.Builder
	fmt.Fprint(&out, "# API 文档审查\n\n")
	fmt.Fprintf(&out, "模式 **%s** · 契约变化 **%d** · 文档 **%d** · 请求示例 **%d** · 发现 **%d** · 已验证修复 **%d**\n\n",
		inline(r.Mode), len(r.Changes), r.Files, r.Examples, len(r.Findings), r.Patched)
	if r.Base != "" {
		fmt.Fprintf(&out, "Git 快照 %s → %s\n\n", inline(r.Base), inline(r.Head))
	}
	if len(r.Findings) == 0 {
		fmt.Fprint(&out, "此次比较未发现受所支持契约变更影响的请求示例。\n\n")
	}
	for _, f := range r.Findings {
		fmt.Fprintf(&out, "### %s:%d\n\n", inline(f.File), f.Line)
		fmt.Fprintf(&out, "- 接口 %s\n- 定位依据 %s（%s）\n", inline(f.Operation), inline(f.Evidence), inline(f.MatchedBy))
		for _, change := range f.Changes {
			fmt.Fprintf(&out, "- %s %s", inline(change.Field), describe(change.Kind))
			if change.Replacement != "" {
				fmt.Fprintf(&out, " %s", inline(change.Replacement))
			}
			if change.Before != "" || change.After != "" {
				fmt.Fprintf(&out, "（%s → %s）", inline(change.Before), inline(change.After))
			}
			fmt.Fprintf(&out, "。规范位置 %s\n", inline(change.Pointer))
		}
		if f.HeadValid {
			fmt.Fprint(&out, "- 旧示例仍通过新版 schema，但保留了新版规范中未声明的字段名。\n")
		} else {
			fmt.Fprint(&out, "- 旧示例通过旧版 schema，未通过新版 schema。\n")
		}
		if f.Repair == "validated_patch" {
			fmt.Fprint(&out, "- 建议补丁已通过新版 schema 校验。\n\n")
		} else {
			fmt.Fprint(&out, "- 需要人工确认可用示例值或其他约束。\n\n")
		}
	}
	if len(r.Warnings) > 0 {
		fmt.Fprint(&out, "## 模型处理异常\n\n")
		for _, warning := range r.Warnings {
			fmt.Fprintf(&out, "- %s\n", inline(warning))
		}
	}
	return out.String()
}

func inline(text string) string {
	if text == "" {
		return "∅"
	}
	return "<code>" + html.EscapeString(strings.Join(strings.Fields(text), " ")) + "</code>"
}

func describe(kind string) string {
	switch kind {
	case "required":
		return "改为必填"
	case "removed":
		return "已从规范移除"
	case "renamed":
		return "更名为"
	case "possible_rename":
		return "可能改名，需要确认对应字段"
	case "type_changed":
		return "类型发生变化"
	case "enum_changed":
		return "允许值发生变化"
	default:
		return inline(kind)
	}
}
