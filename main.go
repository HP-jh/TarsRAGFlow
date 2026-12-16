package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

var Version = "1.6.0"

const RepoName = "TarsRAGFlow"

type Client struct {
	Endpoint string
	APIKey   string
	Client   *http.Client
}

func NewClient(endpoint, apiKey string) *Client {
	if endpoint == "" {
		endpoint = "http://127.0.0.1:9380"
	}
	if !strings.HasPrefix(endpoint, "http://") && !strings.HasPrefix(endpoint, "https://") {
		endpoint = "https://" + endpoint
	}
	return &Client{
		Endpoint: strings.TrimRight(endpoint, "/"),
		APIKey:   apiKey,
		Client: &http.Client{
			Timeout: 30 * time.Second,
			Transport: &http.Transport{
				MaxIdleConns:        100,
				IdleConnTimeout:     90 * time.Second,
				MaxIdleConnsPerHost: 10,
			},
		},
	}
}

func (c *Client) req(ctx context.Context, method, path string, body interface{}) (map[string]interface{}, error) {
	var bodyR io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		bodyR = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Endpoint+path, bodyR)
	if err != nil {
		return nil, err
	}
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(b))
	}
	var result map[string]interface{}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&result); err != nil {
		return map[string]interface{}{"raw": "non-JSON response"}, nil
	}
	return result, nil
}

func loadConfig() map[string]string {
	return map[string]string{
		"endpoint": os.Getenv("TARS_MCP_ENDPOINT"),
		"api_key":  os.Getenv("TARS_MCP_API_KEY"),
	}
}

func main() {
	version := flag.Bool("version", false, "print version and exit")
	flag.Parse()
	if *version {
		fmt.Printf("%s v%s\n", RepoName, Version)
		return
	}
	cfg := loadConfig()
	if cfg["endpoint"] == "" {
		log.Printf("[%s] 未配置上游地址，使用默认地址 http://127.0.0.1:9380", RepoName)
	}
	if cfg["api_key"] == "" {
		log.Printf("[%s] 未配置 API 密钥，部分接口可能无法访问", RepoName)
	}
	client := NewClient(cfg["endpoint"], cfg["api_key"])
	log.Printf("[%s] starting v%s endpoint=%s", RepoName, Version, client.Endpoint)
	mode := os.Getenv("TARS_MCP_MODE")
	if mode == "" {
		mode = "stdio"
	}
	if mode == "stdio" {
		runStdioServer(client)
		return
	}
	srv := &http.Server{Addr: ":8080", ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second}
	http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) { withClient(client, healthHandler)(w, r) })
	http.HandleFunc("/tools", func(w http.ResponseWriter, r *http.Request) { withClient(client, toolsHandler)(w, r) })
	http.HandleFunc("/invoke", func(w http.ResponseWriter, r *http.Request) { withClient(client, invokeHandler)(w, r) })
	http.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"requests": reqCounter.Load(),
			"errors":   errCounter.Load(),
			"limited":  limitCounter.Load(),
			"version":  Version,
		})
	})
	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		<-sigCh
		log.Printf("[%s] shutting down", RepoName)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			log.Printf("[%s] shutdown error: %v", RepoName, err)
		}
	}()
	log.Printf("[%s] HTTP listening on %s", RepoName, srv.Addr)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("server error: %v", err)
	}
}

var (
	reqCounter   atomic.Int64
	errCounter   atomic.Int64
	limitCounter atomic.Int64
)

func genRequestID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

type responseRecorder struct {
	http.ResponseWriter
	status int
	size   int
}

func (rr *responseRecorder) WriteHeader(code int) {
	rr.status = code
	rr.ResponseWriter.WriteHeader(code)
}

func (rr *responseRecorder) Write(b []byte) (int, error) {
	n, err := rr.ResponseWriter.Write(b)
	rr.size += n
	return n, err
}

func loggingMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		reqID := r.Header.Get("X-Request-ID")
		if reqID == "" {
			reqID = genRequestID()
		}
		w.Header().Set("X-Request-ID", reqID)
		rr := &responseRecorder{ResponseWriter: w, status: http.StatusOK}
		next(rr, r)
		log.Printf("[%s] reqID=%s %s %s -> %d (%d bytes, %v)", RepoName, reqID, r.Method, r.URL.Path, rr.status, rr.size, time.Since(start))
		reqCounter.Add(1)
		if rr.status >= 400 {
			errCounter.Add(1)
		}
	}
}

type rateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*tokenBucket
	limit   int
	window  time.Duration
}

type tokenBucket struct {
	tokens int
	last   time.Time
}

func newRateLimiter(limit int, window time.Duration) *rateLimiter {
	return &rateLimiter{buckets: make(map[string]*tokenBucket), limit: limit, window: window}
}

func (rl *rateLimiter) allow(ip string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	now := time.Now()
	b, ok := rl.buckets[ip]
	if !ok || now.Sub(b.last) > rl.window {
		rl.buckets[ip] = &tokenBucket{tokens: rl.limit - 1, last: now}
		return true
	}
	if b.tokens > 0 {
		b.tokens--
		return true
	}
	return false
}

var globalLimiter = newRateLimiter(60, time.Minute)

func rateLimitMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ip := r.RemoteAddr
		if idx := strings.Index(ip, ":"); idx != -1 {
			ip = ip[:idx]
		}
		if !globalLimiter.allow(ip) {
			limitCounter.Add(1)
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": "请求过于频繁，请稍后再试"})
			return
		}
		next(w, r)
	}
}

func withClient(client *Client, fn func(http.ResponseWriter, *http.Request, *Client)) http.HandlerFunc {
	return rateLimitMiddleware(loggingMiddleware(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		fn(w, r, client)
	}))
}

func healthHandler(w http.ResponseWriter, r *http.Request, client *Client) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	up := map[string]interface{}{"healthy": false}
	if _, err := client.req(ctx, "GET", "/health", nil); err == nil {
		up["healthy"] = true
	}
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "ok", "version": Version, "name": RepoName, "upstream": up,
		"time": time.Now().UTC().Format(time.RFC3339),
	})
}

type toolDef struct {
	Name        string                 `json:"name"`
	Description string                 `json:"description"`
	InputSchema map[string]interface{} `json:"inputSchema"`
}

func toolSpecs() []toolDef {
	prop := func(t, desc string) map[string]interface{} {
		return map[string]interface{}{"type": t, "description": desc}
	}
	return []toolDef{
		{"ragflow_datasets", "列出 RAGFlow 知识库数据集（GET /api/v1/datasets）", map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"page": prop("number", "页码（默认 1）"), "page_size": prop("number", "每页数量（默认 100）"),
				"name": prop("string", "按名称过滤（可选）"),
			},
		}},
		{"ragflow_retrieve", "从 RAGFlow 知识库检索片段（POST /api/v1/retrieval，dataset_ids 数组）", map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"dataset_id": prop("string", "数据集 ID"), "question": prop("string", "检索问题"),
				"top_k":                prop("number", "返回片段数（默认 6）"),
				"similarity_threshold": prop("number", "相似度阈值（默认 0.2）"),
				"keyword":              prop("boolean", "是否启用关键词匹配"),
			},
			"required": []string{"dataset_id", "question"},
		}},
		{"ragflow_chat", "与 RAGFlow 知识库对话：传 chat_id 调 /api/v1/chats/{chat_id}/completions；只传 dataset_id 时走真实检索回退", map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"dataset_id": prop("string", "数据集 ID（未提供 chat_id 时使用）"),
				"chat_id":    prop("string", "对话助手 ID（RAGFlow 控制台创建）"),
				"session_id": prop("string", "会话 ID（可选）"),
				"question":   prop("string", "用户问题"),
				"top_k":      prop("number", "检索回退 top_k（可选）"),
			},
			"required": []string{"question"},
		}},
	}
}

func toolsHandler(w http.ResponseWriter, r *http.Request, client *Client) {
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"tools": toolSpecs()})
}

func getString(args map[string]interface{}, key string) string {
	if v, ok := args[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func getInt(args map[string]interface{}, key string, def, min, max int) int {
	v, ok := args[key].(float64)
	if !ok {
		return def
	}
	n := int(v)
	if n < min {
		return min
	}
	if n > max {
		return max
	}
	return n
}

func retrieve(ctx context.Context, client *Client, datasetIDs []interface{}, question string, args map[string]interface{}) (map[string]interface{}, error) {
	body := map[string]interface{}{
		"question":             question,
		"dataset_ids":          datasetIDs,
		"top_k":                getInt(args, "top_k", 6, 1, 100),
		"similarity_threshold": 0.2,
	}
	if v, ok := args["similarity_threshold"].(float64); ok {
		body["similarity_threshold"] = v
	}
	if kw, ok := args["keyword"].(bool); ok {
		body["keyword"] = kw
	}
	return client.req(ctx, http.MethodPost, "/api/v1/retrieval", body)
}

func callTool(ctx context.Context, client *Client, tool string, args map[string]interface{}) (map[string]interface{}, error) {
	if args == nil {
		args = map[string]interface{}{}
	}
	switch tool {
	case "ragflow_datasets":
		q := url.Values{}
		q.Set("page", strconv.Itoa(getInt(args, "page", 1, 1, 10000)))
		q.Set("page_size", strconv.Itoa(getInt(args, "page_size", 100, 1, 1000)))
		if name := getString(args, "name"); name != "" {
			q.Set("name", name)
		}
		return client.req(ctx, http.MethodGet, "/api/v1/datasets?"+q.Encode(), nil)
	case "ragflow_retrieve":
		datasetID := getString(args, "dataset_id")
		question := getString(args, "question")
		if datasetID == "" || question == "" {
			return nil, fmt.Errorf("缺少参数：dataset_id 或 question")
		}
		return retrieve(ctx, client, []interface{}{datasetID}, question, args)
	case "ragflow_chat":
		question := getString(args, "question")
		if question == "" {
			return nil, fmt.Errorf("缺少参数：question")
		}
		if chatID := getString(args, "chat_id"); chatID != "" {
			body := map[string]interface{}{"question": question, "stream": false}
			if sid := getString(args, "session_id"); sid != "" {
				body["session_id"] = sid
			}
			return client.req(ctx, http.MethodPost, "/api/v1/chats/"+url.PathEscape(chatID)+"/completions", body)
		}
		datasetID := getString(args, "dataset_id")
		if datasetID == "" {
			return nil, fmt.Errorf("缺少参数：chat_id 或 dataset_id")
		}
		res, err := retrieve(ctx, client, []interface{}{datasetID}, question, args)
		if err != nil {
			return nil, err
		}
		out := map[string]interface{}{"mode": "retrieval_fallback", "result": res}
		if chunks, ok := res["chunks"].([]interface{}); ok && len(chunks) > 0 {
			parts := make([]string, 0, len(chunks))
			for _, c := range chunks {
				if m, ok := c.(map[string]interface{}); ok {
					if txt, _ := m["content"].(string); txt != "" {
						parts = append(parts, txt)
					}
				}
			}
			out["answer"] = strings.Join(parts, "\n\n")
		}
		return out, nil
	default:
		return nil, fmt.Errorf("不认识工具：%s", tool)
	}
}

func invokeHandler(w http.ResponseWriter, r *http.Request, client *Client) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": "只接受 POST 请求"})
		return
	}
	var req struct {
		Tool   string                 `json:"tool"`
		Params map[string]interface{} `json:"params"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": fmt.Sprintf("解析失败：%v", err)})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	result, err := callTool(ctx, client, req.Tool, req.Params)
	if err != nil {
		msg := err.Error()
		if strings.HasPrefix(msg, "缺少参数") || strings.HasPrefix(msg, "不认识工具") {
			w.WriteHeader(http.StatusBadRequest)
		} else {
			w.WriteHeader(http.StatusBadGateway)
			msg = "调用失败：" + msg
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": msg})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"result": result})
}

func runStdioServer(client *Client) {
	log.Printf("[%s] stdio mode", RepoName)
	dec := json.NewDecoder(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	for {
		var msg map[string]interface{}
		if err := dec.Decode(&msg); err != nil {
			return
		}
		id, hasID := msg["id"]
		method, _ := msg["method"].(string)
		if !hasID {
			continue
		}
		switch method {
		case "initialize":
			_ = enc.Encode(map[string]interface{}{"jsonrpc": "2.0", "id": id, "result": map[string]interface{}{
				"protocolVersion": "2024-11-05",
				"capabilities":    map[string]interface{}{"tools": map[string]interface{}{"listChanged": false}},
				"serverInfo":      map[string]interface{}{"name": RepoName, "version": Version},
			}})
		case "ping":
			_ = enc.Encode(map[string]interface{}{"jsonrpc": "2.0", "id": id, "result": map[string]interface{}{}})
		case "tools/list":
			_ = enc.Encode(map[string]interface{}{"jsonrpc": "2.0", "id": id, "result": map[string]interface{}{"tools": toolSpecs()}})
		case "tools/call":
			params, _ := msg["params"].(map[string]interface{})
			toolName, _ := params["name"].(string)
			args, _ := params["arguments"].(map[string]interface{})
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			out, err := callTool(ctx, client, toolName, args)
			cancel()
			if err != nil {
				_ = enc.Encode(map[string]interface{}{"jsonrpc": "2.0", "id": id, "result": map[string]interface{}{
					"content": []map[string]interface{}{{"type": "text", "text": err.Error()}}, "isError": true,
				}})
				continue
			}
			data, _ := json.Marshal(out)
			_ = enc.Encode(map[string]interface{}{"jsonrpc": "2.0", "id": id, "result": map[string]interface{}{
				"content": []map[string]interface{}{{"type": "text", "text": string(data)}},
			}})
		default:
			_ = enc.Encode(map[string]interface{}{"jsonrpc": "2.0", "id": id, "error": map[string]interface{}{"code": -32601, "message": "Method not found"}})
		}
	}
}
