// Package api 提供任务提交与查询的 HTTP 接口。
//
// 这一层只做「解析请求 → 落库 → 入队 → 立刻应答」，不执行任何任务逻辑；
// 真正的执行在 worker 包中异步进行。
package api

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// requestIDHeader 是回传给客户端的请求标识头，用于把一次请求的各处日志串起来。
const requestIDHeader = "X-Request-ID"

// requestCounter 给每个请求分配进程内唯一 ID；只需唯一、不需随机，
// 因此用原子自增而非 crypto/rand，零分配、无系统调用。
var requestCounter atomic.Uint64

// Recover 兜底 handler 内的 panic，避免单个请求把整个进程拖崩（GO-STANDARDS 7.5 禁止 log.Fatal，但允许 recover）。
// 返回 500 而非让连接半开，调用方才能正确感知失败并重试。
func Recover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("panic recovered", "path", r.URL.Path, "panic", rec)
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "internal server error"})
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// RequestID 为每个请求生成唯一 ID 并写回响应头，方便日志关联与问题排查。
func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := requestCounter.Add(1)
		w.Header().Set(requestIDHeader, formatRequestID(id))
		next.ServeHTTP(w, r)
	})
}

// formatRequestID 把自增计数转成可读的十六进制串，长度固定便于日志对齐。
func formatRequestID(n uint64) string {
	const hex = "0123456789abcdef"
	var buf [16]byte
	for i := 15; i >= 0; i-- {
		buf[i] = hex[n&0xf]
		n >>= 4
	}
	return string(buf[:])
}

// Auth 做 Bearer Token 鉴权。expectedKey 由调用方注入（来自 config），
// 为空时进入开发模式直接放行；生产必须配置，否则任何人都可提交任务、消耗 LLM 配额。
func Auth(expectedKey string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if expectedKey == "" {
				next.ServeHTTP(w, r)
				return
			}
			authHeader := r.Header.Get("Authorization")
			const prefix = "Bearer "
			// 严格 Bearer 方案：裸 token 不接受，避免客户端养成绕过标准头的习惯。
			if !strings.HasPrefix(authHeader, prefix) {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			got := strings.TrimPrefix(authHeader, prefix)
			// 常量时间比较：普通 != 会按首个不同字节提前返回，给远程计时攻击
			// 留下可测的侧信道。ConstantTimeCompare 在长度不等时返回 0，
			// 不额外泄露「前缀匹配了多少位」。
			if got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(expectedKey)) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// rateLimiter 是每客户端 IP 的令牌桶限流器，防止单一来源刷爆 LLM 配额。
// 仅用标准库实现，零依赖；桶按 IP 惰性创建，演示规模下内存占用可忽略。
type rateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*tokenBucket
	rate    float64 // 每秒补充令牌数
	burst   int     // 桶容量（突发上限）
	// maxBuckets 是桶表容量上限：按 IP 惰性建桶时，无界 map 会被 IP 喷洒
	// 打成内存泄漏（每个伪造来源一条）。超限时先清闲置桶，仍超则强制淘汰。
	maxBuckets int
	lastSweep  time.Time
}

type tokenBucket struct {
	tokens float64
	last   time.Time
}

// newRateLimiter 构造限流器：rate 为每秒放行请求数，burst 为瞬时突发上限。
func newRateLimiter(rate float64, burst int) *rateLimiter {
	return &rateLimiter{
		buckets:    make(map[string]*tokenBucket),
		rate:       rate,
		burst:      burst,
		maxBuckets: 10000,
		lastSweep:  time.Now(),
	}
}

// allow 原子地尝试取一个令牌；成功返回 true。
func (rl *rateLimiter) allow(ip string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := time.Now()
	b, ok := rl.buckets[ip]
	if !ok {
		b = &tokenBucket{tokens: float64(rl.burst), last: now}
		rl.buckets[ip] = b
	}

	// 按经过的时间补充令牌，上限为 burst
	elapsed := now.Sub(b.last).Seconds()
	b.tokens += elapsed * rl.rate
	if b.tokens > float64(rl.burst) {
		b.tokens = float64(rl.burst)
	}
	b.last = now

	if len(rl.buckets) > rl.maxBuckets || now.Sub(rl.lastSweep) >= time.Minute {
		rl.evictLocked(now)
	}

	if b.tokens >= 1 {
		b.tokens--
		return true
	}
	return false
}

// evictLocked 清理闲置桶并兜底限容，调用方必须持有 rl.mu。
// 先按 10 分钟闲置 TTL 删；若仍超上限，按 map 遍历顺序淘汰到上限为止——
// 这不是 LRU，但在 IP 喷洒场景下「少服务几个来源」优于「进程 OOM」。
func (rl *rateLimiter) evictLocked(now time.Time) {
	const idleTTL = 10 * time.Minute
	limit := rl.maxBuckets
	if limit <= 0 {
		limit = 10000
	}
	for ip, b := range rl.buckets {
		if now.Sub(b.last) > idleTTL {
			delete(rl.buckets, ip)
		}
	}
	for ip := range rl.buckets {
		if len(rl.buckets) <= limit {
			break
		}
		delete(rl.buckets, ip)
	}
	rl.lastSweep = now
}

// Limit 把限流包装进中间件；超限返回 429，并带 Retry-After 头提示客户端退避。
func (rl *rateLimiter) Limit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !rl.allow(clientIP(r)) {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// trustedProxies 是允许提供 X-Forwarded-For 的反代网段；默认空表示不信任任何
// 代理头，直接用 RemoteAddr。只有显式配置后，直连客户端才不能伪造来源 IP。
var trustedProxies atomic.Pointer[[]netip.Prefix]

// SetTrustedProxies 解析逗号分隔的 IP/CIDR（如 "127.0.0.1,10.0.0.0/8"）。
// 空串清空信任列表。非法项返回错误，启动时即失败，不静默忽略。
func SetTrustedProxies(spec string) error {
	var prefixes []netip.Prefix
	for _, item := range strings.Split(spec, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if p, err := netip.ParsePrefix(item); err == nil {
			prefixes = append(prefixes, p)
			continue
		}
		addr, err := netip.ParseAddr(item)
		if err != nil {
			return fmt.Errorf("api: invalid trusted proxy %q: %w", item, err)
		}
		bits := 32
		if addr.Is6() {
			bits = 128
		}
		prefixes = append(prefixes, netip.PrefixFrom(addr, bits))
	}
	trustedProxies.Store(&prefixes)
	return nil
}

func isTrustedProxy(addr netip.Addr) bool {
	p := trustedProxies.Load()
	if p == nil {
		return false
	}
	for _, prefix := range *p {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// clientIP 只信任显式配置的反代：直连请求的 X-Forwarded-For 一律忽略，
// 否则任何客户端轮换该头就能绕过限流。
func clientIP(r *http.Request) string {
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		host = h
	}
	if addr, err := netip.ParseAddr(host); err == nil && isTrustedProxy(addr) {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			if i := strings.IndexByte(xff, ','); i >= 0 {
				xff = xff[:i]
			}
			if ip, err := netip.ParseAddr(strings.TrimSpace(xff)); err == nil {
				return ip.String()
			}
		}
	}
	return host
}
