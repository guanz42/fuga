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
	"strings"
	"sync"
	"syscall"
	"time"

	"fuga/internal/config"
	"fuga/internal/presentation"
	"fuga/internal/serve"
	"fuga/internal/serve/feishu"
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

	var listenFlag, runsRootFlag, tokenFileFlag string
	var noFeishu bool
	flags.StringVar(&listenFlag, "listen", "", "监听地址（默认读取 remote.listen_addr 或使用 127.0.0.1:7788）")
	flags.StringVar(&runsRootFlag, "runs-root", "", "覆盖 runs_root 目录")
	flags.StringVar(&tokenFileFlag, "token-file", "", "服务令牌文件路径（权限 0600，监听非回环地址且未设置 FUGA_SERVE_TOKEN 时必填）")
	flags.BoolVar(&noFeishu, "no-feishu", false, "禁用飞书通知和长连接")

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

	var token string
	if !loopback {
		token, err = serve.LoadServeToken(tokenFileFlag)
		if err != nil {
			return cliError(stderr, "serve", err, exitUsageOrBl)
		}
	}
	authPolicy, err := serve.NewAuthPolicy(loopback, token)
	if err != nil {
		return cliError(stderr, "serve", err, exitUsageOrBl)
	}

	// Fail-Closed Feishu validation: when enabled and not --no-feishu, credentials must be complete.
	var notifier serve.Notifier
	var longConn *feishu.LongConn
	if cfg.Remote.Feishu.Enabled && !noFeishu {
		appID := strings.TrimSpace(cfg.Remote.Feishu.AppID)
		appSecret := strings.TrimSpace(cfg.Remote.Feishu.AppSecret)
		if appID == "" || appSecret == "" {
			return cliError(stderr, "serve",
				errors.New("已启用 remote.feishu.enabled，但缺少 app_id 或 app_secret。请检查 ~/.fuga/config.json 或 FUGA_FEISHU_*，也可使用 --no-feishu"),
				exitUsageOrBl)
		}
		notifyChat := strings.TrimSpace(cfg.Remote.Feishu.NotifyChatID)
		cn, cerr := feishu.NewCardNotifier(appID, appSecret, notifyChat)
		if cerr != nil {
			return cliError(stderr, "serve", cerr, exitUsageOrBl)
		}
		notifier = cn
		lc, lerr := feishu.NewLongConn(appID, appSecret)
		if lerr != nil {
			return cliError(stderr, "serve", lerr, exitUsageOrBl)
		}
		longConn = lc
	}

	pollInterval := time.Duration(cfg.Remote.PollInterval) * time.Millisecond
	if pollInterval <= 0 {
		pollInterval = time.Duration(config.DefaultPollIntervalMS) * time.Millisecond
	}

	actions := serve.NewActionService(cfg, runsRoot, nil, nil)
	srv, err := serve.New(serve.Options{
		RunsRoot:     runsRoot,
		PollInterval: pollInterval,
		Notifier:     notifier,
		Auth:         authPolicy,
		Actions:      actions,
	})
	if err != nil {
		return cliError(stderr, "serve", err, exitFailed)
	}
	if baseURL := strings.TrimSpace(cfg.Remote.Feishu.ConsoleBaseURL); baseURL != "" {
		srv.Watcher().SetConsoleBaseURL(baseURL)
	}
	var discussion *serve.DiscussionService
	if longConn != nil {
		sdkClient := longConn.NewSDKClient()
		if cfg.Remote.Feishu.Discussion.Enabled {
			serveStatePath, err := serve.DefaultServeStatePath()
			if err != nil {
				return cliError(stderr, "serve", err, exitFailed)
			}
			discussion, err = serve.NewDiscussionService(
				filepath.Join(filepath.Dir(serveStatePath), "discussions"),
				cfg,
				actions,
				srv.Watcher(),
				feishu.NewDiscussionSender(sdkClient),
			)
			if err != nil {
				return cliError(stderr, "serve", err, exitFailed)
			}
			defer discussion.Close()
			srv.SetDiscussion(discussion)
		}
		cmdCfg := feishu.CommandConfig{
			AllowedOpenIDs: cfg.Remote.Feishu.AllowedOpenIDs,
			AllowedChatIDs: cfg.Remote.Feishu.AllowedChatIDs,
		}
		menuHandler := feishu.NewMenuHandler(cmdCfg, srv.Watcher(), actions)
		menuHandler.Discussion = discussion
		sendText := feishu.NewSDKSendTextFunc(sdkClient)
		menuHandler.SetMenuPush(feishu.NewSDKPushCardFunc(sdkClient), sendText, actions.Jobs())
		cardHandler := feishu.NewCardActionHandler(
			cmdCfg,
			srv.Watcher(),
			actions,
			feishu.CardActionOptions{
				Discussion:     discussion,
				ConsoleBaseURL: cfg.Remote.Feishu.ConsoleBaseURL,
				Tracker:        actions.Jobs(),
				TaskChats:      srv.Watcher(),
				HasNotifyChat:  strings.TrimSpace(cfg.Remote.Feishu.NotifyChatID) != "",
				PatchCard:      feishu.NewSDKPatchCardFunc(sdkClient),
				SendText:       sendText,
				SendCard:       feishu.NewSDKSendCardFunc(sdkClient),
			},
		)
		if err := longConn.InstallHandler(feishu.BuildEventDispatcher(menuHandler, cardHandler)); err != nil {
			return cliError(stderr, "serve", err, exitFailed)
		}
	}

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return cliError(stderr, "serve", fmt.Errorf("监听 %s 失败： %w", listenAddr, err), exitFailed)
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
	if longConn != nil {
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			if lerr := longConn.Start(runCtx); lerr != nil && !errors.Is(lerr, context.Canceled) {
				fmt.Fprintf(stderr, "fuga serve: 飞书长连接已停止： %v\n", lerr)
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

	fmt.Fprintf(stdout, "Fuga 控制台已启动 http://%s（runs_root=%s，仅回环访问：%s，飞书：%s）\n",
		ln.Addr().String(), runsRoot, presentation.YesNo(loopback), presentation.YesNo(longConn != nil))

	var exitCode = exitOK
	select {
	case <-ctx.Done():
	case err := <-serveErrCh:
		if err != nil {
			fmt.Fprintf(stderr, "fuga serve: HTTP 服务出错： %v\n", err)
			exitCode = exitFailed
		}
	}

	// Graceful shutdown: stop accepting new HTTP requests & Feishu messages, then cancel and wait for
	// any in-process async resume goroutines to terminate child process groups cleanly (R-AC-05).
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
