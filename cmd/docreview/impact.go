package main

import (
	"context"
	"flag"
	"fmt"
	"go/build"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"docreview/internal/impact"
)

func analyzeImpact(ctx context.Context, args []string) (bool, error) {
	flags := flag.NewFlagSet("impact", flag.ContinueOnError)
	configPath := flags.String("config", "examples/impact/impact.json", "服务端和下游仓库配置")
	output := flags.String("out", "", "保存审查报告和各仓库补丁的目录")
	repo := flags.String("repo", "", "覆盖服务端 Git 仓库位置")
	base := flags.String("base", "", "覆盖服务端 PR 目标提交")
	head := flags.String("head", "", "覆盖服务端 PR 提交")
	fail := flags.Bool("fail-on-findings", false, "发现有影响的文档或调用点时返回 1")
	if err := flags.Parse(args); err != nil {
		return false, err
	}
	if flags.NArg() != 0 {
		return false, fmt.Errorf("意外的位置参数 %q", flags.Args())
	}
	config, err := impact.Load(*configPath)
	if err != nil {
		return false, err
	}
	if *repo != "" || *base != "" || *head != "" {
		if *repo == "" || *base == "" || *head == "" {
			return false, fmt.Errorf("同时提供 -repo、-base 和 -head")
		}
		config.Provider.Repo, config.Provider.Base, config.Provider.Head = *repo, *base, *head
		config.Provider.BaseDir, config.Provider.HeadDir = "", ""
	}
	if err := configureGoSDK(ctx); err != nil {
		return false, err
	}
	report, err := impact.Run(ctx, *config)
	if err != nil {
		return false, err
	}
	markdown := report.Markdown()
	if *output != "" {
		if err := saveImpact(*output, markdown, report); err != nil {
			return false, err
		}
	}
	fmt.Print(markdown)
	if !*fail {
		return false, nil
	}
	if report.Documentation != nil && len(report.Documentation.Findings) > 0 {
		return true, nil
	}
	for _, client := range report.Consumers {
		if len(client.Findings) > 0 {
			return true, nil
		}
	}
	return false, nil
}

// A -trimpath binary may not carry the Go SDK location. Resolve it once
// before the source importer is constructed.
func configureGoSDK(ctx context.Context) error {
	valid := func(root string) bool {
		if root == "" {
			return false
		}
		info, err := os.Stat(filepath.Join(root, "src", "net", "http"))
		return err == nil && info.IsDir()
	}
	if valid(build.Default.GOROOT) {
		return nil
	}
	cmd := exec.CommandContext(ctx, "go", "env", "GOROOT")
	cmd.Env = append(os.Environ(), "GOTOOLCHAIN=local")
	result, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("分析 Go 调用点需要可用的 Go 工具链: %w", err)
	}
	root := strings.TrimSpace(string(result))
	if !valid(root) {
		return fmt.Errorf("找不到 Go 标准库源码: %q", root)
	}
	build.Default.GOROOT = root
	return nil
}

func saveImpact(dir, markdown string, report *impact.Report) error {
	if err := save(dir, "impact", markdown, report, nil); err != nil {
		return err
	}
	write := func(name, contents string) error {
		return os.WriteFile(filepath.Join(dir, name), []byte(contents), 0644)
	}
	for _, client := range report.Consumers {
		if err := write("consumer-"+client.Name+".patch", client.Patch); err != nil {
			return err
		}
	}
	if report.Documentation != nil {
		if err := write("provider-docs.md", report.Documentation.Markdown()); err != nil {
			return err
		}
		return write("provider-docs.patch", report.Documentation.Patch)
	}
	return nil
}
