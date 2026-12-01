package impact

import (
	"fmt"
	"html"
	"strings"
)

func (r Report) Markdown() string {
	var out strings.Builder
	fmt.Fprint(&out, "# 跨仓库 API 迁移审查\n\n")
	fmt.Fprintf(&out, "契约 %s · %s → %s\n\n", code(r.Spec), code(r.Base), code(r.Head))
	fmt.Fprintf(&out, "契约变更 **%d** · 登记的 Go 客户端 **%d**\n\n", len(r.Changes), len(r.Consumers))
	if r.Documentation != nil {
		fmt.Fprintf(&out, "服务端文档发现 **%d** 处，生成 **%d** 处修复。[文档审查](provider-docs.md) · [文档补丁](provider-docs.patch)\n\n",
			len(r.Documentation.Findings), r.Documentation.Patched)
	}
	for _, client := range r.Consumers {
		fmt.Fprintf(&out, "## %s\n\n", client.Name)
		fmt.Fprintf(&out, "快照 %s · Go 文件 **%d** · 已确认接口的请求 **%d** · 发现 **%d**\n\n",
			code(client.Revision), client.Files, client.Requests, len(client.Findings))
		if client.Patch != "" {
			fmt.Fprintf(&out, "[下载 %s 的迁移补丁](consumer-%s.patch)\n\n", client.Name, client.Name)
		}
		for _, f := range client.Findings {
			fmt.Fprintf(&out, "- %s:%d · %s · %s\n", code(f.File), f.Line, code(f.Operation), code(f.Status))
			fmt.Fprintf(&out, "  - %s\n", code(f.Evidence))
			for _, change := range f.Changes {
				replacement := ""
				if change.Replacement != "" {
					replacement = " → " + code(change.Replacement)
				}
				fmt.Fprintf(&out, "  - %s%s · %s · 契约 %s\n",
					code(change.Field), replacement, code(change.Kind), code(change.Pointer))
			}
		}
		for _, warning := range client.Warnings {
			fmt.Fprintf(&out, "- 扫描信息 %s\n", code(warning))
		}
		fmt.Fprintln(&out)
	}
	fmt.Fprint(&out, "Go 补丁提交审阅前可用 \x60git apply --check\x60 核对，再在下游仓库跑业务测试。\n")
	return out.String()
}

func code(s string) string {
	return "<code>" + html.EscapeString(strings.Join(strings.Fields(s), " ")) + "</code>"
}
