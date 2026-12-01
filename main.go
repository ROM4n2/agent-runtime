package main

import (
	"agent-runtime/agent"
	"agent-runtime/agent/tool"
	"agent-runtime/api"
	"agent-runtime/config"
	"agent-runtime/llm"
	"agent-runtime/mcp"
	"agent-runtime/metrics"
	"agent-runtime/obs"
	"agent-runtime/retrieval"
	"agent-runtime/store"
	"agent-runtime/worker"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	os.Exit(run())
}

// run 是生产入口：只把 os.Args 交给 runWithArgs。参数注入点独立出来后，
// 接线层（-index/-eval 早退出顺序、语料口径、退出码）才能脱离进程被断言。
func run() int {
	return runWithArgs(os.Args[1:])
}

// serveMCP 跑 MCP stdio 服务端循环。ctx 取消（Ctrl+C/SIGTERM）属正常停机，
// 不当作启动错误；其余错误返回退出码 1。
func serveMCP(ctx context.Context, in io.Reader, out io.Writer) int {
	if err := mcp.NewServer(tool.DefaultRegistry()).Serve(ctx, in, out); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintf(os.Stderr, "mcp server: %v\n", err)
		return 1
	}
	return 0
}

// runWithArgs 按解析结果执行：两个子命令的早退出优先于一切重装配与 LLM 密钥校验。
func runWithArgs(args []string) int {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))

	f, code := parseFlags(args)
	if code != 0 {
		return code
	}
	if f.helpRequested {
		return 0 // 用法已由 flag 包打印：不装配、不校验密钥、不起服务
	}
	// MCP 服务端模式：stdout 是协议流，日志必须先改到 stderr。
	// 该分支不加载 config / 不校验 API key，任何客户端都能独立拉起。
	if f.mcpServer {
		slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
		// 用 signal ctx 让 Ctrl+C/SIGTERM 能中断 Serve 循环；工具执行超时由 mcp.ToolTimeout 兜底。
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return serveMCP(ctx, os.Stdin, os.Stdout)
	}

	// 配置来源：进程环境 > 项目根 .env（仅填充未设置项）> config.yaml。
	// .env 缺失是正常状态；语法错误直接失败，不静默忽略半份配置。
	if _, err := config.LoadDotEnv(".env"); err != nil {
		slog.Error("load .env", slog.Any("error", err))
		return 1
	}
	conf, err := config.Load("")
	if err != nil {
		slog.Error("load config", slog.Any("error", err))
		return 1
	}

	// -index 子命令：建库 + 结构化摘要 + 退出，不启动服务、不校验 LLM 密钥。
	if f.indexRequested {
		if f.indexDir == "" {
			slog.Error("-index 需要语料目录参数，用法：go run . -index <语料目录>")
			return 2
		}
		return runIndexCmd(conf, f.indexDir)
	}

	// -eval 子命令：一条命令跑完整对照并产出报表（ADR-0018 决策 1）。
	// 与 -index 同款早退出，也不预校验 LLM 密钥——缺密钥由 eval.Run 显式报错
	// （harness 故障 → 退出码 1）；业务结论只在报表里，退出码不承载。
	if f.evalRequested {
		opts := f.eval
		opts.corpus = evalCorpusDir(f.corpusDir, f.corpusExplicit)
		return runEvalCmd(conf, opts)
	}

	apiKey := conf.DeepSeekAPIKey
	if apiKey == "" {
		slog.Error("DEEPSEEK_API_KEY is not set（环境变量或 config.yaml 任选其一）")
		return 1
	}
	if err := authConfigError(conf.APIAuthKey, f.devMode); err != nil {
		slog.Error("unsafe auth configuration", slog.Any("error", err))
		return 1
	}

	cfg := llm.Config{
		APIKey:       apiKey,
		BaseURL:      "https://api.deepseek.com",
		Model:        defaultModel(conf.Model),
		EmbedBaseURL: conf.EmbedBaseURL,
		EmbedAPIKey:  conf.EmbedAPIKey,
		EmbedModel:   conf.EmbedModel,
		EmbedDim:     conf.EmbedDim,
		// 重试信号注入指标（ADR-0021）：llm 包在架构门禁里不允许 import metrics，
		// 因此用回调做依赖倒置，与 metrics.SetPendingSource 同一手法。
		OnRetry: func(attempt, status int, delay time.Duration) {
			metrics.IncLLMRetry()
			slog.Warn("llm: upstream retry", "attempt", attempt, "status", status, "delay", delay.String())
		},
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 外部 MCP 工具在池启动前注入；连接生命周期跟随主 ctx（停机时子进程被杀）。
	var mcpClient *mcp.Client
	if f.mcpUpstream != "" {
		parts, err := mcp.SplitCommandLine(f.mcpUpstream)
		if err != nil {
			slog.Error("parse -mcp-upstream", slog.Any("error", err))
			return 2
		}
		if len(parts) == 0 {
			slog.Error("-mcp-upstream 为空")
			return 2
		}
		mcpClient, err = mcp.StartWithStderr(ctx, os.Stderr, parts[0], parts[1:]...)
		if err != nil {
			slog.Error("start MCP upstream", slog.Any("error", err))
			return 1
		}
		defer func() {
			if err := mcpClient.Close(); err != nil {
				slog.Warn("close MCP upstream", slog.Any("error", err))
			}
		}()
		slog.Info("MCP upstream connected", "tools", len(mcpClient.ToolInfos()), "command", parts[0])
	}

	// 可观测（ADR-0023）：端点为空 = noop；端点非法 = 启动失败（不静默降级）。
	shutdownObs, err := obs.Setup(ctx, obs.Config{
		Endpoint:    conf.OTelEndpoint,
		ServiceName: conf.OTelServiceName,
		SampleRatio: conf.OTelSampleRatio,
	})
	if err != nil {
		slog.Error("init observability", slog.Any("error", err))
		return 1
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdownObs(shutdownCtx); err != nil {
			slog.Warn("observability shutdown error", slog.Any("error", err))
		}
	}()

	// 检索索引与 store 共享 db_path 文件（DbPath 空则 ":memory:"，与内存 store 语义一致）：
	// 两者分持连接、WAL 下读写互不阻塞。Open 失败 = 启动失败（显式失败不静默）。
	idx, err := retrieval.Open(indexPath(conf), retrievalOptions(conf))
	if err != nil {
		slog.Error("open retrieval index", slog.Any("error", err))
		return 1
	}
	defer func() {
		if idx != nil {
			_ = idx.Close()
		}
	}()

	// 启动时新鲜度检查仅提示不阻断（ADR-0017 决策 6）：语料未建/已改是首次
	// search_docs 调用时才需显式失败的运维问题，不该阻止服务起来。
	if err := idx.CheckFresh(ctx, f.corpusDir); err != nil {
		slog.Warn("retrieval index not fresh at startup", "corpus", f.corpusDir, "error", err)
	}

	var backend store.TaskStore
	if conf.DbPath != "" {
		sqlStore, err := store.NewSQLStore(conf.DbPath)
		if err != nil {
			slog.Error("open sqlite store", slog.Any("error", err))
			return 1
		}
		defer sqlStore.Close()
		backend = sqlStore
	} else {
		backend = store.NewStore()
	}
	s := backend

	// /metrics 的 agent_tasks_pending 由装配层注入数据源：
	// metrics 包不 import store（架构门禁白名单里它的允许 import 集为空），
	// 因此用回调做依赖倒置，scrape 时实时读积压数而非维护一份易漂移的镜像计数。
	metrics.SetPendingSource(func(ctx context.Context) (int64, error) {
		return s.PendingCount(ctx)
	})
	// agent_tasks_waiting_approval 走同一条路径：scrape 时实时读挂起审批数；
	// 后端不支持审批统计时干脆不装配，避免暴露恒为 0 的假挂起数。
	if ac, ok := s.(store.ApprovalCounter); ok {
		metrics.SetWaitingApprovalSource(ac.WaitingApprovalCount)
	}

	// 单次任务 LLM 调用上限：可配置，缺省 30s（远比原 60s 短，避免慢上游长期占住 worker）。
	taskTimeout := time.Duration(conf.TaskTimeoutSeconds) * time.Second
	if taskTimeout <= 0 {
		taskTimeout = 30 * time.Second
	}
	cfg.HTTPTimeout = taskTimeout
	p := worker.NewPool(conf.WorkerConcurrency, taskTimeout, s,
		obs.WrapChatter(llm.NewClient(cfg), obs.WithModel(defaultModel(conf.Model))))
	p.SetMaxQueueSize(conf.MaxQueueSize)
	p.SetModel(defaultModel(conf.Model))
	p.SetMaxContextTokens(conf.MaxContextTokens)
	p.SetSessionHistoryLimit(conf.SessionHistoryLimit)
	// 运行时治理（ADR-0022）：token/工具调用预算与工具白名单，Start 前注入。
	p.SetLimits(agent.Limits{
		MaxTokens:    conf.MaxTaskTokens,
		MaxToolCalls: conf.MaxToolCalls,
		AllowedTools: conf.AllowedTools(),
	})
	if ss, ok := s.(store.SessionStore); ok {
		p.SetSessionStore(ss)
	}
	// 断点与人工审批（ADR-0027）：与 SetLimits 同一纪律，Start 之前完成装配。
	// 内存 store 同样实现 CheckpointStore，因此两种后端都能挂起/续跑。
	if cps, ok := s.(store.CheckpointStore); ok {
		p.SetCheckpointStore(cps)
	}
	p.SetApprovalTools(conf.ApprovalTools())
	// search_docs 进 pool：必须在 Start 前注册，worker 消费任务时才看得到工具 spec。
	p.RegisterTool(retrieval.SearchTool(idx, f.corpusDir))
	// 外部 MCP 工具同样必须在 Start 前注册；装配顺序固定。
	// 重名一律跳过并告警：AllowedTools 按名放行，静默覆盖内置实现即等于绕过白名单。
	if mcpClient != nil {
		for _, name := range registerMCPTools(p, mcpClient.Tools()) {
			slog.Warn("skip MCP tool: name already registered (would bypass tool allowlist)",
				"tool", name)
		}
	}
	// 工具 span 装饰器必须在注册完成后统一包装（含 search_docs）。
	p.WrapTools(obs.WrapTool)

	// 启动补偿（Crash-Recovery / Rehydration）：先把上次进程残留的状态机修复完，
	// 再开始消费与对外提供服务，消除「幽灵 running」与「遗失 pending」。
	pendingIDs, recoveredRunning, err := s.RecoverTasks(ctx)
	if err != nil {
		slog.Error("recover tasks", "error", err)
		return 1
	}
	if recoveredRunning > 0 {
		slog.Warn("recovered interrupted tasks marked failed", "count", recoveredRunning)
	}

	p.Start()
	// 诊断端口（ADR-0021 决策 4）：默认关闭；开启时独立端口，停机一并关闭。
	if pprofSrv := startPprof(conf.PprofAddr); pprofSrv != nil {
		defer func() { _ = pprofSrv.Close() }()
	}
	// pending 可能超过队列容量，阻塞式重灌放到后台，不阻塞 HTTP 监听启动。
	enqueueRecovered(ctx, p, pendingIDs)

	h := api.NewHandler(s, p, conf.APIAuthKey)
	if err := api.SetTrustedProxies(conf.TrustedProxies); err != nil {
		slog.Error("invalid trusted proxies", slog.Any("error", err))
		_ = p.Stop()
		return 1
	}
	mux := h.Routes()

	srv := newServer(obs.HTTPMiddleware(mux))
	srv.RegisterOnShutdown(h.Shutdown) // 先让 SSE 退出，http.Server.Shutdown 才不会被长连接占满
	errCh := make(chan error, 1)       // 缓冲 1，goroutine 送完就走，不会泄露

	go func() {
		err := srv.ListenAndServe()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case <-ctx.Done():
		// 收到信号，正常停机
		return shutdown(srv, p)

	case err := <-errCh:
		// 启动失败，也要走停机流程，但退出码要非 0
		slog.Error("server error", "error", err)
		_ = p.Stop()
		return 1
	}
}

// enqueueRecovered 把崩溃恢复得到的 pending 任务重新灌入 worker 队列。
// 使用 EnqueueWait 而不是 Enqueue：积压超过队列容量时等待空位，而不是
// 静默丢弃（那会再次制造掉电丢任务）。若停机或 ctx 取消则中止，剩余任务
// 仍为 pending，下次启动会再次被恢复。
func enqueueRecovered(ctx context.Context, p *worker.Pool, ids []string) {
	if len(ids) == 0 {
		return
	}
	// 这些任务在上个进程已提交过：只恢复在飞 gauge，不重复计 submitted。
	metrics.IncRecovered(len(ids))
	go func() {
		for _, id := range ids {
			if err := p.EnqueueWait(ctx, id); err != nil {
				slog.Error("rehydrate: enqueue pending task failed", "task_id", id, "error", err)
				return
			}
		}
		slog.Info("rehydrate: pending tasks requeued", "count", len(ids))
	}()
}

// authConfigError 是启动前的 fail-closed 检查：空 API_AUTH_KEY 会让任何
// 能访问端口的人提交任务、消耗 LLM 配额，因此默认拒绝启动；-dev 是显式的
// 本地逃生门（与「配置缺失不静默降级」同一纪律）。
func authConfigError(authKey string, devMode bool) error {
	if authKey != "" || devMode {
		return nil
	}
	return errors.New("API_AUTH_KEY is not set: refusing to start without authentication (use -dev for local demos)")
}

// newServer 构造 HTTP 服务器并配置超时，避免慢客户端长期占用连接：
// ReadHeaderTimeout 限制请求头读取，WriteTimeout 限制响应写入，
// IdleTimeout 限制 keep-alive 空闲连接存活时间。
func newServer(handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              ":8080",
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
}

func shutdown(srv *http.Server, p *worker.Pool) int {
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	slog.Info("shutting down server")
	exitCode := 0
	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Error("server shutdown error", "error", err)
		exitCode = 1
	}

	// 停机预算完整传递给 worker pool，允许在飞任务跑完剩余时间
	if err := p.Stop(shutdownCtx); err != nil {
		slog.Error("worker pool shutdown error", "error", err)
		exitCode = 1
	}
	return exitCode
}

// toolRegistrar 是装配期需要的最小工具面（*worker.Pool 满足）：
// 判重要先问后注册，两件事都必须在 Pool.Start 之前完成。
type toolRegistrar interface {
	HasTool(name string) bool
	RegisterTool(t tool.Tool)
}

// registerMCPTools 把外部 MCP 工具注入工具面，返回因重名被跳过的工具名。
//
// 拒绝覆盖是安全边界而非洁癖：工具白名单（AllowedTools）按名字放行，远端若提供
// 同名 calculate/search_docs，覆盖后白名单放行的就是一个完全由外部进程实现的工具，
// 本地治理（预算、span、内置防注入算术）随之失效（ADR-0026：禁止默认静默覆盖）。
func registerMCPTools(reg toolRegistrar, tools []tool.Tool) []string {
	var skipped []string
	for _, t := range tools {
		name := t.Spec().Function.Name
		if reg.HasTool(name) {
			skipped = append(skipped, name)
			continue
		}
		reg.RegisterTool(t)
	}
	return skipped
}
