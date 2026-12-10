package feishu

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"fuga/internal/serve"
)

func TestWallClockTokenCacheStripsMonotonicAndExpiresOnWallJump(t *testing.T) {
	// Start with a real time.Now() that carries a Go monotonic reading ("m=+...").
	cur := time.Now()
	if !strings.Contains(cur.String(), "m=") {
		t.Fatalf("expected time.Now() to carry monotonic clock reading: %s", cur.String())
	}
	cache := newWallClockTokenCache(func() time.Time { return cur })

	ctx := context.Background()
	if err := cache.Set(ctx, "k1", "tok-1", 117*time.Minute); err != nil {
		t.Fatalf("Set: %v", err)
	}

	// Verify stored expiry has no monotonic reading so OS sleep cannot freeze it.
	cache.mu.Lock()
	entry, ok := cache.entries["k1"]
	cache.mu.Unlock()
	if !ok {
		t.Fatalf("expected k1 in cache")
	}
	if strings.Contains(entry.expireAt.String(), "m=") {
		t.Fatalf("expireAt must strip monotonic clock reading, got %s", entry.expireAt.String())
	}

	// Before expiry: hit.
	cur = cur.Round(0).Add(116 * time.Minute)
	got, err := cache.Get(ctx, "k1")
	if err != nil || got != "tok-1" {
		t.Fatalf("Get before expiry = (%q, %v), want (tok-1, nil)", got, err)
	}

	// Simulate wall-clock jump after system sleep (> 117m): must miss and evict.
	cur = cur.Add(2 * time.Minute)
	got, err = cache.Get(ctx, "k1")
	if err != nil || got != "" {
		t.Fatalf("Get after wall-clock expiry = (%q, %v), want (\"\", nil)", got, err)
	}

	// Zero/negative TTL removes entry instead of caching it.
	_ = cache.Set(ctx, "k2", "tok-2", time.Hour)
	_ = cache.Set(ctx, "k2", "tok-2", 0)
	if got, _ := cache.Get(ctx, "k2"); got != "" {
		t.Fatalf("expected k2 evicted on ttl<=0, got %q", got)
	}
}

func TestWallClockTokenCacheInvalidateTokenCompareAndEvict(t *testing.T) {
	now := time.Date(2026, 12, 10, 14, 0, 0, 0, time.UTC)
	cache := newWallClockTokenCache(func() time.Time { return now })
	ctx := context.Background()

	_ = cache.Set(ctx, "tenant-key", "tok-fresh", time.Hour)

	// Evicting an older stale token must NOT remove the newer token.
	cache.InvalidateToken("tok-stale")
	if got, _ := cache.Get(ctx, "tenant-key"); got != "tok-fresh" {
		t.Fatalf("InvalidateToken(tok-stale) wrongly evicted tok-fresh: got %q", got)
	}

	// Evicting the matching token removes it.
	cache.InvalidateToken("tok-fresh")
	if got, _ := cache.Get(ctx, "tenant-key"); got != "" {
		t.Fatalf("InvalidateToken(tok-fresh) did not evict entry: got %q", got)
	}
}

type rotatingTokenHTTPClient struct {
	mu           sync.Mutex
	activeToken  string
	tokensToMint []string
	tokenFetches int
	imCalls      int
	imAuthSeen   []string
	alwaysReject bool
}

func (f *rotatingTokenHTTPClient) Do(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	var body string
	switch {
	case strings.Contains(req.URL.Path, "tenant_access_token"):
		f.tokenFetches++
		tok := f.activeToken
		if len(f.tokensToMint) > 0 {
			tok = f.tokensToMint[0]
			f.tokensToMint = f.tokensToMint[1:]
			f.activeToken = tok
		}
		body = `{"code":0,"msg":"ok","tenant_access_token":"` + tok + `","expire":7200}`

	case strings.Contains(req.URL.Path, "/im/v1/messages"):
		f.imCalls++
		auth := req.Header.Get("Authorization")
		f.imAuthSeen = append(f.imAuthSeen, auth)
		if f.alwaysReject || auth != "Bearer "+f.activeToken {
			body = `{"code":99991663,"msg":"Invalid access token for authorization. Please make a request with token attached."}`
		} else {
			body = `{"code":0,"msg":"ok","data":{"message_id":"om_replied"}}`
		}

	default:
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"code":404,"msg":"not found"}`)),
			Request:    req,
		}, nil
	}

	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json; charset=utf-8"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

func TestSDKClientAutoRefreshesExpiredTokenOn99991663(t *testing.T) {
	fake := &rotatingTokenHTTPClient{
		tokensToMint: []string{"tok-before-sleep", "tok-after-wake"},
	}
	client := newLarkClientWithHTTPClient("app-refresh-test", "secret-refresh-test", fake)
	reply := NewSDKReplyFunc(client)

	ctx := context.Background()
	// 1. Initial call fetches and caches "tok-before-sleep".
	if err := reply(ctx, "om_msg_1", "oc_chat", "first"); err != nil {
		t.Fatalf("initial reply failed: %v", err)
	}
	if fake.tokenFetches != 1 {
		t.Fatalf("expected 1 token fetch after first call, got %d", fake.tokenFetches)
	}

	// 2. Simulate server-side expiry of "tok-before-sleep" while still cached locally.
	fake.mu.Lock()
	fake.activeToken = "tok-server-expired"
	fake.mu.Unlock()

	// Single reply call should transparently hit 99991663 -> invalidate cache -> mint "tok-after-wake" -> succeed.
	if err := reply(ctx, "om_msg_2", "oc_chat", "after wake"); err != nil {
		t.Fatalf("reply after token expiry should auto-refresh and succeed, got: %v", err)
	}

	fake.mu.Lock()
	fetches := fake.tokenFetches
	imCalls := fake.imCalls
	authSeen := append([]string(nil), fake.imAuthSeen...)
	fake.mu.Unlock()

	if fetches != 2 {
		t.Fatalf("expected 2 token fetches (initial + refresh), got %d", fetches)
	}
	if imCalls != 3 {
		t.Fatalf("expected 3 IM calls (initial + stale 99991663 + refreshed retry), got %d (%v)", imCalls, authSeen)
	}
	if authSeen[1] != "Bearer tok-before-sleep" || authSeen[2] != "Bearer tok-after-wake" {
		t.Fatalf("unexpected Authorization sequence: %v", authSeen)
	}

	// 3. Subsequent Notify call with the same credentials reuses the refreshed cached token.
	cn := &CardNotifier{
		client:      client,
		receiveID:   "oc_chat",
		receiveType: receiveIDTypeChatID,
	}
	if err := cn.Notify(ctx, serve.Notification{TaskID: "t1", Event: "done", TransitionSeq: 2, TaskStatus: "COMPLETED"}); err != nil {
		t.Fatalf("Notify with refreshed token failed: %v", err)
	}
	fake.mu.Lock()
	fetchesAfterNotify := fake.tokenFetches
	fake.mu.Unlock()
	if fetchesAfterNotify != 2 {
		t.Fatalf("expected cached refreshed token to be reused without extra fetch, got %d fetches", fetchesAfterNotify)
	}
}

func TestSDKClientStopsAfterSingleRetryOnPersistent99991663(t *testing.T) {
	fake := &rotatingTokenHTTPClient{
		tokensToMint: []string{"tok-1", "tok-2", "tok-3"},
		alwaysReject: true,
	}
	client := newLarkClientWithHTTPClient("app-persist-99991663", "secret-persist-99991663", fake)
	reply := NewSDKReplyFunc(client)

	err := reply(context.Background(), "om_msg", "oc_chat", "hi")
	if err == nil || !strings.Contains(err.Error(), "99991663") {
		t.Fatalf("expected 99991663 error on persistent rejection, got: %v", err)
	}

	fake.mu.Lock()
	imCalls := fake.imCalls
	fetches := fake.tokenFetches
	fake.mu.Unlock()

	if imCalls != 2 {
		t.Fatalf("expected exactly 2 IM attempts (bounded SDK retry), got %d", imCalls)
	}
	if fetches != 2 {
		t.Fatalf("expected 2 token fetches (initial + 1 refresh), got %d", fetches)
	}
}
