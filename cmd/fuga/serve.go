package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"fuga/internal/config"
	"fuga/internal/presentation"
	"fuga/internal/serve"
	"fuga/internal/serve/channel/feishu"
	"fuga/internal/serve/mobile"
)

func runServeCommand(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runServe(ctx, args, stdout, stderr)
}

func runServe(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Usage = func() {}

	var listenFlag, runsRootFlag, tokenFileFlag, channelFlag string
	var noIM, initToken bool
	flags.StringVar(&listenFlag, "listen", "", "监听地址（默认读取 remote.listen_addr 或使用 127.0.0.1:7788）")
	flags.StringVar(&runsRootFlag, "runs-root", "", "覆盖 runs_root 目录")
	flags.StringVar(&tokenFileFlag, "token-file", "", "服务令牌文件路径（权限 0600，监听非回环地址且未设置 FUGA_SERVE_TOKEN 时必填）")
	flags.BoolVar(&initToken, "init-token", false, "当非回环监听缺少令牌文件时，自动安全生成 0600 权限的随机令牌文件")
	flags.BoolVar(&noIM, "no-im", false, "禁用所有 IM 门铃通知与入站接入")
	flags.StringVar(&channelFlag, "channel", "", "仅启用指定的 IM 渠道 ID（逗号分隔）")

	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printCommandHelp(stdout, flags)
			return exitOK
		}
		printCommandHelp(stderr, flags)
		return cliError(stderr, "serve", fmt.Errorf("参数无效：%w", err), exitUsageOrBl)
	}
	if flags.NArg() != 0 {
		fmt.Fprintf(stderr, "fuga serve: 多余的参数 %q\n", flags.Arg(0))
		return exitUsageOrBl
	}

	// Global config only: serve never merges a repository's .fuga.json into global remote settings.
	cfg, err := config.Load("")
	if err != nil {
		return cliError(stderr, "serve", err, exitUsageOrBl)
	}

	listenAddr := strings.TrimSpace(listenFlag)
	if listenAddr == "" {
		listenAddr = strings.TrimSpace(cfg.Remote.ListenAddr)
	}
	if listenAddr == "" {
		listenAddr = "127.0.0.1:7788"
	}
	loopback, err := serve.IsLoopbackAddr(listenAddr)
	if err != nil {
		return cliError(stderr, "serve", err, exitUsageOrBl)
	}

	runsRoot := strings.TrimSpace(runsRootFlag)
	if runsRoot == "" {
		runsRoot = cfg.RunsRoot
	}
	runsRoot, err = config.ValidateRunsRoot(runsRoot, "")
	if err != nil {
		return cliError(stderr, "serve", err, exitUsageOrBl)
	}
	cfg.RunsRoot = runsRoot

	var token, createdTokenPath string
	if !loopback {
		if initToken {
			var created bool
			token, createdTokenPath, created, err = serve.EnsureServeToken(tokenFileFlag)
			if err != nil {
				return cliError(stderr, "serve", err, exitUsageOrBl)
			}
			if !created {
				createdTokenPath = ""
			}
		} else {
			token, err = serve.LoadServeToken(tokenFileFlag)
			if err != nil {
				return cliError(stderr, "serve", err, exitUsageOrBl)
			}
		}
	}
	authPolicy, err := serve.NewAuthPolicy(loopback, token)
	if err != nil {
		return cliError(stderr, "serve", err, exitUsageOrBl)
	}

	var channelFilter []string
	if raw := strings.TrimSpace(channelFlag); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			if part = strings.TrimSpace(part); part != "" {
				channelFilter = append(channelFilter, part)
			}
		}
	}

	// Build active IM doorbell adapters via Fail-Closed validation.
	router := mobile.NewChannelRouter()
	var adapters []mobile.ChannelAdapter
	var activeChannelLabels []string
	if !noIM {
		for _, ch := range cfg.Remote.EnabledChannels() {
			if len(channelFilter) > 0 && !slices.Contains(channelFilter, ch.ID) {
				continue
			}
			adapter, aerr := buildChannelAdapter(ch)
			if aerr != nil {
				return cliError(stderr, "serve", aerr, exitUsageOrBl)
			}
			router.Register(ch, adapter)
			adapters = append(adapters, adapter)
			activeChannelLabels = append(activeChannelLabels, ch.ID+"("+ch.Type+")")
		}
	}

	pollInterval := time.Duration(cfg.Remote.PollInterval) * time.Millisecond
	if pollInterval <= 0 {
		pollInterval = time.Duration(config.DefaultPollIntervalMS) * time.Millisecond
	}

	var notifRouter serve.NotificationRouter
	if len(adapters) > 0 {
		notifRouter = router
	}
	actions := serve.NewActionService(cfg, runsRoot, nil, nil)
	srv, err := serve.New(serve.Options{
		RunsRoot:     runsRoot,
		PollInterval: pollInterval,
		Router:       notifRouter,
		Auth:         authPolicy,
		Actions:      actions,
	})
	if err != nil {
		return cliError(stderr, "serve", err, exitFailed)
	}

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return cliError(stderr, "serve", fmt.Errorf("监听 %s 失败： %w", listenAddr, err), exitFailed)
	}

	consoleBaseURL := strings.TrimSpace(cfg.Remote.ConsoleBaseURL)
	if consoleBaseURL == "" && !loopback {
		consoleBaseURL = serve.DetectRecommendedBaseURL(ln.Addr().String())
	}
	if consoleBaseURL != "" {
		srv.Watcher().SetConsoleBaseURL(consoleBaseURL)
	}

	// Start Web-native Requirement Studio & Design Co-pilot regardless of whether IM is configured.
	var discussion *serve.DiscussionService
	if cfg.Remote.Discussion.Enabled {
		serveStatePath, err := serve.DefaultServeStatePath()
		if err != nil {
			_ = ln.Close()
			return cliError(stderr, "serve", err, exitFailed)
		}
		discussion, err = serve.NewDiscussionService(
			filepath.Join(filepath.Dir(serveStatePath), "discussions"),
			cfg,
			actions,
			srv.Watcher().Hub(),
		)
		if err != nil {
			_ = ln.Close()
			return cliError(stderr, "serve", err, exitFailed)
		}
		defer discussion.Close()
		srv.SetDiscussion(discussion)
	}

	var controller *mobile.InteractionController
	if len(adapters) > 0 {
		controller = mobile.NewInteractionController(mobile.ControllerOptions{
			Router:         router,
			Deduper:        srv.Watcher(),
			Actions:        actions,
			Routes:         srv.Watcher(),
			Tracker:        actions.Jobs(),
			Handoff:        srv.Handoff(),
			ConsoleBaseURL: consoleBaseURL,
		})
	}

	httpServer := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	var bgWG sync.WaitGroup
	if discussion != nil {
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			discussion.Run(runCtx)
		}()
	}
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		srv.Watcher().Run(runCtx)
	}()
	for _, adapter := range adapters {
		ad := adapter
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			if lerr := ad.Start(runCtx, controller); lerr != nil && !errors.Is(lerr, context.Canceled) {
				fmt.Fprintf(stderr, "fuga serve: IM 渠道 %s(%s) 已停止： %v\n", ad.ID(), ad.Platform(), lerr)
			}
		}()
	}

	serveErrCh := make(chan error, 1)
	go func() {
		err := httpServer.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErrCh <- err
			return
		}
		serveErrCh <- nil
	}()

	channelsSummary := "无"
	if len(activeChannelLabels) > 0 {
		channelsSummary = strings.Join(activeChannelLabels, ", ")
	}
	if createdTokenPath != "" {
		fmt.Fprintf(stdout, "已初始化 0600 服务令牌文件：%s\n", createdTokenPath)
	}
	fmt.Fprintf(stdout, "Fuga 控制台已启动 http://%s（runs_root=%s，仅回环访问：%s，IM 渠道：%s）\n",
		ln.Addr().String(), runsRoot, presentation.YesNo(loopback), channelsSummary)
	if !loopback && consoleBaseURL != "" {
		if pairURL := srv.Handoff().BuildRootURL(consoleBaseURL, "cli", "owner"); pairURL != "" {
			fmt.Fprintf(stdout, "  📱 手机免密直达链接（5 分钟内单次有效）：%s\n", pairURL)
		}
		if pin, _, perr := srv.Pairing().Issue(10 * time.Minute); perr == nil {
			fmt.Fprintf(stdout, "  🔑 手机桌面 PWA 一次性配对码（10 分钟有效）：%s %s（打开 %s 输入即可）\n", pin[:3], pin[3:], consoleBaseURL)
		}
	}

	var exitCode = exitOK
	select {
	case <-ctx.Done():
	case err := <-serveErrCh:
		if err != nil {
			fmt.Fprintf(stderr, "fuga serve: HTTP 服务出错： %v\n", err)
			exitCode = exitFailed
		}
	}

	cancelRun()
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelShutdown()
	_ = httpServer.Shutdown(shutdownCtx)
	bgWG.Wait()
	if err := actions.Jobs().CancelAllAndWait(30 * time.Second); err != nil {
		fmt.Fprintf(stderr, "fuga serve: 服务关闭异常： %v\n", err)
		exitCode = exitFailed
	}
	fmt.Fprintln(stdout, "Fuga 控制台已停止")
	return exitCode
}

func buildChannelAdapter(ch config.ChannelConfig) (mobile.ChannelAdapter, error) {
	switch ch.Type {
	case config.ChannelTypeFeishu:
		return feishu.NewAdapter(ch)
	case config.ChannelTypeTelegram, config.ChannelTypeDingTalk, config.ChannelTypeWeCom:
		return nil, fmt.Errorf("IM 渠道 %q（类型 %s）已列入架构演进计划，当前版本尚未内置该适配器，请将其 enabled 设为 false 或使用 --no-im", ch.ID, ch.Type)
	default:
		return nil, fmt.Errorf("未知的 IM 渠道类型 %q（渠道 %q）", ch.Type, ch.ID)
	}
}
