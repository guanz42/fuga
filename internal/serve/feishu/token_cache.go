package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
)

// Feishu error codes indicating an expired or invalidated access token (matching
// oapi-sdk-go/v3/core/constants.go).
const (
	feishuErrCodeTenantAccessTokenInvalid = 99991663
	feishuErrCodeAppAccessTokenInvalid    = 99991664
	feishuErrCodeAccessTokenInvalid       = 99991671
)

// sharedTokenCache replaces oapi-sdk-go's default localCache, which relies on Go's
// monotonic clock (time.Now().Add(ttl) / After(time.Now())). On macOS, the monotonic
// clock pauses during system sleep while Feishu's server-side token TTL keeps elapsing,
// leaving expired tokens stuck in cache after wake-up.
var sharedTokenCache = newWallClockTokenCache(time.Now)

func init() {
	// Install once at package init before any concurrent goroutine or test creates a
	// lark.Client, avoiding races on larkcore's package-global tokenManager.
	larkcore.NewCache(&larkcore.Config{TokenCache: sharedTokenCache})
}

type cachedTokenEntry struct {
	value    string
	expireAt time.Time // wall-clock only (monotonic reading stripped via Round(0))
}

// wallClockTokenCache implements larkcore.Cache using wall-clock expiration so laptop
// sleep/wake cycles do not extend cached token lifetimes past Feishu's real expiry.
type wallClockTokenCache struct {
	mu      sync.Mutex
	now     func() time.Time
	entries map[string]cachedTokenEntry
}

func newWallClockTokenCache(now func() time.Time) *wallClockTokenCache {
	if now == nil {
		now = time.Now
	}
	return &wallClockTokenCache{
		now:     now,
		entries: make(map[string]cachedTokenEntry),
	}
}

func (c *wallClockTokenCache) wallNow() time.Time {
	// Round(0) is the canonical Go idiom to strip the monotonic clock reading.
	return c.now().Round(0)
}

func (c *wallClockTokenCache) Get(_ context.Context, key string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return "", nil
	}
	if entry.expireAt.After(c.wallNow()) {
		return entry.value, nil
	}
	delete(c.entries, key)
	return "", nil
}

func (c *wallClockTokenCache) Set(_ context.Context, key, value string, ttl time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ttl <= 0 || value == "" {
		delete(c.entries, key)
		return nil
	}
	c.entries[key] = cachedTokenEntry{
		value:    value,
		expireAt: c.wallNow().Add(ttl),
	}
	return nil
}

// InvalidateToken evicts any cached entry matching token (compare-and-evict so a late
// failure from a stale token cannot wipe a newer token refreshed concurrently).
func (c *wallClockTokenCache) InvalidateToken(token string) {
	if token == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, entry := range c.entries {
		if entry.value == token {
			delete(c.entries, k)
		}
	}
}

// tokenInvalidatingHTTPClient wraps a larkcore.HttpClient and evicts the rejected Bearer
// token from cache whenever Feishu responds with an invalid-token business code. This
// works in tandem with oapi-sdk-go/v3/core/httptransport.go, which retries once on those
// codes without clearing its own cache.
type tokenInvalidatingHTTPClient struct {
	base  larkcore.HttpClient
	cache *wallClockTokenCache
}

func (c *tokenInvalidatingHTTPClient) Do(req *http.Request) (*http.Response, error) {
	resp, err := c.base.Do(req)
	if err != nil || resp == nil || resp.Body == nil {
		return resp, err
	}
	if c.cache == nil || !strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "application/json") {
		return resp, nil
	}
	token := bearerTokenFromHeader(req.Header.Get("Authorization"))
	if token == "" {
		return resp, nil
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, readErr
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))

	var codeResp struct {
		Code int `json:"code"`
	}
	if json.Unmarshal(body, &codeResp) == nil && isInvalidTokenCode(codeResp.Code) {
		c.cache.InvalidateToken(token)
	}
	return resp, nil
}

func bearerTokenFromHeader(auth string) string {
	auth = strings.TrimSpace(auth)
	if len(auth) < 7 || !strings.EqualFold(auth[:7], "bearer ") {
		return ""
	}
	return strings.TrimSpace(auth[7:])
}

func isInvalidTokenCode(code int) bool {
	return code == feishuErrCodeTenantAccessTokenInvalid ||
		code == feishuErrCodeAppAccessTokenInvalid ||
		code == feishuErrCodeAccessTokenInvalid
}

// newLarkClient creates a Feishu REST client with bounded timeout and automatic
// stale-token eviction so the SDK's built-in retry fetches a fresh token on 99991663.
func newLarkClient(appID, appSecret string, opts ...lark.ClientOptionFunc) *lark.Client {
	return newLarkClientWithHTTPClient(appID, appSecret, &http.Client{Timeout: sdkReqTimeout}, opts...)
}

func newLarkClientWithHTTPClient(appID, appSecret string, base larkcore.HttpClient, opts ...lark.ClientOptionFunc) *lark.Client {
	if base == nil {
		base = &http.Client{Timeout: sdkReqTimeout}
	}
	allOpts := make([]lark.ClientOptionFunc, 0, len(opts)+2)
	allOpts = append(allOpts,
		lark.WithReqTimeout(sdkReqTimeout),
		lark.WithHttpClient(&tokenInvalidatingHTTPClient{
			base:  base,
			cache: sharedTokenCache,
		}),
	)
	allOpts = append(allOpts, opts...)
	return lark.NewClient(appID, appSecret, allOpts...)
}
