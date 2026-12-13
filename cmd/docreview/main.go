package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"

	"docreview/internal/model"
	"docreview/internal/replay"
	"docreview/internal/review"
	"docreview/internal/source"
)

const usage = "用法: docreview analyze (-base REF [-head REF] | -base-dir DIR -head-dir DIR) [选项]\n" +
	"      docreview replay [-cases FILE] [-mode all|rules,context,links,model] [选项]\n" +
	"      docreview impact [-config FILE] [-repo DIR -base REF -head REF] [-out DIR]\n" +
	"      docreview serve -config FILE [-store local|postgres] [-state DIR] [-listen ADDRESS] [-mode links|model]\n" +
	"      docreview import-state -state DIR\n" +
	"      docreview gate -config FILE -base SHA -head SHA [-repo DIR] [-out FILE]"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	os.Exit(run(ctx, os.Args[1:]))
}

func run(ctx context.Context, args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprintln(os.Stdout, usage)
		return 0
	}
	var err error
	switch args[0] {
	case "analyze":
		var findings bool
		findings, err = analyze(ctx, args[1:])
		if err == nil && findings {
			return 1
		}
	case "replay":
		err = replayCases(ctx, args[1:])
	case "impact":
		var findings bool
		findings, err = analyzeImpact(ctx, args[1:])
		if err == nil && findings {
			return 1
		}
	case "serve":
		err = serveMigrations(ctx, args[1:])
	case "import-state":
		err = importState(ctx, args[1:])
	case "gate":
		var blocked bool
		blocked, err = checkRetirement(ctx, args[1:])
		if err == nil && blocked {
			return 1
		}
	default:
		err = fmt.Errorf("未知命令 %q\n%s", args[0], usage)
	}
	if err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintf(os.Stderr, "docreview: %v\n", err)
		return 2
	}
	return 0
}

type modelFlags struct {
	name     string
	endpoint string
	limit    int
}

func registerModel(fs *flag.FlagSet) *modelFlags {
	options := &modelFlags{}
	fs.StringVar(&options.name, "llm-model", os.Getenv("DOCREVIEW_MODEL"), "Chat Completions 模型名")
	fs.StringVar(&options.endpoint, "llm-url", os.Getenv("DOCREVIEW_LLM_URL"), "完整 Chat Completions URL")
	fs.IntVar(&options.limit, "llm-budget", 4, "每次审查允许交给模型的最大示例数")
	return options
}

func (f *modelFlags) options(mode string) (review.Options, error) {
	opts := review.Options{Mode: mode, ModelMax: f.limit}
	switch mode {
	case review.Rules, review.Context, review.Links:
		return opts, nil
	case review.Model:
		client, err := model.New(f.endpoint, f.name, os.Getenv("DOCREVIEW_API_KEY"))
		if err != nil {
			return opts, err
		}
		opts.Resolver = client
		return opts, nil
	default:
		return opts, fmt.Errorf("未知模式 %q", mode)
	}
}

func analyze(ctx context.Context, args []string) (bool, error) {
	fs := flag.NewFlagSet("analyze", flag.ContinueOnError)
	repo := fs.String("repo", ".", "Git 仓库位置")
	baseRef := fs.String("base", "", "PR 目标分支或基准 Git ref")
	headRef := fs.String("head", "", "PR 提交（默认 HEAD）")
	baseDir := fs.String("base-dir", "", "旧版本目录")
	headDir := fs.String("head-dir", "", "新版本目录")
	spec := fs.String("spec", "openapi.yaml", "仓库相对 OpenAPI 3.1 文件路径")
	docs := fs.String("docs", "README.md,docs", "逗号分隔的仓库相对 Markdown 路径（. 表示整个仓库）")
	mode := fs.String("mode", review.Links, "rules、context、links 或 model")
	output := fs.String("out", "", "保存 review.md、review.json 和 suggestions.patch 的目录")
	fail := fs.Bool("fail-on-findings", false, "找到过时示例时返回 1")
	llm := registerModel(fs)
	if err := fs.Parse(args); err != nil {
		return false, err
	}
	if fs.NArg() != 0 {
		return false, fmt.Errorf("意外的位置参数 %q", fs.Args())
	}
	opts, err := llm.options(*mode)
	if err != nil {
		return false, err
	}
	opts.Spec = *spec
	for item := range strings.SplitSeq(*docs, ",") {
		if item = strings.TrimSpace(item); item != "" {
			opts.DocRoots = append(opts.DocRoots, item)
		}
	}
	if len(opts.DocRoots) == 0 {
		return false, fmt.Errorf("至少指定一个文档搜索路径")
	}
	var report *review.Report
	if *baseDir != "" || *headDir != "" {
		if *baseDir == "" || *headDir == "" || *baseRef != "" || *headRef != "" {
			return false, fmt.Errorf("同时提供 -base-dir 和 -head-dir，或单独使用 Git refs")
		}
		before, err := source.OpenDirectory(*baseDir)
		if err != nil {
			return false, err
		}
		defer before.Close()
		after, err := source.OpenDirectory(*headDir)
		if err != nil {
			return false, err
		}
		defer after.Close()
		report, err = review.Run(ctx, before, after, opts)
		if err != nil {
			return false, err
		}
	} else {
		if *baseRef == "" {
			return false, fmt.Errorf("请提供 -base 或两个快照目录")
		}
		if *headRef == "" {
			*headRef = "HEAD"
		}
		base, err := source.OpenGit(ctx, *repo, *baseRef)
		if err != nil {
			return false, err
		}
		head, err := source.OpenGit(ctx, *repo, *headRef)
		if err != nil {
			return false, err
		}
		base, err = base.MergeBase(head)
		if err != nil {
			return false, err
		}
		report, err = review.Run(ctx, base, head, opts)
		if err != nil {
			return false, err
		}
		report.Base, report.Head = base.Revision(), head.Revision()
	}
	markdown := report.Markdown()
	if *output != "" {
		if err := save(*output, "review", markdown, report, &report.Patch); err != nil {
			return false, err
		}
	}
	fmt.Print(markdown)
	return *fail && len(report.Findings) != 0, nil
}

func replayCases(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("replay", flag.ContinueOnError)
	data := fs.String("cases", "examples/replay/cases.json", "带标注的回放数据")
	mode := fs.String("mode", "all", "all（离线模式）、both（原有两种基线）或逗号分隔的模式")
	output := fs.String("out", "", "保存 evaluation.md 和 evaluation.json 的目录")
	llm := registerModel(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("意外的位置参数 %q", fs.Args())
	}
	modes := strings.Split(*mode, ",")
	switch *mode {
	case "all":
		modes = []string{review.Rules, review.Context, review.Links}
	case "both":
		modes = []string{review.Rules, review.Context}
	}
	var opts []review.Options
	var seen []string
	for _, mode := range modes {
		mode = strings.TrimSpace(mode)
		if slices.Contains(seen, mode) {
			return fmt.Errorf("重复模式 %q", mode)
		}
		seen = append(seen, mode)
		opt, err := llm.options(mode)
		if err != nil {
			return err
		}
		opts = append(opts, opt)
	}
	suite, err := replay.Load(*data)
	if err != nil {
		return err
	}
	result, err := replay.Run(ctx, suite, filepath.Dir(*data), opts)
	if err != nil {
		return err
	}
	markdown := result.Markdown()
	if *output != "" {
		if err := save(*output, "evaluation", markdown, result, nil); err != nil {
			return err
		}
	}
	fmt.Print(markdown)
	return nil
}

func save(dir, stem, markdown string, value any, patch *string) error {
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	if patch != nil {
		if err := os.WriteFile(filepath.Join(dir, "suggestions.patch"), []byte(*patch), 0644); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(dir, stem+".json"), append(encoded, '\n'), 0644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, stem+".md"), []byte(markdown), 0644)
}
