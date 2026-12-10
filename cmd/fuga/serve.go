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
	"strings"
	"sync"
	"syscall"
	"time"

	"fuga/internal/config"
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
	flags.SetOutput(stderr)

	var listenFlag, runsRootFlag, tokenFileFlag string
	var noFeishu bool
	flags.StringVar(&listenFlag, "listen", "", "listen address (default from remote.listen_addr or 127.0.0.1:7788)")
	flags.StringVar(&runsRootFlag, "runs-root", "", "override runs_root directory")
	flags.StringVar(&tokenFileFlag, "token-file", "", "token file path (mode 0600, required when listening on non-loopback without FUGA_SERVE_TOKEN)")
	flags.BoolVar(&noFeishu, "no-feishu", false, "disable Feishu outbound notifications and long connection")

	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsageOrBl
	}
	if flags.NArg() != 0 {
		fmt.Fprintf(stderr, "fuga serve: unexpected argument %q\n", flags.Arg(0))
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
				errors.New("remote.feishu.enabled is true but app_id or app_secret is missing; configure ~/.fuga/config.json / FUGA_FEISHU_* or pass --no-feishu"),
				exitUsageOrBl)
		}
		if notifyChat := strings.TrimSpace(cfg.Remote.Feishu.NotifyChatID); notifyChat != "" {
			cn, cerr := feishu.NewCardNotifier(appID, appSecret, notifyChat)
			if cerr != nil {
				return cliError(stderr, "serve", cerr, exitUsageOrBl)
			}
			notifier = cn
		}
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
	if longConn != nil {
		sdkClient := longConn.NewSDKClient()
		cmdCfg := feishu.CommandConfig{
			AllowedOpenIDs: cfg.Remote.Feishu.AllowedOpenIDs,
			AllowedChatIDs: cfg.Remote.Feishu.AllowedChatIDs,
		}
		cmdHandler := feishu.NewCommandHandler(
			cmdCfg,
			srv.Watcher(),
			actions,
			feishu.NewSDKReplyFunc(sdkClient),
		)
		cmdHandler.SetCardReply(feishu.NewSDKReplyCardFunc(sdkClient))
		cardHandler := feishu.NewCardActionHandler(
			cmdCfg,
			srv.Watcher(),
			actions,
			feishu.CardActionOptions{
				ConsoleBaseURL: cfg.Remote.Feishu.ConsoleBaseURL,
				Tracker:        actions.Jobs(),
				PatchCard:      feishu.NewSDKPatchCardFunc(sdkClient),
				SendText:       feishu.NewSDKSendTextFunc(sdkClient),
			},
		)
		if err := longConn.InstallHandler(feishu.BuildEventDispatcher(cmdHandler, cardHandler)); err != nil {
			return cliError(stderr, "serve", err, exitFailed)
		}
	}

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return cliError(stderr, "serve", fmt.Errorf("listen %s: %w", listenAddr, err), exitFailed)
	}

	httpServer := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	var bgWG sync.WaitGroup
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
				fmt.Fprintf(stderr, "fuga serve: feishu long connection stopped: %v\n", lerr)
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

	fmt.Fprintf(stdout, "fuga serve listening on http://%s (runs_root=%s, loopback=%t, feishu=%t)\n",
		ln.Addr().String(), runsRoot, loopback, longConn != nil)

	var exitCode = exitOK
	select {
	case <-ctx.Done():
	case err := <-serveErrCh:
		if err != nil {
			fmt.Fprintf(stderr, "fuga serve: http server error: %v\n", err)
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
		fmt.Fprintf(stderr, "fuga serve: graceful shutdown warning: %v\n", err)
		exitCode = exitFailed
	}
	return exitCode
}
