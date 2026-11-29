package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestAuth_RejectsWrongKey 锁定常量时间比较后的行为契约：
// 正确密钥放行，错误/空密钥 401（比较实现换掉也不能改变对外语义）。
func TestAuth_RejectsWrongKey(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	h := Auth("s3cret")(next)

	cases := []struct {
		header string
		want   int
	}{
		{"Bearer s3cret", http.StatusNoContent},
		{"Bearer wrong", http.StatusUnauthorized},
		{"s3cret", http.StatusUnauthorized}, // 缺 Bearer 前缀
		{"", http.StatusUnauthorized},
		{"Bearer s3cret-extra", http.StatusUnauthorized}, // 长度不同
	}
	for _, c := range cases {
		req := httptest.NewRequest(http.MethodGet, "/tasks/1", nil)
		if c.header != "" {
			req.Header.Set("Authorization", c.header)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("header %q: status = %d, want %d", c.header, rec.Code, c.want)
		}
	}
}

// TestRateLimiter_EvictsBeyondCap 证明 IP 喷洒不会把桶表撑成无界内存：
// 超过 maxBuckets 后必须淘汰到上限内。
func TestRateLimiter_EvictsBeyondCap(t *testing.T) {
	rl := newRateLimiter(100, 10)
	rl.maxBuckets = 2
	rl.lastSweep = time.Now() // 禁用时间触发的清扫，只验证超限兜底

	for _, ip := range []string{"10.0.0.1", "10.0.0.2", "10.0.0.3", "10.0.0.4"} {
		rl.allow(ip)
	}
	if got := len(rl.buckets); got > 2 {
		t.Fatalf("bucket table grew to %d, want <= 2", got)
	}
}

// TestRateLimiter_EvictsIdleBuckets 证明闲置 IP 会按 TTL 回收，
// 而不是永久占用内存。
func TestRateLimiter_EvictsIdleBuckets(t *testing.T) {
	rl := newRateLimiter(100, 10)
	rl.allow("old-ip")
	rl.buckets["old-ip"].last = time.Now().Add(-20 * time.Minute)
	rl.lastSweep = time.Now().Add(-2 * time.Minute) // 触发周期清扫

	rl.allow("new-ip")
	if _, ok := rl.buckets["old-ip"]; ok {
		t.Fatal("idle bucket was not evicted")
	}
}
