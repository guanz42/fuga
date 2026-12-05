package feishu

import (
	"context"
	"fmt"
	"strings"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
)

// sdkReqTimeout bounds all Feishu REST requests so a network black hole can never hang a caller.
const sdkReqTimeout = 10 * time.Second

// LongConn manages the lifecycle of a Feishu self-built app WebSocket long connection. The concrete
// inbound event handling (im.message.receive_v1 → command dispatch) is wired by T4.8 via the
// InstallHandler hook; this type owns connect / auto-reconnect / graceful shutdown only.
type LongConn struct {
	appID     string
	appSecret string
	logLevel  larkcore.LogLevel
	client    *larkws.Client
}

// LongConnOption customizes a LongConn.
type LongConnOption func(*LongConn)

// WithLogLevel sets the SDK log level for the long connection.
func WithLogLevel(l larkcore.LogLevel) LongConnOption {
	return func(c *LongConn) { c.logLevel = l }
}

// NewLongConn builds a LongConn for the given app credentials.
func NewLongConn(appID, appSecret string, opts ...LongConnOption) (*LongConn, error) {
	appID = strings.TrimSpace(appID)
	appSecret = strings.TrimSpace(appSecret)
	if appID == "" || appSecret == "" {
		return nil, fmt.Errorf("feishu: app_id and app_secret are required for the long connection")
	}
	c := &LongConn{appID: appID, appSecret: appSecret, logLevel: larkcore.LogLevelInfo}
	for _, o := range opts {
		o(c)
	}
	return c, nil
}

// InstallHandler installs the event dispatcher (built by the commands layer in T4.8) and constructs
// the underlying ws client with auto-reconnect enabled. It must be called before Start. A nil handler
// is rejected so the failure surfaces at wiring time rather than on the first inbound message.
func (c *LongConn) InstallHandler(handler *dispatcher.EventDispatcher) error {
	if handler == nil {
		return fmt.Errorf("feishu: long connection handler must not be nil")
	}
	c.client = larkws.NewClient(c.appID, c.appSecret,
		larkws.WithEventHandler(handler),
		larkws.WithLogLevel(c.logLevel),
		larkws.WithAutoReconnect(true),
	)
	return nil
}

// Start runs the long connection until ctx is cancelled. Returns an error if the handler was not
// installed or the connection fails to start.
//
// NOTE: oapi-sdk-go/v3@v3.3.0's ws.Client.Start ends in an unconditional `select {}` and does not
// honour ctx cancellation, and that version exposes no Stop/Close method. We therefore run Start in a
// goroutine and return promptly on ctx.Done() so fuga serve can shut down gracefully (R-AC-05). The
// underlying connection goroutine exits when the process does.
func (c *LongConn) Start(ctx context.Context) error {
	if c.client == nil {
		return fmt.Errorf("feishu: long connection handler not installed")
	}
	errCh := make(chan error, 1)
	go func() { errCh <- c.client.Start(ctx) }()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-errCh:
		return err
	}
}

// NewSDKClient returns a plain lark.Client for REST calls (e.g. command replies) sharing the same
// credentials, with a bounded request timeout. Exposed for the T4.8 command layer.
func (c *LongConn) NewSDKClient() *lark.Client {
	return lark.NewClient(c.appID, c.appSecret, lark.WithReqTimeout(sdkReqTimeout))
}
